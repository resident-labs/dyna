// Package approve gates typed operations before their executors run.
package approve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

var ErrForbidden = errors.New("forbidden")
var ErrInvalid = errors.New("invalid operation")
var ErrConflict = errors.New("operation is no longer pending")

type Entry struct {
	// RunContext overrides the operation lifetime for executors that must
	// keep serving admitted calls through the engine's shutdown drain.
	RunContext context.Context
	Ephemeral  bool
	Global     bool
	Scope      contract.Scope
	// NoExpiry keeps a request pending until it is decided or withdrawn.
	NoExpiry bool
	// Holds reports whether a session holds everything requested by args.
	Holds func(context.Context, contract.OpArgs, contract.SessionID) (bool, error)
	// RootApproves names the room setting that lets the room's root decide this kind in the room, as the owner can. Empty means only the owner.
	RootApproves contract.RootApproval
	Class        func(contract.OpArgs, contract.Principal) contract.Class
	Card         func(context.Context, contract.OpArgs, contract.Principal) contract.Card
	Check        func(context.Context, contract.OpArgs, contract.Principal) error
	Execute      func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult
	// Resume finishes an operation a previous engine left running when it shut down, as Execute does for a new one. An entry with
	// it keeps its running operations across a restart: a shutdown during Execute leaves the operation running, and the next start
	// calls Resume instead of ending it as interrupted.
	Resume func(context.Context, contract.OpID, contract.OpArgs, contract.Principal) contract.OpResult
	Decode func(json.RawMessage) (contract.OpArgs, error)
}

type Service struct {
	Store   *store.Store
	Kinds   map[contract.OpKind]Entry
	Context context.Context
	Now     func() time.Time
	Expiry  time.Duration
	ID      func(string) (string, error)
	mu      sync.Mutex
	waiters map[contract.OpID][]*waiter
}

type waiter struct {
	ctx  context.Context
	done chan runResult
}

type runResult struct {
	op  contract.Operation
	err error
}

func New(st *store.Store, ctx context.Context, kinds map[contract.OpKind]Entry, now func() time.Time, expiry time.Duration, id func(string) (string, error)) *Service {
	return &Service{Store: st, Context: ctx, Kinds: kinds, Now: now, Expiry: expiry, ID: id, waiters: make(map[contract.OpID][]*waiter)}
}

func (s *Service) event(room contract.RoomID, from contract.Principal, body contract.EventBody) (contract.Event, error) {
	id, err := s.ID("ev_")
	return contract.Event{ID: contract.EventID(id), Time: s.Now(), Room: room, From: from, Body: body}, err
}
func delivery(to contract.SessionID) []contract.Delivery {
	if to == "" {
		return nil
	}
	return []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: to}, Surface: contract.SurfaceSession, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}, Wake: true}}
}
func (s *Service) access(ctx context.Context, who contract.Principal, room contract.RoomID) error {
	if who.Kind == contract.PrincipalOwner {
		return nil
	}
	if who.Kind != contract.PrincipalSession {
		return ErrForbidden
	}
	session, err := s.Store.Session(ctx, who.Session)
	if err != nil {
		return err
	}
	if session.Room != room {
		return ErrForbidden
	}
	return nil
}
func (s *Service) Submit(ctx context.Context, who contract.Principal, input contract.Operation) (contract.Operation, error) {
	return s.submit(ctx, who, input, nil, "")
}

// SubmitWithClientID binds a retry key to the created or deduplicated operation.
func (s *Service) SubmitWithClientID(ctx context.Context, who contract.Principal, input contract.Operation, clientID string) (contract.Operation, error) {
	return s.submit(ctx, who, input, nil, clientID)
}

// SubmitEphemeral runs an owner action whose secrets must not enter its record.
func (s *Service) SubmitEphemeral(ctx context.Context, who contract.Principal, input contract.Operation, execute func(context.Context) contract.OpResult) (contract.Operation, error) {
	if execute == nil {
		return contract.Operation{}, ErrInvalid
	}
	return s.submit(ctx, who, input, execute, "")
}

