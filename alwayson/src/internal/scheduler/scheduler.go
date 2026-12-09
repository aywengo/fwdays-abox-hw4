// Package scheduler implements a durable in-process task and cluster-report
// scheduler backed by x-ray memory (project="alwayson-scheduler").
package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/triageagent-dev/alwayson/internal/actors"
	"github.com/triageagent-dev/alwayson/internal/issue"
	"github.com/triageagent-dev/alwayson/internal/llm"
	"github.com/triageagent-dev/alwayson/internal/observe"
	"github.com/triageagent-dev/alwayson/internal/xray"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// ProjectAttr tags all scheduler records in x-ray memory.
	ProjectAttr = "alwayson-scheduler"

	KindClusterReport = "cluster_report"
	KindActorTask     = "actor_task"

	StatusScheduled = "scheduled"
	StatusRunning   = "running"
	StatusCompleted = "completed"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Memory is the x-ray persistence surface used by the scheduler.
type Memory interface {
	Remember(ctx context.Context, text, title, typ, about, ttl string, extra map[string]string) error
	Recall(ctx context.Context, query string, limit int) ([]xray.Note, error)
	SearchMemory(ctx context.Context, query, attr string, limit int) ([]xray.Note, error)
}

// ActorClient is the subset of *actors.Manager used by the scheduler.
type ActorClient interface {
	ListActors(ctx context.Context, atespace string) (actors.ListResult, error)
	CreateActor(ctx context.Context, req actors.CreateRequest) (actors.CreateResult, error)
	ControlActor(ctx context.Context, name, action, atespace string) (actors.ControlResult, error)
}

// IssueLister lists open/closed issues.
type IssueLister interface {
	List() []issue.Issue
}

// EventLister lists buffered Warning events.
type EventLister interface {
	List() []observe.EventRecord
}

// ServiceLister lists cached services.
type ServiceLister interface {
	ListCached() []observe.ServiceRecord
}

// Deps holds runtime collaborators for the scheduler.
type Deps struct {
	Workspace string
	Memory    Memory
	Issues    IssueLister
	Events    EventLister
	Services  ServiceLister
	Kube      kubernetes.Interface
	Actors    ActorClient
	LLM       llm.LLM
	Model     string
	Now       func() time.Time
	Log       zerolog.Logger
}

// ScheduleRequest creates a new scheduled task.
type ScheduleRequest struct {
	Name       string   `json:"name"`
	Delay      string   `json:"delay,omitempty"`
	Interval   string   `json:"interval,omitempty"`
	Kind       string   `json:"kind,omitempty"`
	Prompt     string   `json:"prompt,omitempty"`
	ActorName  string   `json:"actor_name,omitempty"`
	ActorImage string   `json:"actor_image,omitempty"`
	Commands   []string `json:"commands,omitempty"`
	Atespace   string   `json:"atespace,omitempty"`
}

// Job is one scheduled or completed task tracked by the scheduler.
type Job struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Delay         string   `json:"delay,omitempty"`
	Interval      string   `json:"interval,omitempty"`
	Prompt        string   `json:"prompt,omitempty"`
	ActorName     string   `json:"actor_name,omitempty"`
	ActorImage    string   `json:"actor_image,omitempty"`
	Commands      []string `json:"commands,omitempty"`
	Atespace      string   `json:"atespace,omitempty"`
	Status        string   `json:"status"`
	CreatedAt     string   `json:"created_at"`
	NextRunAt     string   `json:"next_run_at,omitempty"`
	LastRunAt     string   `json:"last_run_at,omitempty"`
	CompletedAt   string   `json:"completed_at,omitempty"`
	RunCount      int      `json:"run_count"`
	LastError     string   `json:"last_error,omitempty"`
	SynthesisMode string   `json:"synthesis_mode,omitempty"`
	ReportKey     string   `json:"report_key,omitempty"`
	ReportPreview string   `json:"report_preview,omitempty"`
}

// Scheduler runs delayed and recurring jobs in-process with x-ray persistence.
type Scheduler struct {
	deps   Deps
	log    zerolog.Logger
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	jobs   map[string]*Job
	timers map[string]*time.Timer
	seq    int
}

