package engine

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

func (s *Service) taskRoom(ctx context.Context, caller contract.Principal, room contract.RoomID) (contract.RoomID, *contract.Error) {
	if room == "" {
		if caller.Kind != contract.PrincipalSession {
			return "", invalid("room is required")
		}
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return "", failure(err)
		}
		room = session.Room
	} else if e := s.roomAccess(ctx, caller, room); e != nil {
		return "", e
	} else if err := s.store.RoomExists(ctx, room); err != nil {
		return "", failure(err)
	}
	if caller.Kind != contract.PrincipalOwner {
		tree, err := s.store.RoomTree(ctx, room)
		if err != nil {
			return "", failure(err)
		}
		if !tree.IsMember(caller.Session) {
			return "", forbidden()
		}
	}
	return room, nil
}

func (s *Service) TaskStart(ctx context.Context, caller contract.Principal, req contract.TaskStartRequest) (contract.TaskStartResponse, *contract.Error) {
	var out contract.TaskStartResponse
	room, e := s.taskRoom(ctx, caller, req.Room)
	if e != nil {
		return out, e
	}
	req.Room = room
	if strings.TrimSpace(req.ClientID) == "" || strings.TrimSpace(req.Goal) == "" || strings.TrimSpace(req.DoneWhen) == "" {
		return out, invalid("a task needs a stable clientId, goal and doneWhen")
	}
	if existing, err := s.store.TaskByClientID(ctx, room, req.ClientID); err == nil {
		return contract.TaskStartResponse{Task: existing}, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return out, failure(err)
	}
	duration := 24 * time.Hour
	if req.Duration != "" {
		var err error
		duration, err = req.Duration.Parse()
		if err != nil || duration < time.Millisecond || duration > 24*time.Hour {
			return out, invalid("task duration must be from 1ms to 24h, for example 30m")
		}
	}
	var every time.Duration
	if req.Ongoing != (req.Every != "") {
		return out, invalid("ongoing and every must be set together")
	}
	if req.Ongoing {
		if req.Compose != "" {
			return out, invalid("ongoing tasks cannot use compose")
		}
		if every, e = checkEvery(req.Every); e != nil {
			return out, e
		}
	}
	if _, e := s.startChild(ctx, caller, req.SessionStart(), duration, every); e != nil {
		return out, e
	}
	task, err := s.store.TaskByClientID(ctx, room, req.ClientID)
	if err != nil {
		return out, failure(err)
	}
	return contract.TaskStartResponse{Task: task}, nil
}

func (s *Service) TaskList(ctx context.Context, caller contract.Principal, req contract.TaskListRequest) (contract.TaskListResponse, *contract.Error) {
	room, e := s.taskRoom(ctx, caller, req.Room)
	if e != nil {
		return contract.TaskListResponse{}, e
	}
	tasks, err := s.store.ListTasks(ctx, room, req.All)
	if err != nil {
		return contract.TaskListResponse{}, failure(err)
	}
	if tasks == nil {
		tasks = []contract.Task{}
	}
	return contract.TaskListResponse{Tasks: tasks}, nil
}

func (s *Service) TaskCancel(ctx context.Context, caller contract.Principal, req contract.TaskCancelRequest) (contract.TaskCancelResponse, *contract.Error) {
	var out contract.TaskCancelResponse
	room, e := s.taskRoom(ctx, caller, req.Room)
	if e != nil {
		return out, e
	}
	if req.Lead == "" {
		return out, invalid("lead is required; task list shows the session ID")
	}
	if err := s.store.CancelTask(ctx, room, caller, req.Lead); err != nil {
		return out, failure(err)
	}
	return out, nil
}

// TaskDone ends the calling lead's own task with its result.
func (s *Service) TaskDone(ctx context.Context, caller contract.Principal, req contract.TaskDoneRequest) (contract.TaskDoneResponse, *contract.Error) {
	var out contract.TaskDoneResponse
	if caller.Kind != contract.PrincipalSession {
		return out, forbidden()
	}
	if req.Summary == "" {
		return out, invalid("say in summary what the task achieved")
	}
	if e := checkLength("summary", req.Summary, 16000, "a file"); e != nil {
		return out, e
	}
	session, e := s.callerSession(ctx, caller)
	if e != nil {
		return out, e
	}
	event, err := s.event(session.Room, caller, contract.GoalEnded{})
	if err != nil {
		return out, failure(err)
	}
	out, err = s.store.EndTask(ctx, req.Summary, event)
	var refusal *store.TaskRefusal
	if errors.As(err, &refusal) {
		return out, invalid(refusal.Message)
	}
	if err != nil {
		return out, failure(err)
	}
	return out, nil
}

// RunTaskDeadlines reconstructs the earliest absolute deadline on startup.
// A start committed during a query leaves a poke, so the timer cannot miss
// an earlier assignment. Admission never relies on this timer firing on time.
func (s *Service) RunTaskDeadlines(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); s.runSettlements(ctx) }()
	defer func() { <-done }()
	for ctx.Err() == nil {
		next, err := s.store.NextTaskDeadline(ctx)
		if err == nil && !next.IsZero() && !next.After(time.Now()) {
			err = s.store.ExpireTasks(ctx, time.Now())
			if err == nil {
				continue
			}
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("task deadlines: %v", err)
			next = time.Now().Add(time.Minute)
		}
		var alarm <-chan time.Time
		if !next.IsZero() {
			alarm = time.After(time.Until(next))
		}
		select {
		case <-ctx.Done():
			return
		case <-alarm:
		case <-s.taskPoke:
		}
	}
}
