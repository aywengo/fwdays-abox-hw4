package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/triageagent-dev/alwayson/internal/actors"
	"github.com/triageagent-dev/alwayson/internal/llm"
	"github.com/triageagent-dev/alwayson/internal/xray"
)

type fakeMemory struct {
	mu    sync.Mutex
	notes map[string]xray.Note
}

func newFakeMemory() *fakeMemory {
	return &fakeMemory{notes: map[string]xray.Note{}}
}

func (m *fakeMemory) Remember(_ context.Context, text, title, typ, about, _ string, extra map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	attrs := map[string]string{"type": typ, "about": about}
	for k, v := range extra {
		attrs[k] = v
	}
	key := attrs["memory_key"]
	if key == "" {
		key = title
	}
	m.notes[key] = xray.Note{QN: "mem.test:" + key, Title: title, Text: text, Attrs: attrs}
	return nil
}

func (m *fakeMemory) Recall(_ context.Context, _ string, _ int) ([]xray.Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]xray.Note, 0, len(m.notes))
	for _, n := range m.notes {
		out = append(out, n)
	}
	return out, nil
}

func (m *fakeMemory) SearchMemory(_ context.Context, _, attr string, _ int) ([]xray.Note, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, v, hasAttr := strings.Cut(attr, "=")
	var out []xray.Note
	for _, n := range m.notes {
		if hasAttr && n.Attrs[k] != v {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

type fakeActors struct {
	res actors.ListResult
}

func (f fakeActors) ListActors(_ context.Context, _ string) (actors.ListResult, error) {
	return f.res, nil
}
func (f fakeActors) CreateActor(_ context.Context, req actors.CreateRequest) (actors.CreateResult, error) {
	return actors.CreateResult{Name: req.Name, Atespace: "default", Applied: true, Resumed: true, Output: "ok"}, nil
}
func (f fakeActors) ControlActor(_ context.Context, name, action, _ string) (actors.ControlResult, error) {
	return actors.ControlResult{Name: name, Atespace: "default", Action: action, Success: true}, nil
}

type fakeLLM struct {
	text string
	err  error
}

func (f fakeLLM) Generate(_ context.Context, _ llm.Request) (llm.Response, error) {
	if f.err != nil {
		return llm.Response{}, f.err
	}
	return llm.Response{Text: f.text, Model: "gemini-3-flash-preview"}, nil
}

func TestScheduleFiresClusterReportAndPersistsToXRay(t *testing.T) {
	mem := newFakeMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := New(Deps{
		Workspace: "abox",
		Memory:    mem,
		Actors: fakeActors{res: actors.ListResult{
			Available: true,
			Actors:    []actors.Actor{{Name: "alwayson", Atespace: "default", State: "Running", ActorID: "act-1"}},
			Total:     1,
		}},
		LLM: fakeLLM{text: "# Cluster Report\nAll systems nominal. Active actor: alwayson."},
		Log: zerolog.Nop(),
	})
	s.Start(ctx)

	job, err := s.Schedule(ctx, ScheduleRequest{
		Name:  "quick-report",
		Delay: "30ms",
		Kind:  KindClusterReport,
	})
	if err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		jobs := s.List("")
		if len(jobs) == 1 && jobs[0].Status == StatusCompleted {
			if jobs[0].ReportKey != "cluster-report:"+job.ID {
				t.Fatalf("unexpected report key: %q", jobs[0].ReportKey)
			}
			if !strings.Contains(jobs[0].ReportPreview, "Active actor: alwayson") {
				t.Fatalf("unexpected preview: %q", jobs[0].ReportPreview)
			}
			mem.mu.Lock()
			_, ok := mem.notes["cluster-report:"+job.ID]
			mem.mu.Unlock()
			if !ok {
				t.Fatal("expected cluster-report note persisted in x-ray memory")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("scheduled job did not complete in time: %+v", s.List(""))
}

func TestClusterReportDeterministicFallbackOnGemini429(t *testing.T) {
	mem := newFakeMemory()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := New(Deps{
		Workspace: "abox",
		Memory:    mem,
		Actors: fakeActors{res: actors.ListResult{
			Available: true,
			Actors:    []actors.Actor{{Name: "alwayson", State: "Running"}},
			Total:     1,
		}},
		LLM: fakeLLM{err: errors.New("429 RESOURCE_EXHAUSTED")},
		Log: zerolog.Nop(),
	})
	s.Start(ctx)

	job, err := s.Schedule(ctx, ScheduleRequest{Name: "fallback-report", Delay: "20ms", Kind: KindClusterReport})
	if err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		jobs := s.List("")
		if len(jobs) == 1 && jobs[0].Status == StatusCompleted {
			if jobs[0].SynthesisMode != "deterministic-fallback" {
				t.Fatalf("expected deterministic-fallback, got %q", jobs[0].SynthesisMode)
			}
			if !strings.Contains(jobs[0].ReportPreview, "# Cluster Report: fallback-report") {
				t.Fatalf("unexpected fallback preview: %q", jobs[0].ReportPreview)
			}
			if jobs[0].ReportKey != "cluster-report:"+job.ID {
				t.Fatalf("unexpected report key: %q", jobs[0].ReportKey)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fallback job did not complete: %+v", s.List(""))
}

func TestReloadAndCancelPersistedSchedule(t *testing.T) {
	mem := newFakeMemory()
	ctx1, cancel1 := context.WithCancel(context.Background())
	s1 := New(Deps{Workspace: "abox", Memory: mem, Log: zerolog.Nop()})
	s1.Start(ctx1)

	job, err := s1.Schedule(ctx1, ScheduleRequest{Name: "five-min-report", Delay: "5m", Kind: KindClusterReport})
	if err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	cancel1()

	// Simulate restart: new Scheduler instance reloads from shared x-ray memory.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	s2 := New(Deps{Workspace: "abox", Memory: mem, Log: zerolog.Nop()})
	s2.Start(ctx2)

	reloaded := s2.List("")
	if len(reloaded) != 1 || reloaded[0].ID != job.ID || reloaded[0].Status != StatusScheduled {
		t.Fatalf("expected reloaded scheduled job %q, got %+v", job.ID, reloaded)
	}

	cancelled, err := s2.Cancel(ctx2, job.ID)
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("Cancel failed: %+v %v", cancelled, err)
	}
}