// New constructs a Scheduler. Call Start(ctx) to load persisted jobs and arm timers.
func New(deps Deps) *Scheduler {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if strings.TrimSpace(deps.Workspace) == "" {
		deps.Workspace = "abox"
	}
	if strings.TrimSpace(deps.Model) == "" {
		deps.Model = "gemini-3-flash-preview"
	}
	return &Scheduler{
		deps:   deps,
		log:    deps.Log.With().Str("component", "scheduler").Logger(),
		jobs:   map[string]*Job{},
		timers: map[string]*time.Timer{},
	}
}

// Start binds the scheduler's lifecycle context and reloads persisted jobs from x-ray.
func (s *Scheduler) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.mu.Unlock()

	if err := s.Load(ctx); err != nil {
		s.log.Warn().Err(err).Msg("failed to reload scheduled tasks from x-ray memory")
	}

	go func() {
		<-s.ctx.Done()
		s.stopTimers()
	}()
}

func (s *Scheduler) stopTimers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, t := range s.timers {
		t.Stop()
		delete(s.timers, id)
	}
}

func (s *Scheduler) baseContext() context.Context {
	s.mu.Lock()
	ctx := s.ctx
	s.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Load restores scheduled jobs saved in x-ray memory under project=alwayson-scheduler.
func (s *Scheduler) Load(ctx context.Context) error {
	if s.deps.Memory == nil {
		return nil
	}
	lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	notes, err := s.deps.Memory.SearchMemory(lctx, "alwayson-scheduler", "project="+ProjectAttr, 100)
	if err != nil {
		// Fall back to recall if search_graph on memory map fails.
		notes, err = s.deps.Memory.Recall(lctx, ProjectAttr, 50)
		if err != nil {
			return err
		}
	}

	loaded := 0
	for _, n := range notes {
		if n.Attrs != nil && n.Attrs["type"] != "" && n.Attrs["type"] != "scheduled_task" {
			continue
		}
		job, ok := decodeJobNote(n.Text)
		if !ok || job.ID == "" {
			continue
		}
		s.mu.Lock()
		if existing, exists := s.jobs[job.ID]; exists {
			// Keep newer state if duplicate notes exist.
			if existing.CompletedAt > job.CompletedAt || existing.RunCount > job.RunCount {
				s.mu.Unlock()
				continue
			}
		}
		cp := job
		s.jobs[job.ID] = &cp
		s.mu.Unlock()
		loaded++

		if job.Status == StatusScheduled {
			s.armTimer(&cp)
		}
	}
	if loaded > 0 {
		s.log.Info().Int("loaded", loaded).Msg("reloaded scheduled tasks from x-ray memory")
	}
	return nil
}

// Schedule registers a new task, persists it to x-ray memory, and arms its timer.
func (s *Scheduler) Schedule(ctx context.Context, req ScheduleRequest) (Job, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = KindClusterReport
	}
	switch kind {
	case KindClusterReport, KindActorTask:
	default:
		return Job{}, fmt.Errorf("invalid kind %q (want %q or %q)", kind, KindClusterReport, KindActorTask)
	}

	delayStr := strings.TrimSpace(req.Delay)
	if delayStr == "" {
		delayStr = "5m"
	}
	delay, err := time.ParseDuration(delayStr)
	if err != nil || delay < 0 {
		return Job{}, fmt.Errorf("invalid delay %q (example: 20s, 5m, 1h)", delayStr)
	}

	intervalStr := strings.TrimSpace(req.Interval)
	if intervalStr != "" {
		iv, err := time.ParseDuration(intervalStr)
		if err != nil || iv <= 0 {
			return Job{}, fmt.Errorf("invalid interval %q (must be a positive duration like 15m)", intervalStr)
		}
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		if kind == KindClusterReport {
			name = "cluster-report"
		} else if strings.TrimSpace(req.ActorName) != "" {
			name = "actor-" + strings.TrimSpace(req.ActorName)
		} else {
			name = "scheduled-task"
		}
	}

	if kind == KindActorTask && strings.TrimSpace(req.ActorName) == "" {
		return Job{}, fmt.Errorf("actor_name is required when kind=%q", KindActorTask)
	}

	now := s.deps.Now().UTC()
	nextRun := now.Add(delay)

	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("sched-%d-%d", now.Unix(), s.seq)
	job := &Job{
		ID:         id,
		Name:       name,
		Kind:       kind,
		Delay:      delayStr,
		Interval:   intervalStr,
		Prompt:     strings.TrimSpace(req.Prompt),
		ActorName:  strings.TrimSpace(req.ActorName),
		ActorImage: strings.TrimSpace(req.ActorImage),
		Commands:   append([]string(nil), req.Commands...),
		Atespace:   strings.TrimSpace(req.Atespace),
		Status:     StatusScheduled,
		CreatedAt:  now.Format(time.RFC3339),
		NextRunAt:  nextRun.Format(time.RFC3339Nano),
	}
	s.jobs[id] = job
	cp := *job
	s.mu.Unlock()

	s.persistJob(ctx, cp)
	s.armTimerWithDelay(cp.ID, delay)

	s.log.Info().
		Str("id", cp.ID).
		Str("name", cp.Name).
		Str("kind", cp.Kind).
		Str("delay", cp.Delay).
		Str("next_run_at", cp.NextRunAt).
		Msg("scheduled task")
	return cp, nil
}