// Replay looks up a caller's earlier submission without requiring a new run
// to be admissible. An empty operation means there is no matching submission.
func (s *Service) Replay(ctx context.Context, who contract.Principal, input contract.Operation, clientID string) (contract.Operation, error) {
	if err := s.access(ctx, who, input.Room); err != nil {
		return contract.Operation{}, err
	}
	if clientID != "" {
		previous, err := s.Store.ReadReplayOperation(ctx, who, clientID)
		if err != nil {
			return contract.Operation{}, err
		}
		if previous.Operation.ID != "" {
			return s.decodeReplay(previous, input)
		}
	}
	return contract.Operation{}, nil
}

func (s *Service) submit(ctx context.Context, who contract.Principal, input contract.Operation, execute func(context.Context) contract.OpResult, clientID string) (contract.Operation, error) {
	if op, err := s.Replay(ctx, who, input, clientID); err != nil || op.ID != "" {
		return op, err
	}
	if input.Args == nil {
		return contract.Operation{}, ErrInvalid
	}
	if scoped, ok := input.Args.(interface{ OperationRoom() contract.RoomID }); ok && scoped.OperationRoom() != input.Room {
		return contract.Operation{}, ErrInvalid
	}
	kind := input.Args.OpKind()
	entry, ok := s.Kinds[kind]
	if !ok {
		return contract.Operation{}, ErrInvalid
	}
	if (input.Room == "") != entry.Global || (entry.Global && who.Kind != contract.PrincipalOwner) || entry.Ephemeral != (execute != nil) || (entry.Ephemeral && !entry.Global) {
		return contract.Operation{}, ErrForbidden
	}
	if execute != nil {
		entry.Execute = func(ctx context.Context, _ contract.OpID, _ contract.OpArgs, _ contract.Principal) contract.OpResult {
			return execute(ctx)
		}
	}
	checkErr := entry.Check(ctx, input.Args, who)
	args, err := json.Marshal(input.Args)
	if err != nil {
		return contract.Operation{}, err
	}
	class := entry.Class(input.Args, who)
	if entry.Global && class != contract.ClassOwner {
		return contract.Operation{}, ErrInvalid
	}
	immediate := who.Kind == contract.PrincipalOwner || class == contract.ClassAuto
	now := s.Now()
	id, err := s.ID("op_")
	if err != nil {
		return contract.Operation{}, err
	}
	card := entry.Card(ctx, input.Args, who)

	decider, err := s.Decider(ctx, contract.Operation{Room: input.Room, By: who, Args: input.Args, Kind: kind})
	if err != nil {
		return contract.Operation{}, err
	}
	if !immediate && entry.Holds != nil && who.Kind == contract.PrincipalSession {
		immediate, err = entry.Holds(ctx, input.Args, who.Session)
		if err != nil {
			return contract.Operation{}, err
		}
	}
	op := contract.Operation{Decider: decider, ID: contract.OpID(id), Kind: kind, Room: input.Room, By: who, Args: input.Args, Class: class, Card: card, State: contract.OpPending, Created: now}
	if !entry.NoExpiry {
		op.Expires = now.Add(s.Expiry)
	}
	if immediate {
		op.State = contract.OpApproved
		if entry.Holds != nil && who.Kind == contract.PrincipalSession {
			op.Decision = &contract.Decision{By: who, Approved: true, At: now}
		}
	}
	var request contract.Event
	if !immediate {
		request, err = s.event(op.Room, who, contract.OpRequested{Decider: decider, ID: op.ID, Kind: op.Kind, By: who, Class: class, Card: op.Card, Expires: op.Expires})
		if err != nil {
			return contract.Operation{}, err
		}
	}
	previous, replay, err := s.Store.SubmitOperation(ctx, store.StoredOperation{Operation: op, Args: args}, request, clientID, now, checkErr, s.expiry)
	if err != nil {
		return contract.Operation{}, err
	}
	if previous.Operation.ID != "" {
		if replay {
			return s.decodeReplay(previous, input)
		}
		previous.Operation.Args = input.Args
		return previous.Operation, nil
	}
	if !immediate {
		return op, nil
	}
	s.mu.Lock()
	w := &waiter{ctx: ctx, done: make(chan runResult, 1)}
	s.waiters[op.ID] = append(s.waiters[op.ID], w)
	s.mu.Unlock()
	go s.start(op, entry, false)
	return s.await(op, w)
}

