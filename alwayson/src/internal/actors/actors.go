// Package actors manages Agent Substrate / AX Tasks (actors) via the ax CLI.
package actors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/rs/zerolog"
)

// DefaultAXServer is the in-cluster ax-server HTTP/gRPC address.
const DefaultAXServer = "http://ax-server.ax-system.svc.cluster.local:8080"

// CmdRunner executes the ax CLI. Tests substitute a fake runner.
type CmdRunner interface {
	Run(ctx context.Context, stdin []byte, args ...string) (stdout, stderr []byte, err error)
}

// Options configure an AX actor Manager.
type Options struct {
	Server          string
	Binary          string
	DefaultAtespace string
	Timeout         time.Duration
	Runner          CmdRunner
	Log             zerolog.Logger
}

// Manager wraps the ax CLI to list, inspect, create, and control AX tasks.
type Manager struct {
	server          string
	binary          string
	defaultAtespace string
	timeout         time.Duration
	runner          CmdRunner
	log             zerolog.Logger
}

// Actor describes one AX Task / Agent Substrate actor.
type Actor struct {
	Name       string `json:"name"`
	Atespace   string `json:"atespace,omitempty"`
	State      string `json:"state,omitempty"`
	ActorID    string `json:"actor_id,omitempty"`
	Age        string `json:"age,omitempty"`
	RawDetails string `json:"raw_details,omitempty"`
}

// ListResult is returned by ListActors and /api/actors.
type ListResult struct {
	Server    string  `json:"server"`
	Atespace  string  `json:"atespace"`
	Available bool    `json:"available"`
	Actors    []Actor `json:"actors"`
	Total     int     `json:"total"`
	Note      string  `json:"note,omitempty"`
}

// CreateRequest describes an AX Task to apply (and optionally resume).
type CreateRequest struct {
	Name       string   `json:"name"`
	Atespace   string   `json:"atespace,omitempty"`
	Image      string   `json:"image"`
	Commands   []string `json:"commands"`
	Workspace  string   `json:"workspace,omitempty"`
	Gateway    string   `json:"gateway,omitempty"`
	Debug      bool     `json:"debug,omitempty"`
	AutoResume *bool    `json:"auto_resume,omitempty"`
}

// CreateResult is returned by CreateActor.
type CreateResult struct {
	Name     string `json:"name"`
	Atespace string `json:"atespace"`
	Applied  bool   `json:"applied"`
	Resumed  bool   `json:"resumed"`
	Output   string `json:"output,omitempty"`
	Note     string `json:"note,omitempty"`
}

// ControlResult is returned by ControlActor.
type ControlResult struct {
	Name     string `json:"name"`
	Atespace string `json:"atespace"`
	Action   string `json:"action"`
	Success  bool   `json:"success"`
	Output   string `json:"output,omitempty"`
	Note     string `json:"note,omitempty"`
}

// ResolveServer returns the configured AX server URL from explicit flag,
// AX_SERVER env, or the in-cluster default.
func ResolveServer(flagValue string) string {
	if s := strings.TrimSpace(flagValue); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("AX_SERVER")); s != "" {
		return s
	}
	return DefaultAXServer
}

// New constructs a Manager for AX actor operations.
func New(opts Options) *Manager {
	server := ResolveServer(opts.Server)
	bin := strings.TrimSpace(opts.Binary)
	if bin == "" {
		if _, err := os.Stat("/usr/local/bin/ax"); err == nil {
			bin = "/usr/local/bin/ax"
		} else {
			bin = "ax"
		}
	}
	atespace := strings.TrimSpace(opts.DefaultAtespace)
	if atespace == "" {
		atespace = "default"
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	m := &Manager{
		server:          server,
		binary:          bin,
		defaultAtespace: atespace,
		timeout:         timeout,
		log:             opts.Log.With().Str("component", "actors").Logger(),
	}
	if opts.Runner != nil {
		m.runner = opts.Runner
	} else {
		m.runner = &execRunner{binary: bin, server: server}
	}
	return m
}

// Server returns the configured AX server address.
func (m *Manager) Server() string {
	if m == nil {
		return ""
	}
	return m.server
}

type execRunner struct {
	binary string
	server string
}

func (r *execRunner) Run(ctx context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	fullArgs := make([]string, 0, len(args)+2)
	if r.server != "" {
		fullArgs = append(fullArgs, "--server", r.server)
	}
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, r.binary, fullArgs...)
	cmd.Env = append(os.Environ(), "AX_SERVER="+r.server)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (m *Manager) atespaceOf(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return m.defaultAtespace
	}
	return v
}

func (m *Manager) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, m.timeout)
}