// List returns scheduled, running, completed, and cancelled tasks newest first.
func (s *Scheduler) List(statusFilter string) []Job {
	want := strings.ToLower(strings.TrimSpace(statusFilter))
	s.mu.Lock()
	out := make([]Job, 0, len(s.jobs))
	for _, j := range s.jobs {
		if want != "" && want != "all" && strings.ToLower(j.Status) != want {
			continue
		}
		out = append(out, *j)
	}
	s.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// Cancel stops a scheduled task and persists its cancelled state in x-ray memory.
func (s *Scheduler) Cancel(ctx context.Context, id string) (Job, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Job{}, fmt.Errorf("scheduled task id is required")
	}
	s.mu.Lock()
	job, ok := s.jobs[id]
	if !ok {
		s.mu.Unlock()
		return Job{}, fmt.Errorf("scheduled task %q not found", id)
	}
	if t, exists := s.timers[id]; exists {
		t.Stop()
		delete(s.timers, id)
	}
	job.Status = StatusCancelled
	job.NextRunAt = ""
	cp := *job
	s.mu.Unlock()

	s.persistJob(ctx, cp)
	s.log.Info().Str("id", cp.ID).Str("name", cp.Name).Msg("cancelled scheduled task")
	return cp, nil
}

func (s *Scheduler) armTimer(job *Job) {
	runAt, err := time.Parse(time.RFC3339Nano, job.NextRunAt)
	if err != nil {
		runAt, err = time.Parse(time.RFC3339, job.NextRunAt)
	}
	wait := time.Duration(0)
	if err == nil {
		wait = time.Until(runAt)
		if wait < 0 {
			wait = 2 * time.Second
		}
	}
	s.armTimerWithDelay(job.ID, wait)
}

func (s *Scheduler) armTimerWithDelay(id string, wait time.Duration) {
	if wait < 0 {
		wait = 0
	}
	s.mu.Lock()
	if prev, ok := s.timers[id]; ok {
		prev.Stop()
	}
	s.timers[id] = time.AfterFunc(wait, func() {
		s.execute(id)
	})
	s.mu.Unlock()
}