// await returns the operation as it ends, or as it is when the waiter's context ends first.
func (s *Service) await(op contract.Operation, w *waiter) (contract.Operation, error) {
	select {
	case result := <-w.done:
		return result.op, result.err
	case <-w.ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		select {
		case result := <-w.done:
			return result.op, result.err
		default:
		}
		s.waiters[op.ID] = slices.DeleteFunc(s.waiters[op.ID], func(other *waiter) bool { return other == w })
		return op, nil
	}
}

// Wait returns an operation as it ends: at once when it has ended, else when it does, or as it is when ctx ends first. It is how
// a repeated request waits for the operation its earlier request started, whichever engine process runs it.
func (s *Service) Wait(ctx context.Context, id contract.OpID) (contract.Operation, error) {
	s.mu.Lock()
	record, err := s.Store.Operation(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return contract.Operation{}, err
	}
	if record.Operation.State != contract.OpApproved && record.Operation.State != contract.OpRunning {
		s.mu.Unlock()
		return record.Operation, nil
	}
	w := &waiter{ctx: ctx, done: make(chan runResult, 1)}
	s.waiters[id] = append(s.waiters[id], w)
	s.mu.Unlock()
	return s.await(record.Operation, w)
}

func (s *Service) decodeReplay(record store.StoredOperation, input contract.Operation) (contract.Operation, error) {
	// The API authorized the submitted kind. Never return a different kind or room.
	if record.Operation.Kind != input.Kind || record.Operation.Room != input.Room {
		return contract.Operation{}, ErrForbidden
	}
	entry, ok := s.Kinds[record.Operation.Kind]
	if !ok {
		return contract.Operation{}, ErrInvalid
	}
	args, err := entry.Decode(record.Args)
	record.Operation.Args = args
	return record.Operation, err
}

func (s *Service) Decide(ctx context.Context, who contract.Principal, id contract.OpID, state contract.OpState, reason string) error {
	record, err := s.Store.Operation(ctx, id)
	if err != nil {
		return err
	}
	op := record.Operation
	if err := s.access(ctx, who, op.Room); err != nil {
		return err
	}
	entry, known := s.Kinds[op.Kind]

	if who.Kind != contract.PrincipalOwner && (state != contract.OpWithdrawn || who != op.By) {
		if state == contract.OpWithdrawn {
			return ErrForbidden
		}
		tree, err := s.Store.RoomTree(ctx, op.Room)
		if err != nil {
			return err
		}
		allowed := false
		if entry.Holds != nil && tree.Manages(who.Session, op.By.Session) {
			args, err := entry.Decode(record.Args)
			if err != nil {
				return err
			}
			allowed, err = entry.Holds(ctx, args, who.Session)
			if err != nil {
				return err
			}
		} else if entry.RootApproves != "" && tree.IsMember(who.Session) {
			_, allowed, err = s.Store.RoomRootApproves(ctx, op.Room, entry.RootApproves)
			if err != nil {
				return err
			}
		}
		if !allowed {
			return ErrForbidden
		}
	}
	if state == contract.OpApproved {
		if !known {
			return ErrInvalid
		}
		op.Args, err = entry.Decode(record.Args)
		if err != nil {
			return err
		}
	}
	decision := contract.Decision{By: who, Approved: state == contract.OpApproved, Reason: reason, At: s.Now()}
	event, err := s.event(op.Room, who, contract.OpDecided{ID: op.ID, State: state, Decision: decision})
	if err != nil {
		return err
	}
	var notify []contract.Delivery
	if state == contract.OpDenied || state == contract.OpWithdrawn && who != op.By {
		notify = delivery(op.By.Session)
	}
	expired, changed, err := s.Store.DecideOperation(ctx, op, state, decision, event, notify, s.Now, s.expiry)
	if err != nil {
		return err
	}
	if expired || !changed {
		return ErrConflict
	}
	if state == contract.OpApproved {
		op.State = state
		op.Decision = &decision
		go s.start(op, entry, false)
	}
	return nil
}