// ListActors lists AX tasks in the given atespace (defaults to "default").
// When ax-server is unreachable (for example due to NetworkPolicy/ax-server inside
// an AX worker sandbox), it returns Available=false and an explanatory Note instead
// of failing with a hard error.
func (m *Manager) ListActors(ctx context.Context, atespace string) (ListResult, error) {
	at := m.atespaceOf(atespace)
	res := ListResult{
		Server:   m.server,
		Atespace: at,
		Actors:   []Actor{},
	}
	if m == nil || m.runner == nil {
		res.Note = "actor manager is not configured"
		return res, nil
	}
	rctx, cancel := m.withTimeout(ctx)
	defer cancel()
	stdout, stderr, err := m.runner.Run(rctx, nil, "-a", at, "get", "tasks")
	if err != nil {
		msg := combinedErrText(stdout, stderr, err)
		if isNetworkOrUnavailableErr(msg, err) {
			res.Available = false
			res.Note = fmt.Sprintf("ax-server unreachable at %s (blocked by NetworkPolicy/ax-server when running inside an AX worker sandbox, or ax CLI unavailable): %s", m.server, msg)
			m.log.Debug().Str("server", m.server).Str("reason", msg).Msg("ax-server unreachable")
			return res, nil
		}
		return res, fmt.Errorf("ax get tasks: %s", msg)
	}
	actors := parseTasksTable(string(stdout), at)
	res.Available = true
	res.Actors = actors
	res.Total = len(actors)
	if len(actors) == 0 {
		res.Note = "no AX tasks found in atespace " + at
	}
	return res, nil
}

// GetActor describes one AX task by name.
func (m *Manager) GetActor(ctx context.Context, name, atespace string) (Actor, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Actor{}, fmt.Errorf("actor name is required")
	}
	at := m.atespaceOf(atespace)
	if m == nil || m.runner == nil {
		return Actor{}, fmt.Errorf("actor manager is not configured")
	}
	rctx, cancel := m.withTimeout(ctx)
	defer cancel()
	stdout, stderr, err := m.runner.Run(rctx, nil, "-a", at, "describe", "task", name)
	if err != nil {
		msg := combinedErrText(stdout, stderr, err)
		if isNetworkOrUnavailableErr(msg, err) {
			return Actor{}, fmt.Errorf("ax-server unreachable at %s (blocked by NetworkPolicy/ax-server inside an AX worker sandbox): %s", m.server, msg)
		}
		return Actor{}, fmt.Errorf("ax describe task %s: %s", name, msg)
	}
	return parseDescribeTask(name, at, string(stdout)), nil
}

// CreateActor applies an AX Task manifest and optionally resumes it.
func (m *Manager) CreateActor(ctx context.Context, req CreateRequest) (CreateResult, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return CreateResult{}, fmt.Errorf("actor name is required")
	}
	at := m.atespaceOf(req.Atespace)
	if m == nil || m.runner == nil {
		return CreateResult{}, fmt.Errorf("actor manager is not configured")
	}
	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = "busybox:1.37-musl"
	}
	cmds := req.Commands
	if len(cmds) == 0 {
		cmds = []string{"/bin/sh", "-c", "sleep 3600"}
	}
	manifest, err := renderTaskManifest(CreateRequest{
		Name:      name,
		Atespace:  at,
		Image:     image,
		Commands:  cmds,
		Workspace: strings.TrimSpace(req.Workspace),
		Gateway:   strings.TrimSpace(req.Gateway),
		Debug:     req.Debug,
	})
	if err != nil {
		return CreateResult{}, err
	}
	rctx, cancel := m.withTimeout(ctx)
	defer cancel()
	stdout, stderr, err := m.runner.Run(rctx, manifest, "-a", at, "apply", "-f", "-")
	if err != nil {
		msg := combinedErrText(stdout, stderr, err)
		if isNetworkOrUnavailableErr(msg, err) {
			return CreateResult{}, fmt.Errorf("ax-server unreachable at %s (blocked by NetworkPolicy/ax-server inside an AX worker sandbox): %s", m.server, msg)
		}
		return CreateResult{}, fmt.Errorf("ax apply task %s: %s", name, msg)
	}
	res := CreateResult{
		Name:     name,
		Atespace: at,
		Applied:  true,
		Output:   strings.TrimSpace(string(stdout)),
	}
	autoResume := true
	if req.AutoResume != nil {
		autoResume = *req.AutoResume
	}
	if autoResume {
		rOut, rErr, err := m.runner.Run(rctx, nil, "-a", at, "resume", "task", name)
		if err != nil {
			res.Note = "task applied, but resume returned: " + combinedErrText(rOut, rErr, err)
		} else {
			res.Resumed = true
			if s := strings.TrimSpace(string(rOut)); s != "" {
				if res.Output != "" {
					res.Output += "\n" + s
				} else {
					res.Output = s
				}
			}
		}
	}
	return res, nil
}