func (s *Scheduler) execute(id string) {
	base := s.baseContext()
	if base.Err() != nil {
		return
	}

	s.mu.Lock()
	job, ok := s.jobs[id]
	if !ok || job.Status == StatusCancelled {
		s.mu.Unlock()
		return
	}
	delete(s.timers, id)
	job.Status = StatusRunning
	job.LastRunAt = s.deps.Now().UTC().Format(time.RFC3339)
	job.LastError = ""
	cp := *job
	s.mu.Unlock()

	s.persistJob(base, cp)
	s.log.Info().Str("id", cp.ID).Str("name", cp.Name).Str("kind", cp.Kind).Msg("executing scheduled task")

	runCtx, cancel := context.WithTimeout(base, 90*time.Second)
	defer cancel()

	var (
		reportKey     string
		reportBody    string
		synthesisMode string
		execErr       error
	)

	switch cp.Kind {
	case KindClusterReport:
		reportKey = "cluster-report:" + cp.ID
		reportBody, synthesisMode, execErr = s.runClusterReport(runCtx, cp)
		if execErr == nil && s.deps.Memory != nil {
			title := fmt.Sprintf("Cluster Report: %s (%s)", cp.Name, cp.ID)
			extra := map[string]string{
				"workspace":      s.deps.Workspace,
				"project":        ProjectAttr,
				"memory_key":     reportKey,
				"job_id":         cp.ID,
				"status":         StatusCompleted,
				"synthesis_mode": synthesisMode,
				"summary_hash":   shortHash(reportBody),
			}
			if merr := s.deps.Memory.Remember(runCtx, reportBody, title, "cluster_report", s.deps.Workspace, "7d", extra); merr != nil {
				s.log.Warn().Err(merr).Str("id", cp.ID).Str("report_key", reportKey).Msg("failed to persist cluster report to x-ray memory")
			}
		}
	case KindActorTask:
		reportKey = "actor-task:" + cp.ID
		reportBody, execErr = s.runActorTask(runCtx, cp)
		synthesisMode = "ax-cli"
		if execErr == nil && s.deps.Memory != nil {
			title := fmt.Sprintf("Actor Task Result: %s (%s)", cp.Name, cp.ID)
			extra := map[string]string{
				"workspace":    s.deps.Workspace,
				"project":      ProjectAttr,
				"memory_key":   reportKey,
				"job_id":       cp.ID,
				"status":       StatusCompleted,
				"summary_hash": shortHash(reportBody),
			}
			_ = s.deps.Memory.Remember(runCtx, reportBody, title, "actor_task_result", cp.ActorName, "7d", extra)
		}
	default:
		execErr = fmt.Errorf("unsupported job kind %q", cp.Kind)
	}

	now := s.deps.Now().UTC()
	s.mu.Lock()
	job, ok = s.jobs[id]
	if !ok || job.Status == StatusCancelled {
		s.mu.Unlock()
		return
	}
	job.RunCount++
	job.CompletedAt = now.Format(time.RFC3339)
	job.SynthesisMode = synthesisMode
	if execErr != nil {
		job.Status = StatusFailed
		job.LastError = execErr.Error()
	} else {
		job.ReportKey = reportKey
		job.ReportPreview = truncatePreview(reportBody, 600)
		job.Status = StatusCompleted
	}
	var reschedule bool
	if job.Interval != "" && base.Err() == nil {
		if iv, err := time.ParseDuration(job.Interval); err == nil && iv > 0 {
			job.NextRunAt = now.Add(iv).Format(time.RFC3339Nano)
			job.Status = StatusScheduled
			reschedule = true
		}
	} else {
		job.NextRunAt = ""
	}
	final := *job
	s.mu.Unlock()

	s.persistJob(base, final)
	if reschedule {
		s.armTimer(&final)
	}
	s.log.Info().
		Str("id", final.ID).
		Str("status", final.Status).
		Str("report_key", final.ReportKey).
		Str("synthesis_mode", final.SynthesisMode).
		Msg("scheduled task finished")
}

type clusterSnapshot struct {
	GeneratedAt   string              `json:"generated_at"`
	Workspace     string              `json:"workspace"`
	NodesTotal    int                 `json:"nodes_total"`
	NodesReady    int                 `json:"nodes_ready"`
	PodsTotal     int                 `json:"pods_total"`
	PodsRunning   int                 `json:"pods_running"`
	PodsUnhealthy []string            `json:"pods_unhealthy"`
	OpenIssues    []map[string]any    `json:"open_issues"`
	WarningEvents []map[string]any    `json:"warning_events"`
	ServicesCount int                 `json:"services_count"`
	TopServices   []string            `json:"top_services"`
	AXActors      actors.ListResult   `json:"ax_actors"`
	KubeNote      string              `json:"kube_note,omitempty"`
}

