package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/triageagent-dev/alwayson/internal/actors"
	"github.com/triageagent-dev/alwayson/internal/scheduler"
)

const (
	descListActors          = "List Agent Substrate / AX tasks (actors) from ax-server. Returns available=false with an explanation if ax-server is blocked by NetworkPolicy."
	descGetActor            = "Describe a single AX task / actor by name and optional atespace/namespace."
	descCreateActor         = "Create (apply and optionally resume) an AX task / actor on Agent Substrate with image, commands, and optional workspace, gateway, and debug settings."
	descControlActor        = "Control an existing AX task / actor lifecycle: suspend (gVisor checkpoint), resume (restore), or delete."
	descScheduleTask        = "Schedule a delayed or recurring task backed by x-ray memory (project=alwayson-scheduler). Supports kind=cluster_report (default, e.g. delay='5m' or '20s') and kind=actor_task."
	descListScheduledTasks  = "List scheduled, running, completed, failed, and cancelled tasks along with completion timestamps, report_key (cluster-report:<id>), and report_preview."
	descCancelScheduledTask = "Cancel a scheduled task by its id and persist the cancelled status in x-ray memory."
)

func atespaceArg(atespace, namespace string) string {
	if s := strings.TrimSpace(atespace); s != "" {
		return s
	}
	return strings.TrimSpace(namespace)
}

func (s *Server) listActors(ctx context.Context, _ *mcp.CallToolRequest, in listActorsArgs) (*mcp.CallToolResult, actors.ListResult, error) {
	if s == nil || s.src.Actors == nil {
		return nil, actors.ListResult{Available: false, Actors: []actors.Actor{}, Note: "actor manager is not configured"}, nil
	}
	res, err := s.src.Actors.ListActors(ctx, atespaceArg(in.Atespace, in.Namespace))
	if res.Actors == nil {
		res.Actors = []actors.Actor{}
	}
	return nil, res, err
}

func (s *Server) getActor(ctx context.Context, _ *mcp.CallToolRequest, in getActorArgs) (*mcp.CallToolResult, actors.Actor, error) {
	if s == nil || s.src.Actors == nil {
		return nil, actors.Actor{}, fmt.Errorf("actor manager is not configured")
	}
	a, err := s.src.Actors.GetActor(ctx, in.Name, atespaceArg(in.Atespace, in.Namespace))
	return nil, a, err
}

func (s *Server) createActor(ctx context.Context, _ *mcp.CallToolRequest, in createActorArgs) (*mcp.CallToolResult, actors.CreateResult, error) {
	if s == nil || s.src.Actors == nil {
		return nil, actors.CreateResult{}, fmt.Errorf("actor manager is not configured")
	}
	res, err := s.src.Actors.CreateActor(ctx, actors.CreateRequest{
		Name:       in.Name,
		Atespace:   atespaceArg(in.Atespace, in.Namespace),
		Image:      in.Image,
		Commands:   in.Commands,
		Workspace:  in.Workspace,
		Gateway:    in.Gateway,
		Debug:      in.Debug,
		AutoResume: in.AutoResume,
	})
	return nil, res, err
}

func (s *Server) controlActor(ctx context.Context, _ *mcp.CallToolRequest, in controlActorArgs) (*mcp.CallToolResult, actors.ControlResult, error) {
	if s == nil || s.src.Actors == nil {
		return nil, actors.ControlResult{}, fmt.Errorf("actor manager is not configured")
	}
	res, err := s.src.Actors.ControlActor(ctx, in.Name, in.Action, atespaceArg(in.Atespace, in.Namespace))
	return nil, res, err
}

func (s *Server) scheduleTask(ctx context.Context, _ *mcp.CallToolRequest, in scheduleTaskArgs) (*mcp.CallToolResult, scheduler.Job, error) {
	if s == nil || s.src.Scheduler == nil {
		return nil, scheduler.Job{}, fmt.Errorf("task scheduler is not configured")
	}
	job, err := s.src.Scheduler.Schedule(ctx, scheduler.ScheduleRequest{
		Name:       in.Name,
		Delay:      in.Delay,
		Interval:   in.Interval,
		Kind:       in.Kind,
		Prompt:     in.Prompt,
		ActorName:  in.ActorName,
		ActorImage: in.ActorImage,
		Commands:   in.Commands,
		Atespace:   in.Atespace,
	})
	return nil, job, err
}

func (s *Server) listScheduledTasks(_ context.Context, _ *mcp.CallToolRequest, in listScheduledTasksArgs) (*mcp.CallToolResult, listScheduledTasksOut, error) {
	if s == nil || s.src.Scheduler == nil {
		return nil, listScheduledTasksOut{Tasks: []scheduler.Job{}, Note: "task scheduler is not configured"}, nil
	}
	tasks := s.src.Scheduler.List(in.Status)
	if tasks == nil {
		tasks = []scheduler.Job{}
	}
	out := listScheduledTasksOut{Tasks: tasks, Total: len(tasks)}
	if len(tasks) == 0 {
		out.Note = "no scheduled tasks"
	}
	return nil, out, nil
}

func (s *Server) cancelScheduledTask(ctx context.Context, _ *mcp.CallToolRequest, in cancelScheduledTaskArgs) (*mcp.CallToolResult, scheduler.Job, error) {
	if s == nil || s.src.Scheduler == nil {
		return nil, scheduler.Job{}, fmt.Errorf("task scheduler is not configured")
	}
	job, err := s.src.Scheduler.Cancel(ctx, in.ID)
	return nil, job, err
}