func (s *Service) expiry(op contract.Operation) (contract.Decision, contract.Event, []contract.Delivery, error) {
	d := contract.Decision{By: contract.Principal{Kind: contract.PrincipalEngine}, At: s.Now(), Reason: "expired"}
	event, err := s.event(op.Room, d.By, contract.OpDecided{ID: op.ID, State: contract.OpExpired, Decision: d})
	return d, event, delivery(op.By.Session), err
}

func (s *Service) Expire(ctx context.Context) error {
	ops, err := s.Store.Operations(ctx, "", contract.OpPending, s.Now())
	if err != nil {
		return err
	}
	for _, record := range ops {
		if err := s.Store.ExpireOperation(ctx, record.Operation, s.expiry); err != nil {
			return err
		}
	}
	return nil
}

// start runs an operation, or with resumed set, finishes one a previous engine left running.
func (s *Service) start(op contract.Operation, entry Entry, resumed bool) {
	err := s.run(op, entry, resumed)
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ws := s.waiters[op.ID]; len(ws) > 0 {
		delete(s.waiters, op.ID)
		for _, w := range ws {
			w.done <- runResult{op: op, err: err}
		}
	} else {
		slog.Error("operation execution failed", "operation", op.ID, "error", err)
	}
}
func (s *Service) run(op contract.Operation, entry Entry, resumed bool) error {
	ctx := entry.RunContext
	if ctx == nil {
		ctx = s.Context
	}
	if !resumed {
		changed, err := s.Store.ChangeOperation(ctx, op, contract.OpRunning, nil, contract.Event{}, nil)
		if errors.Is(err, store.ErrTaskEnded) {
			// No claim: settle directly from approved, including on recovery.
			return s.finish(ctx, op, contract.OpResult{Error: err.Error(), Cause: contract.CauseStale})
		}
		if err != nil {
			return err
		}
		if !changed {
			return fmt.Errorf("operation %s is not approved", op.ID)
		}
		op.State = contract.OpRunning
	}

	result := contract.OpResult{}
	if resumed {
		// A resumed run answers for its own grant: what becomes of a run whose grant is gone is the kind's to say.
		result = entry.Resume(ctx, op.ID, op.Args, op.By)
	} else if err := entry.Check(ctx, op.Args, op.By); err != nil {
		result.Error = "stale: " + err.Error()
		result.Cause = contract.CauseStale
	} else if err := s.Store.CheckTaskAdmission(ctx, op.By.Session); err != nil {
		// Check can wait on a remote service. Don't execute on stale authority.
		result = contract.OpResult{Error: err.Error(), Cause: contract.CauseStale}
	} else {
		result = entry.Execute(ctx, op.ID, op.Args, op.By)
	}
	if entry.Resume != nil && ctx.Err() != nil {
		// The engine is shutting down under the run, which goes on elsewhere: the next start resumes it.
		return nil
	}
	err := s.finish(ctx, op, result)
	if err != nil {
		err = s.finish(context.WithoutCancel(ctx), op, result)
	}
	return err
}
func (s *Service) finish(ctx context.Context, op contract.Operation, result contract.OpResult) error {
	state := contract.OpDone
	if result.Error != "" || result.ExitCode != 0 {
		state = contract.OpFailed
	}
	event, err := s.event(op.Room, contract.Principal{Kind: contract.PrincipalEngine}, contract.OpRan{ID: op.ID, State: state, Result: result})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var live []*waiter
	for _, w := range s.waiters[op.ID] {
		if w.ctx.Err() == nil {
			live = append(live, w)
		}
	}
	delete(s.waiters, op.ID)
	var notify []contract.Delivery
	if len(live) == 0 {
		notify = delivery(op.By.Session)
	}
	changed, err := s.Store.ChangeOperation(ctx, op, state, &result, event, notify)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("operation %s is not claimed", op.ID)
	}
	op.State = state
	op.Result = &result
	for _, w := range live {
		w.done <- runResult{op: op}
	}
	return nil
}
func (s *Service) Recover(ctx context.Context) error {
	running, err := s.Store.Operations(ctx, "", contract.OpRunning, time.Time{})
	if err != nil {
		return err
	}
	for _, record := range running {
		if entry := s.Kinds[record.Operation.Kind]; entry.Resume != nil {
			record.Operation.Args, err = entry.Decode(record.Args)
			if err != nil {
				return err
			}
			go s.start(record.Operation, entry, true)
			continue
		}
		message := "interrupted: outcome unknown"
		if record.Operation.Kind == "pr.open" {
			message += "; check whether the PR exists before opening another"
		}
		if err := s.finish(ctx, record.Operation, contract.OpResult{Error: message, Cause: contract.CauseInterrupted}); err != nil {
			return err
		}
	}
	approved, err := s.Store.Operations(ctx, "", contract.OpApproved, time.Time{})
	if err != nil {
		return err
	}
	for _, record := range approved {
		entry, ok := s.Kinds[record.Operation.Kind]
		if !ok {
			return ErrInvalid
		}
		record.Operation.Args, err = entry.Decode(record.Args)
		if err != nil {
			return err
		}
		go s.start(record.Operation, entry, false)
	}
	return nil
}
func (s *Service) List(ctx context.Context, who contract.Principal, room contract.RoomID) ([]contract.Operation, error) {
	if err := s.access(ctx, who, room); err != nil {
		return nil, err
	}
	records, err := s.Store.Operations(ctx, room, contract.OpPending, time.Time{})
	if err != nil {
		return nil, err
	}
	var out []contract.Operation
	for _, record := range records {
		entry, ok := s.Kinds[record.Operation.Kind]
		if !ok {
			return nil, errors.New("unknown operation kind")
		}
		record.Operation.Args, err = entry.Decode(record.Args)
		if err != nil {
			return nil, err
		}
		record.Operation.Decider, err = s.Decider(ctx, record.Operation)
		if err != nil {
			return nil, err
		}
		out = append(out, record.Operation)
	}
	return out, nil
}