func (s *Scheduler) gatherSnapshot(ctx context.Context) clusterSnapshot {
	snap := clusterSnapshot{
		GeneratedAt:   s.deps.Now().UTC().Format(time.RFC3339),
		Workspace:     s.deps.Workspace,
		PodsUnhealthy: []string{},
		OpenIssues:    []map[string]any{},
		WarningEvents: []map[string]any{},
		TopServices:   []string{},
	}

	if s.deps.Issues != nil {
		for _, iss := range s.deps.Issues.List() {
			if issue.StatusOf(iss) != issue.StatusOpen {
				continue
			}
			snap.OpenIssues = append(snap.OpenIssues, map[string]any{
				"id":       iss.ID,
				"service":  issue.ServiceName(iss),
				"severity": string(iss.Severity),
				"events":   len(iss.Events),
			})
		}
	}

	if s.deps.Events != nil {
		evs := s.deps.Events.List()
		limit := len(evs)
		if limit > 15 {
			limit = 15
		}
		for i := 0; i < limit; i++ {
			ev := evs[i]
			snap.WarningEvents = append(snap.WarningEvents, map[string]any{
				"namespace": ev.EventNamespace,
				"reason":    ev.Reason,
				"object":    ev.InvolvedKind + "/" + ev.InvolvedName,
				"count":     ev.Count,
				"message":   truncatePreview(ev.Message, 140),
			})
		}
	}

	if s.deps.Services != nil {
		svcs := s.deps.Services.ListCached()
		snap.ServicesCount = len(svcs)
		for i, svc := range svcs {
			if i >= 10 {
				break
			}
			snap.TopServices = append(snap.TopServices, fmt.Sprintf("%s (tier=%d, blast=%.2f)", svc.Name, svc.Tier, svc.Blast))
		}
	}

	if s.deps.Kube != nil {
		kctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if nodes, err := s.deps.Kube.CoreV1().Nodes().List(kctx, metav1.ListOptions{}); err == nil {
			snap.NodesTotal = len(nodes.Items)
			for _, n := range nodes.Items {
				for _, cond := range n.Status.Conditions {
					if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
						snap.NodesReady++
						break
					}
				}
			}
		} else {
			snap.KubeNote = "nodes list error: " + err.Error()
		}
		if pods, err := s.deps.Kube.CoreV1().Pods(metav1.NamespaceAll).List(kctx, metav1.ListOptions{}); err == nil {
			snap.PodsTotal = len(pods.Items)
			for _, p := range pods.Items {
				if p.Status.Phase == corev1.PodRunning || p.Status.Phase == corev1.PodSucceeded {
					allReady := true
					if p.Status.Phase == corev1.PodRunning {
						for _, cs := range p.Status.ContainerStatuses {
							if !cs.Ready {
								allReady = false
								break
							}
						}
					}
					if allReady {
						snap.PodsRunning++
						continue
					}
				}
				reason := string(p.Status.Phase)
				for _, cs := range p.Status.ContainerStatuses {
					if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
						reason = cs.State.Waiting.Reason
						break
					}
				}
				if len(snap.PodsUnhealthy) < 15 {
					snap.PodsUnhealthy = append(snap.PodsUnhealthy, fmt.Sprintf("%s/%s (%s)", p.Namespace, p.Name, reason))
				}
			}
		}
	}

	if s.deps.Actors != nil {
		res, err := s.deps.Actors.ListActors(ctx, "default")
		if err != nil {
			snap.AXActors = actors.ListResult{Available: false, Actors: []actors.Actor{}, Note: err.Error()}
		} else {
			snap.AXActors = res
		}
	}

	return snap
}

func (s *Scheduler) runClusterReport(ctx context.Context, job Job) (string, string, error) {
	snap := s.gatherSnapshot(ctx)

	if s.deps.LLM != nil {
		raw, _ := json.MarshalIndent(snap, "", "  ")
		userPrompt := "Generate a concise, structured Markdown Kubernetes & AX cluster health report from the live JSON snapshot below. Include sections: Executive Summary, Cluster & Workload Health, Unhealthy Pods & Warning Events, Open Issues & Service Catalog, Active AX Actors, and Recommended Actions."
		if job.Prompt != "" {
			userPrompt += "\nAdditional focus requested by operator: " + job.Prompt
		}
		userPrompt += "\n\nLive Snapshot:\n```json\n" + string(raw) + "\n```"

		resp, err := s.deps.LLM.Generate(ctx, llm.Request{
			Model:  s.deps.Model,
			System: "You are an SRE operations assistant writing factual Markdown cluster health reports. Cite exact counts, pod names, actor names, and timestamps from the JSON snapshot. Do not invent facts.",
			Turns:  []llm.Turn{{Role: "user", Text: userPrompt}},
		})
		if err == nil && strings.TrimSpace(resp.Text) != "" {
			return strings.TrimSpace(resp.Text), "gemini:" + firstNonEmpty(resp.Model, s.deps.Model), nil
		}
		if err != nil {
			s.log.Warn().Err(err).Str("id", job.ID).Msg("gemini cluster report synthesis failed; using deterministic Markdown fallback")
		}
	}

	return formatDeterministicReport(job, snap), "deterministic-fallback", nil
}

