package actors

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

type fakeRunner struct {
	calls  [][]string
	stdins []string
	fn     func(args []string, stdin string) (string, string, error)
}

func (f *fakeRunner) Run(_ context.Context, stdin []byte, args ...string) ([]byte, []byte, error) {
	cp := append([]string(nil), args...)
	f.calls = append(f.calls, cp)
	f.stdins = append(f.stdins, string(stdin))
	if f.fn != nil {
		out, errOut, err := f.fn(cp, string(stdin))
		return []byte(out), []byte(errOut), err
	}
	return nil, nil, nil
}

func TestListActorsParsesTable(t *testing.T) {
	fr := &fakeRunner{
		fn: func(args []string, _ string) (string, string, error) {
			return "NAME       ATESPACE   STATE     ACTOR       AGE\n" +
				"alwayson   default    Running   act-12345   4m\n" +
				"probe-1    default    Suspended act-67890   2m\n", "", nil
		},
	}
	mgr := New(Options{Server: "http://ax-server:8080", Runner: fr, Log: zerolog.Nop()})
	res, err := mgr.ListActors(context.Background(), "")
	if err != nil {
		t.Fatalf("ListActors: %v", err)
	}
	if !res.Available || res.Total != 2 || len(res.Actors) != 2 {
		t.Fatalf("unexpected list result: %+v", res)
	}
	if res.Actors[0].Name != "alwayson" || res.Actors[0].State != "Running" || res.Actors[0].ActorID != "act-12345" {
		t.Fatalf("actor[0] = %+v", res.Actors[0])
	}
	if res.Actors[1].Name != "probe-1" || res.Actors[1].State != "Suspended" {
		t.Fatalf("actor[1] = %+v", res.Actors[1])
	}
}

func TestListActorsHandlesNetworkPolicyGracefully(t *testing.T) {
	fr := &fakeRunner{
		fn: func(_ []string, _ string) (string, string, error) {
			return "", "rpc error: code = Unavailable desc = connection error: dial tcp 10.96.1.2:8080: i/o timeout", errors.New("exit status 1")
		},
	}
	mgr := New(Options{Server: DefaultAXServer, Runner: fr, Log: zerolog.Nop()})
	res, err := mgr.ListActors(context.Background(), "default")
	if err != nil {
		t.Fatalf("expected graceful nil error on NetworkPolicy block, got %v", err)
	}
	if res.Available {
		t.Fatal("expected Available=false when ax-server is unreachable")
	}
	if !strings.Contains(res.Note, "NetworkPolicy/ax-server") {
		t.Fatalf("expected informative NetworkPolicy note, got %q", res.Note)
	}
}

func TestGetActorParsesDescribe(t *testing.T) {
	fr := &fakeRunner{
		fn: func(_ []string, _ string) (string, string, error) {
			return "Name: alwayson\nAtespace: default\nState: Running\nActor: act-999\nAge: 10m\n", "", nil
		},
	}
	mgr := New(Options{Server: "http://ax-server:8080", Runner: fr, Log: zerolog.Nop()})
	a, err := mgr.GetActor(context.Background(), "alwayson", "")
	if err != nil {
		t.Fatalf("GetActor: %v", err)
	}
	if a.State != "Running" || a.ActorID != "act-999" || a.Age != "10m" {
		t.Fatalf("unexpected actor: %+v", a)
	}
}

func TestCreateActorAppliesAndResumes(t *testing.T) {
	fr := &fakeRunner{
		fn: func(args []string, _ string) (string, string, error) {
			if len(args) >= 3 && args[2] == "apply" {
				return "task/probe applied", "", nil
			}
			return "task/probe resumed", "", nil
		},
	}
	mgr := New(Options{Server: "http://ax-server:8080", Runner: fr, Log: zerolog.Nop()})
	res, err := mgr.CreateActor(context.Background(), CreateRequest{
		Name:      "probe",
		Image:     "busybox:1.37-musl",
		Commands:  []string{"/bin/sh", "-c", "echo hi"},
		Workspace: "ws-1",
		Gateway:   "gw-1",
		Debug:     true,
	})
	if err != nil {
		t.Fatalf("CreateActor: %v", err)
	}
	if !res.Applied || !res.Resumed {
		t.Fatalf("expected Applied & Resumed: %+v", res)
	}
	if len(fr.calls) != 2 {
		t.Fatalf("expected 2 CLI calls (apply + resume), got %d", len(fr.calls))
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(fr.stdins[0]), &doc); err != nil {
		t.Fatalf("manifest is not valid JSON/YAML: %v", err)
	}
	spec := doc["spec"].(map[string]any)
	if spec["debug"] != true {
		t.Fatalf("expected spec.debug=true, got %v", spec["debug"])
	}
}

func TestControlActorValidatesAction(t *testing.T) {
	fr := &fakeRunner{
		fn: func(_ []string, _ string) (string, string, error) {
			return "task/demo suspended", "", nil
		},
	}
	mgr := New(Options{Server: "http://ax-server:8080", Runner: fr, Log: zerolog.Nop()})
	res, err := mgr.ControlActor(context.Background(), "demo", "suspend", "default")
	if err != nil || !res.Success || res.Action != "suspend" {
		t.Fatalf("ControlActor suspend failed: %+v %v", res, err)
	}
	if _, err := mgr.ControlActor(context.Background(), "demo", "reboot", "default"); err == nil {
		t.Fatal("invalid action must be rejected")
	}
}