// Decider computes the nearest current holder above the requester; empty means the owner. Any member may decide what one of
// them is asked.
func (s *Service) Decider(ctx context.Context, op contract.Operation) (contract.SessionID, error) {
	entry := s.Kinds[op.Kind]
	if op.By.Kind != contract.PrincipalSession {
		return "", nil
	}
	tree, err := s.Store.RoomTree(ctx, op.Room)
	if err != nil {
		return "", err
	}
	if entry.Holds != nil {
		for parent := tree.Parent(op.By.Session); parent != ""; parent = tree.Parent(parent) {
			holds, err := entry.Holds(ctx, op.Args, parent)
			if err != nil {
				return "", err
			}
			if holds {
				if tree.IsMember(parent) {
					return tree.Answers(parent), nil
				}
				return parent, nil
			}
		}
	} else if entry.RootApproves != "" {
		_, on, err := s.Store.RoomRootApproves(ctx, op.Room, entry.RootApproves)
		if err != nil {
			return "", err
		}
		if on {
			return tree.Answers(op.By.Session), nil
		}
	}
	return "", nil
}

// DeciderForID reads the arguments before resolving current authority.
func (s *Service) DeciderForID(ctx context.Context, id contract.OpID) (contract.SessionID, error) {
	record, err := s.Store.Operation(ctx, id)
	if err != nil {
		return "", err
	}
	entry, ok := s.Kinds[record.Operation.Kind]
	if !ok {
		return "", nil
	}
	record.Operation.Args, err = entry.Decode(record.Args)
	if err != nil {
		return "", err
	}
	return s.Decider(ctx, record.Operation)
}