func formatDeterministicReport(job Job, snap clusterSnapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Cluster Report: %s\n\n", job.Name)
	fmt.Fprintf(&b, "- **Job ID:** `%s`\n", job.ID)
	fmt.Fprintf(&b, "- **Workspace:** `%s`\n", snap.Workspace)
	fmt.Fprintf(&b, "- **Generated At (UTC):** `%s`\n", snap.GeneratedAt)
	fmt.Fprintf(&b, "- **Synthesis Mode:** deterministic Markdown fallback\n\n")

	fmt.Fprintf(&b, "## Cluster & Workload Health\n")
	fmt.Fprintf(&b, "- **Nodes Ready:** %d / %d\n", snap.NodesReady, snap.NodesTotal)
	fmt.Fprintf(&b, "- **Healthy Pods:** %d / %d\n", snap.PodsRunning, snap.PodsTotal)
	fmt.Fprintf(&b, "- **Open Issues:** %d\n", len(snap.OpenIssues))
	fmt.Fprintf(&b, "- **Buffered Warning Events:** %d\n", len(snap.WarningEvents))
	fmt.Fprintf(&b, "- **Cached Services:** %d\n\n", snap.ServicesCount)

	fmt.Fprintf(&b, "## Unhealthy Pods\n")
	if len(snap.PodsUnhealthy) == 0 {
		b.WriteString("- None detected.\n\n")
	} else {
		for _, p := range snap.PodsUnhealthy {
			fmt.Fprintf(&b, "- %s\n", p)
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "## Active AX Actors\n")
	if !snap.AXActors.Available {
		fmt.Fprintf(&b, "- AX Server unavailable: %s\n\n", firstNonEmpty(snap.AXActors.Note, "not configured"))
	} else if len(snap.AXActors.Actors) == 0 {
		b.WriteString("- No AX tasks currently registered.\n\n")
	} else {
		for _, a := range snap.AXActors.Actors {
			fmt.Fprintf(&b, "- `%s` (atespace=`%s`, state=`%s`, actor=`%s`, age=`%s`)\n", a.Name, a.Atespace, a.State, a.ActorID, a.Age)
		}
		b.WriteString("\n")
	}

	if len(snap.OpenIssues) > 0 {
		fmt.Fprintf(&b, "## Open Issues\n")
		for _, iss := range snap.OpenIssues {
			fmt.Fprintf(&b, "- `%v` service=`%v` severity=`%v` events=`%v`\n", iss["id"], iss["service"], iss["severity"], iss["events"])
		}
		b.WriteString("\n")
	}

	if len(snap.WarningEvents) > 0 {
		fmt.Fprintf(&b, "## Recent Warning Events\n")
		for _, ev := range snap.WarningEvents {
			fmt.Fprintf(&b, "- `%v` `%v` (`%v`, count=%v): %v\n", ev["namespace"], ev["reason"], ev["object"], ev["count"], ev["message"])
		}
		b.WriteString("\n")
	}

	return strings.TrimSpace(b.String())
}

func (s *Scheduler) runActorTask(ctx context.Context, job Job) (string, error) {
	if s.deps.Actors == nil {
		return "", fmt.Errorf("actor manager is not configured")
	}
	res, err := s.deps.Actors.CreateActor(ctx, actors.CreateRequest{
		Name:     job.ActorName,
		Atespace: job.Atespace,
		Image:    job.ActorImage,
		Commands: job.Commands,
		Debug:    true,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Actor task %q applied=%v resumed=%v output=%s", res.Name, res.Applied, res.Resumed, res.Output), nil
}

func (s *Scheduler) persistJob(ctx context.Context, job Job) {
	if s.deps.Memory == nil {
		return
	}
	b, err := json.Marshal(job)
	if err != nil {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	title := fmt.Sprintf("Scheduled Task %s (%s)", job.Name, job.ID)
	extra := map[string]string{
		"workspace":    s.deps.Workspace,
		"project":      ProjectAttr,
		"memory_key":   "schedule:" + job.ID,
		"job_id":       job.ID,
		"kind":         job.Kind,
		"status":       job.Status,
		"summary_hash": shortHash(string(b)),
	}
	if err := s.deps.Memory.Remember(pctx, string(b), title, "scheduled_task", job.Name, "7d", extra); err != nil {
		s.log.Warn().Err(err).Str("id", job.ID).Msg("failed to persist scheduled task to x-ray memory")
	}
}

func decodeJobNote(text string) (Job, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Job{}, false
	}
	var job Job
	if err := json.Unmarshal([]byte(text), &job); err == nil && job.ID != "" {
		return job, true
	}
	// If wrapped with prefix/suffix text, extract JSON object bounds.
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(text[start:end+1]), &job); err == nil && job.ID != "" {
			return job, true
		}
	}
	return Job{}, false
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func truncatePreview(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