// ControlActor runs suspend, resume, or delete on an existing AX task.
func (m *Manager) ControlActor(ctx context.Context, name, action, atespace string) (ControlResult, error) {
	name = strings.TrimSpace(name)
	action = strings.ToLower(strings.TrimSpace(action))
	if name == "" {
		return ControlResult{}, fmt.Errorf("actor name is required")
	}
	switch action {
	case "suspend", "resume", "delete":
	default:
		return ControlResult{}, fmt.Errorf("invalid action %q (want suspend, resume, or delete)", action)
	}
	at := m.atespaceOf(atespace)
	if m == nil || m.runner == nil {
		return ControlResult{}, fmt.Errorf("actor manager is not configured")
	}
	rctx, cancel := m.withTimeout(ctx)
	defer cancel()
	stdout, stderr, err := m.runner.Run(rctx, nil, "-a", at, action, "task", name)
	if err != nil {
		msg := combinedErrText(stdout, stderr, err)
		if isNetworkOrUnavailableErr(msg, err) {
			return ControlResult{}, fmt.Errorf("ax-server unreachable at %s (blocked by NetworkPolicy/ax-server inside an AX worker sandbox): %s", m.server, msg)
		}
		return ControlResult{}, fmt.Errorf("ax %s task %s: %s", action, name, msg)
	}
	return ControlResult{
		Name:     name,
		Atespace: at,
		Action:   action,
		Success:  true,
		Output:   strings.TrimSpace(string(stdout)),
	}, nil
}

func renderTaskManifest(req CreateRequest) ([]byte, error) {
	spec := map[string]any{
		"profile": map[string]any{
			"image": req.Image,
			"resources": map[string]any{
				"limits": map[string]any{
					"cpu":    "500m",
					"memory": "512Mi",
				},
			},
		},
		"commands": req.Commands,
	}
	if req.Workspace != "" {
		spec["workspace"] = map[string]any{"name": req.Workspace}
	}
	if req.Gateway != "" {
		spec["gateway"] = map[string]any{"name": req.Gateway}
	}
	if req.Debug {
		spec["debug"] = true
	}
	doc := map[string]any{
		"apiVersion": "ax.io/v1alpha1",
		"kind":       "Task",
		"metadata": map[string]any{
			"name":     req.Name,
			"atespace": req.Atespace,
		},
		"spec": spec,
	}
	// JSON is valid YAML 1.2 and avoids any string escaping / injection issues.
	return json.MarshalIndent(doc, "", "  ")
}

func parseTasksTable(raw, defaultAtespace string) []Actor {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	out := []Actor{}
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.EqualFold(fields[0], "NAME") && len(fields) >= 2 && strings.EqualFold(fields[1], "ATESPACE") {
			continue
		}
		a := Actor{Name: fields[0], Atespace: defaultAtespace}
		if len(fields) >= 2 {
			a.Atespace = fields[1]
		}
		if len(fields) >= 3 {
			a.State = fields[2]
		}
		if len(fields) >= 4 {
			a.ActorID = fields[3]
		}
		if len(fields) >= 5 {
			a.Age = strings.Join(fields[4:], " ")
		}
		out = append(out, a)
	}
	return out
}

func parseDescribeTask(name, atespace, raw string) Actor {
	a := Actor{
		Name:       name,
		Atespace:   atespace,
		RawDetails: strings.TrimSpace(raw),
	}
	for _, line := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.TrimSpace(v)
		switch key {
		case "state", "status", "phase":
			if a.State == "" && val != "" {
				a.State = val
			}
		case "actor", "actor id", "actor_id":
			if a.ActorID == "" && val != "" {
				a.ActorID = val
			}
		case "atespace":
			if val != "" {
				a.Atespace = val
			}
		case "age":
			if a.Age == "" && val != "" {
				a.Age = val
			}
		}
	}
	return a
}

func combinedErrText(stdout, stderr []byte, err error) string {
	parts := []string{}
	if s := strings.TrimSpace(string(stderr)); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(string(stdout)); s != "" {
		parts = append(parts, s)
	}
	if len(parts) == 0 && err != nil {
		parts = append(parts, err.Error())
	}
	return strings.Join(parts, "; ")
}

func isNetworkOrUnavailableErr(msg string, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrNotFound) {
		return true
	}
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"connection refused",
		"i/o timeout",
		"context deadline exceeded",
		"deadline exceeded",
		"network is unreachable",
		"no route to host",
		"no such host",
		"connect: operation not permitted",
		"unavailable",
		"executable file not found",
		"transport: error while dialing",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}
