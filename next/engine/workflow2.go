package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/workflowmeta"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/pig"
)

const workflowScriptBytes = 1 << 20

func (s *Service) workflowRoom(ctx context.Context, caller contract.Principal, room contract.RoomID) (contract.RoomID, *contract.Error) {
	if room == "" && caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return "", failure(err)
		}
		room = session.Room
	}
	if room == "" {
		return "", invalid("room is required")
	}
	return room, s.roomAccess(ctx, caller, room)
}

// statusLineRunes bounds a status() line: one line that the web shows whole or nearly.
const statusLineRunes = 200

// statusLine is a script's status() text as one line.
func statusLine(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	if runes := []rune(line); len(runes) > statusLineRunes {
		line = string(runes[:statusLineRunes-1]) + "…"
	}
	return line
}

// workflowProfiles reads worker choices, caps and model definitions from one revision. Keep the declared
// order even if a profile was removed, so a bare agent() call does not silently switch defaults.
func (s *Service) workflowProfiles(names []contract.ProfileName) ([]contract.WorkflowProfile, []contract.TextOnlyModel) {
	profiles := make([]contract.WorkflowProfile, 0, len(names))
	view, models, release := s.readProfiles()
	defer release()
	for _, name := range names {
		p, err := view(name)
		if err != nil {
			profiles = append(profiles, contract.WorkflowProfile{Name: name, Unavailable: true})
			continue
		}
		profiles = append(profiles, p.workflowProfile())
	}
	return profiles, slices.Clone(models)
}

// workflowProfile is a profile as an agent in a box needs it: its model, compaction trigger and concurrency limit.
func (p conversationProfile) workflowProfile() contract.WorkflowProfile {
	return contract.WorkflowProfile{Name: p.Profile, Model: p.Model, ModelInstructions: prompt.ModelInstructions(p.Model), CompactTokens: p.CompactTokens, MaxConcurrent: p.MaxConcurrent}
}

// Workflows v2 (workflow.*): a run's script runs in the box of the session that started it, its owner, and its agents are the
// owner's in-box agents. The engine keeps the record: runs, nodes (with agent results as the cache a restarted script reads) and
// inboxes; it tells the box what to run and the owner what came of it.

const (
	// agentSlotMemory is what one workflow agent is given; agentSlotReserve is left for the owner's own turn.
	agentSlotMemory  = 512 << 20
	agentSlotReserve = 1 << 30
	// workflow2KeyBytes bounds a node key, a label and an item key.
	workflow2KeyBytes = 256
	// workflow2Items is how many recent items workflow2.status reads when the request names no number, and workflow2MaxItems the most.
	workflow2Items    = 30
	workflow2MaxItems = 200
	// workflow2FailedNames bounds the failed nodes a run's result names.
	workflow2FailedNames = 20
)

// workflow2Name is a run's meta.name, which is also its inbox's name.
var workflow2Name = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// agentSlots is how many workflow agents a box of this memory runs at once.
func agentSlots(memory int64) int {
	return int(max(1, (memory-agentSlotReserve)/agentSlotMemory))
}

// workflow2Meta reads a script’s meta, refusing settings that try to select another box.
func workflow2Meta(script string) (workflowmeta.Meta, *contract.Error) {
	if len(script) > workflowScriptBytes {
		return workflowmeta.Meta{}, invalid("the script is over 1 MiB")
	}
	meta, err := workflowmeta.Parse(script)
	if err != nil {
		return meta, invalid(err.Error())
	}
	for _, field := range []struct {
		name string
		set  bool
	}{{"size", meta.Size != ""}, {"gpu", meta.GPU != 0}, {"host", meta.Host != ""}, {"repo", meta.Repo != ""}} {
		if field.set {
			return meta, invalid("meta." + field.name + " went with workflows v1: a run uses its owner's box; to run in a bigger or other box, start a child session with that box and let it run the workflow")
		}
	}
	if !workflow2Name.MatchString(meta.Name) {
		return meta, invalid("meta.name must be letters, digits, dots, underscores or hyphens, at most 64 of them, and start with a letter or digit")
	}
	return meta, nil
}

// Workflow2Run starts a run owned by the calling session, or gives one of its runs its next script version.
func (s *Service) Workflow2Run(ctx context.Context, caller contract.Principal, req contract.Workflow2RunRequest) (contract.Workflow2RunResponse, *contract.Error) {
	var response contract.Workflow2RunResponse
	if caller.Kind != contract.PrincipalSession {
		return response, invalid("a workflow runs in a session's box: start it from a session")
	}
	owner, problem := s.callerSession(ctx, caller)
	if problem != nil {
		return response, problem
	}
	if owner.Closing {
		return response, &contract.Error{Code: contract.ErrSessionClosing, Message: "this session is closing"}
	}
	if len(req.ClientID) > 64 {
		return response, invalid("clientId is longer than 64 characters")
	}
	if req.Args != "" && !json.Valid([]byte(req.Args)) {
		return response, invalid("args is not JSON")
	}
	meta, problem := workflow2Meta(req.Script)
	if problem != nil {
		return response, problem
	}
	if req.Continue != "" {
		run, err := s.store.Workflow2Run(ctx, req.Continue)
		if errors.Is(err, store.ErrNotFound) || err == nil && run.Session != owner.ID {
			return response, &contract.Error{Code: contract.ErrNotFound, Message: "no workflow run " + string(req.Continue) + " of yours; workflow list shows your runs"}
		}
		if err != nil {
			return response, failure(err)
		}
		run.Script = req.Script
		return s.saveWorkflow2(ctx, owner, run, meta, nil)
	}
	value, err := id("wf_", s.now())
	if err != nil {
		return response, failure(err)
	}
	run := store.Workflow2Run{ID: contract.WorkflowRunID(value), Room: owner.Room, Session: owner.ID, Name: meta.Name, Script: req.Script, Args: req.Args, ClientID: req.ClientID, Started: s.now()}
	return s.saveWorkflow2(ctx, owner, run, meta, nil)
}

// Workflow2Script reads the source only for the owner's editor, not the graph or its live updates.
func (s *Service) Workflow2Script(ctx context.Context, caller contract.Principal, req contract.Workflow2ScriptRequest) (contract.Workflow2ScriptResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalOwner {
		return contract.Workflow2ScriptResponse{}, forbidden()
	}
	run, problem := s.readWorkflow2(ctx, req.Run)
	if problem != nil {
		return contract.Workflow2ScriptResponse{}, problem
	}
	return contract.Workflow2ScriptResponse{Script: run.Script, Version: run.Version, State: run.State}, nil
}

// Workflow2Apply can only continue an existing run. It acts as the human, not as a turn of the session that owns the box.
func (s *Service) Workflow2Apply(ctx context.Context, caller contract.Principal, req contract.Workflow2ApplyRequest) (contract.Workflow2ApplyResponse, *contract.Error) {
	var response contract.Workflow2ApplyResponse
	if caller.Kind != contract.PrincipalOwner {
		return response, forbidden()
	}
	if req.Version < 1 {
		return response, invalid("a workflow edit requires the current script version")
	}
	run, problem := s.readWorkflow2(ctx, req.Run)
	if problem != nil {
		return response, problem
	}
	meta, problem := workflow2Meta(req.Script)
	if problem != nil {
		return response, problem
	}
	owner, err := s.store.Session(ctx, run.Session)
	if err != nil {
		return response, failure(err)
	}
	run.Script = req.Script
	return s.saveWorkflow2(ctx, owner, run, meta, &store.Workflow2Edit{Version: req.Version, Restart: req.Restart})
}

func (s *Service) saveWorkflow2(ctx context.Context, owner store.Session, run store.Workflow2Run, meta workflowmeta.Meta, edit *store.Workflow2Edit) (contract.Workflow2RunResponse, *contract.Error) {
	var response contract.Workflow2RunResponse
	if meta.Name != run.Name {
		return response, invalid(fmt.Sprintf("a continued run keeps its meta.name, %q, and this script has %q; a different name is a new run", run.Name, meta.Name))
	}
	var changed bool
	var err error
	for {
		var snapshot store.ProviderActivations
		snapshot, err = s.store.ProviderActivations(ctx)
		if err != nil {
			return response, failure(err)
		}
		// Read the credentials' model lists once, outside the registry lock.
		// ACP accounts have no credentials in the proxy's catalog.
		var catalog accountCatalog
		var catalogErr error
		for provider := range snapshot.Providers {
			if provider != contract.ProviderAgy && provider != contract.ProviderVibe {
				catalog, catalogErr = s.providerGate.catalog(ctx)
				break
			}
		}
		read := func(context.Context) (accountCatalog, error) { return catalog, catalogErr }
		view, _, release := s.readProfiles()
		placement, wait, problem := s.workflow2Placement(ctx, owner, meta.Profiles, snapshot, read, view)
		// Let the writer recognize a retry even if a new run would be refused.
		var saved store.Workflow2Run
		if run.Version == 0 {
			run.Description, run.Profiles, run.Inbox = meta.Description, meta.Profiles, meta.Inbox
			saved, changed, err = s.store.InsertWorkflow2Run(ctx, run, placement)
		} else {
			saved, changed, err = s.store.ContinueWorkflow2Run(ctx, run.ID, run.Script, meta.Description, meta.Profiles, meta.Inbox, edit, placement)
		}
		release()
		if errors.Is(err, store.ErrTaskWorkflow) {
			return response, &contract.Error{Code: contract.ErrForbidden, Message: err.Error()}
		}
		if errors.Is(err, store.ErrWorkflow2Placement) && problem != nil {
			return response, problem
		}
		if errors.Is(err, store.ErrWorkflow2Placement) && wait != nil {
			if err := s.waitProvider(ctx, wait); err != nil {
				return response, failure(err)
			}
		} else if !errors.Is(err, store.ErrAdmissionStale) {
			run = saved
			break
		}
		// Retry activation changes, never start under a different owner profile.
		current, err := s.store.Session(ctx, owner.ID)
		if err != nil {
			return response, failure(err)
		}
		if current.Profile != owner.Profile {
			return response, &contract.Error{Code: contract.ErrConflict, Message: "the owner profile changed; retry the workflow"}
		}
	}
	if err == nil && !changed {
		// A repeated client ID or unchanged script needs no start: the box
		// could finish that version before it arrives.
		return contract.Workflow2RunResponse{Run: run.ID, Version: run.Version}, nil
	}
	if errors.Is(err, store.ErrWorkflow2Stale) {
		return response, &contract.Error{Code: contract.ErrStale, Message: err.Error()}
	}
	if errors.Is(err, store.ErrWorkflow2Changed) || errors.Is(err, store.ErrWorkflow2Paused) || errors.Is(err, store.ErrWorkflow2Placement) {
		return response, &contract.Error{Code: contract.ErrConflict, Message: err.Error()}
	}
	if errors.Is(err, store.ErrWorkflow2InboxChange) {
		return response, invalid("a live run keeps its meta.inbox; stop it and start a new run, or continue it once it has ended")
	}
	var taken *store.Workflow2NameTaken
	if errors.As(err, &taken) {
		return response, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("run %s already takes the items of inbox %s in this room; continue it with --continue %s, or stop it", taken.Run, run.Name, taken.Run)}
	}
	if err != nil {
		return response, failure(err)
	}
	s.startWorkflow2(ctx, run)
	s.publishWorkflow2(ctx, run.ID)
	return contract.Workflow2RunResponse{Run: run.ID, Version: run.Version}, nil
}

// boxWorkflow2 is a live run as its owner's box runs it.
func (s *Service) boxWorkflow2(run store.Workflow2Run) contract.BoxWorkflow2 {
	profiles, models := s.workflowProfiles(run.Profiles)
	return contract.BoxWorkflow2{Run: run.ID, Name: run.Name, Script: run.Script, Version: run.Version, Args: run.Args, Inbox: run.Inbox, Profiles: profiles, TextOnlyModels: models}
}

// startWorkflow2 gives the owner's box the run's script. A box that is not connected reads it from its next hello, and one that is
// stopped starts again, since the run now holds it.
func (s *Service) startWorkflow2(ctx context.Context, run store.Workflow2Run) {
	if !s.sendWorkflow2(run.Session, contract.Workflow2Start{Run: s.boxWorkflow2(run)}) {
		slog.Info("workflow start waits for the box's hello", "run", run.ID, "session", run.Session)
	}
	s.reconciler.Kick()
}

// boxWorkflows2 is what a hello tells the owner's box: its live runs.
func (s *Service) boxWorkflows2(ctx context.Context, session contract.SessionID) ([]contract.BoxWorkflow2, error) {
	runs, err := s.store.LiveWorkflow2Runs(ctx, session)
	if err != nil {
		return nil, err
	}
	boxed := make([]contract.BoxWorkflow2, 0, len(runs))
	for _, run := range runs {
		boxed = append(boxed, s.boxWorkflow2(run))
	}
	return boxed, nil
}

// publishWorkflow2 tells pages a run's summary changed. The store holds it, so a failure here costs a page one update.
func (s *Service) publishWorkflow2(ctx context.Context, id contract.WorkflowRunID) {
	summary, err := s.store.Workflow2Summary(ctx, id)
	if err != nil {
		slog.Warn("workflow summary", "run", id, "err", err)
		return
	}
	summary.Status, summary.Result = harness.Mask(summary.Status), ""
	s.publishLive(summary.Room, contract.Workflow2Changed{Run: summary})
}

// publishWorkflow2Node tells open graphs a node changed.
func (s *Service) publishWorkflow2Node(ctx context.Context, run store.Workflow2Run, key string) {
	node, err := s.store.Workflow2Node(ctx, run.ID, key)
	if err != nil {
		slog.Warn("workflow node", "run", run.ID, "key", key, "err", err)
		return
	}
	maskNode(&node)
	s.publishLive(run.Room, contract.Workflow2NodeChanged{Node: node})
}

func (s *Service) publishWorkflow2Item(room contract.RoomID, item contract.Workflow2Item) {
	maskItem(&item)
	s.publishLive(room, contract.Workflow2ItemChanged{Item: item})
}

// publishLive sends a live-only event: never stored, delivered to nobody.
func (s *Service) publishLive(room contract.RoomID, body contract.EventBody) {
	event, err := s.engineEvent(room, body)
	if err != nil {
		slog.Warn("workflow event", "type", body.EventType(), "err", err)
		return
	}
	s.live.Publish(room, event, false)
}

// maskNode covers what a read can show: a label may quote a command and a reason its output.
func maskNode(node *contract.Workflow2Node) {
	node.Label, node.Reason = harness.Mask(node.Label), harness.Mask(node.Reason)
}

func maskItem(item *contract.Workflow2Item) {
	item.Text, item.Reason = harness.Mask(item.Text), harness.Mask(item.Reason)
	item.Data = harness.MaskJSON(item.Data)
}

// readWorkflow2 reads a run for a reader, naming the next step for an unknown one.
func (s *Service) readWorkflow2(ctx context.Context, id contract.WorkflowRunID) (store.Workflow2Run, *contract.Error) {
	run, err := s.store.Workflow2Run(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return run, &contract.Error{Code: contract.ErrNotFound, Message: "no workflow run " + string(id) + "; workflow list shows run IDs"}
	}
	if err != nil {
		return run, failure(err)
	}
	return run, nil
}

// managedWorkflow2 checks who manages a live run: the owner (human), the run's owner session and any session above it.
func (s *Service) managedWorkflow2(ctx context.Context, caller contract.Principal, id contract.WorkflowRunID) (store.Workflow2Run, *contract.Error) {
	run, problem := s.readWorkflow2(ctx, id)
	if problem != nil {
		return run, problem
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return run, problem
	}
	if !run.State.Live() {
		return run, &contract.Error{Code: contract.ErrConflict, Message: "run " + string(run.ID) + " has ended (" + string(run.State) + "); workflow status shows its result, and workflow run with continue opens it again"}
	}
	if problem := s.mayManageWorkflow2(ctx, caller, run.Room, run.Session); problem != nil {
		return run, problem
	}
	return run, nil
}

func (s *Service) mayManageWorkflow2(ctx context.Context, caller contract.Principal, room contract.RoomID, owner contract.SessionID) *contract.Error {
	if caller.Kind == contract.PrincipalSession && caller.Session == owner {
		return nil
	}
	tree, err := s.store.RoomTree(ctx, room)
	if err != nil {
		return failure(err)
	}
	if !tree.CanManage(caller, owner) {
		return &contract.Error{Code: contract.ErrForbidden, Message: "only the owner, the session that started a workflow or a session above it manages it"}
	}
	return nil
}

// Workflow2Send adds an item to the inbox of a live persistent run.
func (s *Service) Workflow2Send(ctx context.Context, caller contract.Principal, req contract.Workflow2SendRequest) (contract.Workflow2SendResponse, *contract.Error) {
	var response contract.Workflow2SendResponse
	roomID, problem := s.workflowRoom(ctx, caller, req.Room)
	if problem != nil {
		return response, problem
	}
	if strings.TrimSpace(req.Text) == "" && req.Data == "" {
		return response, invalid("an item needs text or data")
	}
	if req.Data != "" && !json.Valid([]byte(req.Data)) {
		return response, invalid("data is not JSON")
	}
	if len(req.Key) > workflow2KeyBytes {
		return response, invalid("key is longer than 256 bytes")
	}
	run, err := s.store.LiveInboxRun(ctx, roomID, req.Name)
	if errors.Is(err, store.ErrNotFound) {
		return response, &contract.Error{Code: contract.ErrNotFound, Message: "no run named " + req.Name + " takes items in this room; start one with meta.inbox (skill dyna-workflows)"}
	}
	if err != nil {
		return response, failure(err)
	}
	// Root is above every session, so this admits it too.
	if problem := s.mayManageWorkflow2(ctx, caller, roomID, run.Session); problem != nil {
		return response, problem
	}
	value, err := id("wi_", s.now())
	if err != nil {
		return response, failure(err)
	}
	added, problem := s.addWorkflow2Item(ctx, store.Workflow2NewItem{ID: contract.WorkflowItemID(value), Room: roomID, Name: req.Name, Key: req.Key, From: caller, Text: req.Text, Data: string(req.Data), At: s.now()})
	if problem != nil {
		return response, problem
	}
	return contract.Workflow2SendResponse{Item: added.Item}, nil
}

// addWorkflow2Item adds an item and tells whoever needs to know: pages, the run's box, and the reconciler, which wakes a stopped box.
func (s *Service) addWorkflow2Item(ctx context.Context, item store.Workflow2NewItem) (store.Workflow2Added, *contract.Error) {
	added, err := s.store.AddWorkflow2Item(ctx, item)
	if err != nil {
		return added, failure(err)
	}
	if added.Dropped > 0 {
		slog.Warn("workflow inbox full: dropped the oldest waiting items", "room", item.Room, "inbox", item.Name, "dropped", added.Dropped, "limit", store.Workflow2InboxLimit)
	}
	if stored, err := s.store.Workflow2Item(ctx, added.Item); err == nil {
		s.publishWorkflow2Item(item.Room, stored)
	}
	if added.Run != "" {
		run, err := s.store.Workflow2Run(ctx, added.Run)
		if err == nil {
			s.sendWorkflow2(run.Session, contract.Workflow2Items{Run: run.ID})
			s.publishWorkflow2(ctx, run.ID)
		}
		s.reconciler.Kick()
	}
	return added, nil
}

// workflow2Target resolves what a steer or stop names: a node key (or a unique prefix of one), a label, or a named agent's name.
// It returns the running nodes it names, or the named agent's name when that agent has no running node.
func (s *Service) workflow2Target(ctx context.Context, run store.Workflow2Run, ref string, agentsOnly bool) ([]contract.Workflow2Node, string, *contract.Error) {
	nodes, err := s.store.Workflow2Nodes(ctx, run.ID)
	if err != nil {
		return nil, "", failure(err)
	}
	var running, matches []contract.Workflow2Node
	var labels []string
	named := false
	for _, node := range nodes {
		active := node.State == contract.Workflow2NodeRunning || node.State == contract.Workflow2NodeQueued
		eligible := !agentsOnly || node.Kind == contract.Workflow2Agent
		// An exact address never falls through to another worker's label, name or key prefix.
		if node.Key == ref {
			if !active {
				return nil, "", invalid("that node has already ended")
			}
			if !eligible {
				return nil, "", invalid("only agent nodes can be steered")
			}
			return []contract.Workflow2Node{node}, "", nil
		}
		if !eligible {
			continue
		}
		named = named || ref != "" && node.Name == ref
		if !active {
			continue
		}
		running = append(running, node)
		labels = append(labels, harness.Mask(node.Label)+" ("+node.Key[:min(len(node.Key), 12)]+")")
		// A label may repeat, once per lane of a pipeline: it names every running node that has it.
		if ref != "" && (node.Label == ref || node.Name == ref || len(ref) >= 6 && strings.HasPrefix(node.Key, ref)) {
			matches = append(matches, node)
		}
	}
	switch {
	case ref == "" && len(running) == 0:
		return nil, "", invalid("nothing is running in that run")
	case ref == "":
		return running, "", nil
	case len(matches) > 0:
		return matches, "", nil
	case named:
		return nil, ref, nil
	case len(labels) == 0:
		return nil, "", invalid("nothing of that run is running, and no named agent of it is called " + ref)
	}
	return nil, "", invalid("node must name a running node by key, label or agent name; running: " + strings.Join(labels, ", "))
}

// Workflow2Steer sends text to a run's agents: one running node, every running agent, or a named agent with no node running, which
// reads it when its next turn starts (node_start returns it).
func (s *Service) Workflow2Steer(ctx context.Context, caller contract.Principal, req contract.Workflow2SteerRequest) (contract.Workflow2SteerResponse, *contract.Error) {
	var response contract.Workflow2SteerResponse
	run, problem := s.managedWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if strings.TrimSpace(req.Text) == "" {
		return response, invalid("text is required")
	}
	nodes, name, problem := s.workflow2Target(ctx, run, req.Node, true)
	if problem != nil {
		return response, problem
	}
	steer := contract.Workflow2Steer{Run: run.ID, Name: name, Text: req.Text}
	// Each node keeps what it was sent, so a box restart, which starts its agent again, can give it again.
	keep := func() *contract.Error {
		for _, node := range nodes {
			if err := s.store.KeepWorkflow2Steer(ctx, run.ID, node.Key, req.Text, s.now()); err != nil {
				return failure(err)
			}
		}
		return nil
	}
	if req.Node != "" && name == "" {
		// Several matches share a label: each gets it.
		for _, node := range nodes {
			steer.Node = node.Key
			if !s.sendWorkflow2(run.Session, steer) {
				return response, boxAway()
			}
		}
		return response, keep()
	}
	// A named agent with no node running keeps the steer in the engine until its next turn starts, so a box that stops meanwhile
	// loses nothing; holding one wakes no box.
	if name != "" {
		if err := s.store.HoldWorkflow2Steer(ctx, run.ID, name, req.Text, s.now()); err != nil {
			return response, failure(err)
		}
		return response, nil
	}
	if !s.sendWorkflow2(run.Session, steer) {
		return response, boxAway()
	}
	return response, keep()
}

func boxAway() *contract.Error {
	return &contract.Error{Code: contract.ErrUnavailable, Message: "the run's box is not connected; try again when it is"}
}

// Workflow2Stop stops a whole run, or one running node, whose call throws in the script.
func (s *Service) Workflow2Stop(ctx context.Context, caller contract.Principal, req contract.Workflow2StopRequest) (contract.Workflow2StopResponse, *contract.Error) {
	var response contract.Workflow2StopResponse
	run, problem := s.managedWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	by, err := s.principalName(ctx, caller)
	if err != nil {
		return response, failure(err)
	}
	if req.Node != "" {
		nodes, _, problem := s.workflow2Target(ctx, run, req.Node, false)
		if problem != nil {
			return response, problem
		}
		if len(nodes) == 0 {
			return response, invalid("named agent " + req.Node + " has no running node to stop")
		}
		for _, node := range nodes {
			if !s.sendWorkflow2(run.Session, contract.Workflow2Stop{Run: run.ID, Node: node.Key, By: by}) {
				return response, boxAway()
			}
		}
		return response, nil
	}
	s.sendWorkflow2(run.Session, contract.Workflow2Stop{Run: run.ID, By: by})
	reason := "stopped by " + by
	if _, err := s.endWorkflow2(ctx, run, 0, contract.Workflow2Stopped, "", reason); err != nil {
		return response, failure(err)
	}
	if caller.Kind != contract.PrincipalSession || caller.Session != run.Session {
		s.workflow2Input(ctx, run, contract.WorkflowVia{}, contract.PostRequest{Text: "Workflow " + run.Name + " " + reason + "."})
	}
	return response, nil
}

// principalName is how a stop names who stopped: a session's name, or the owner.
func (s *Service) principalName(ctx context.Context, caller contract.Principal) (string, error) {
	if caller.Kind != contract.PrincipalSession {
		return "the owner", nil
	}
	session, err := s.store.Session(ctx, caller.Session)
	return session.Name, err
}

// endWorkflow2 ends a live run and tells pages. It reports false when the run had already ended.
func (s *Service) endWorkflow2(ctx context.Context, run store.Workflow2Run, version int, state contract.Workflow2State, result, reason string) (bool, error) {
	at := s.now()
	ended, err := s.store.EndWorkflow2Run(ctx, run.ID, version, state, result, reason, at)
	if err != nil || !ended {
		return ended, err
	}
	s.reapWorkers()
	// The nodes the end stopped.
	nodes, err := s.store.Workflow2Nodes(ctx, run.ID)
	if err == nil {
		for _, node := range nodes {
			if node.State == contract.Workflow2NodeStopped && node.Ended.UnixMilli() == at.UnixMilli() {
				maskNode(&node)
				s.publishLive(run.Room, contract.Workflow2NodeChanged{Node: node})
			}
		}
	}
	s.publishWorkflow2(ctx, run.ID)
	return true, nil
}

// stopWorkflows2 ends the runs of closing sessions: the close plan lists them under Ended, and the box goes with the session.
func (s *Service) stopWorkflows2(ctx context.Context, sessions []contract.SessionID) error {
	ids, err := s.store.Workflow2RunsToClose(ctx, sessions)
	if err != nil {
		return err
	}
	for _, id := range ids {
		run, err := s.store.Workflow2Run(ctx, id)
		if err != nil {
			return err
		}
		if _, err := s.endWorkflow2(ctx, run, 0, contract.Workflow2Stopped, "", "its owner closed"); err != nil {
			return err
		}
	}
	return nil
}

// Workflow2List lists a room's runs, or one owner's.
func (s *Service) Workflow2List(ctx context.Context, caller contract.Principal, req contract.Workflow2ListRequest) (contract.Workflow2ListResponse, *contract.Error) {
	roomID, problem := s.workflowRoom(ctx, caller, req.Room)
	if problem != nil {
		return contract.Workflow2ListResponse{}, problem
	}
	runs, err := s.store.Workflow2List(ctx, roomID, req.Session)
	if err != nil {
		return contract.Workflow2ListResponse{}, failure(err)
	}
	if runs == nil {
		runs = []contract.Workflow2Run{}
	}
	for i := range runs {
		runs[i].Status = harness.Mask(runs[i].Status)
	}
	return contract.Workflow2ListResponse{Runs: runs}, nil
}

// Workflow2Status reads one run, its nodes without results, and its recent items.
func (s *Service) Workflow2Status(ctx context.Context, caller contract.Principal, req contract.Workflow2StatusRequest) (contract.Workflow2StatusResponse, *contract.Error) {
	var response contract.Workflow2StatusResponse
	run, problem := s.readWorkflow2(ctx, req.Run)
	if problem != nil {
		return response, problem
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return response, problem
	}
	if req.Items < 0 || req.Items > workflow2MaxItems {
		return response, invalid(fmt.Sprintf("items is 0 to %d", workflow2MaxItems))
	}
	summary, err := s.store.Workflow2Summary(ctx, run.ID)
	if err != nil {
		return response, failure(err)
	}
	summary.Status, summary.Result = harness.Mask(summary.Status), harness.Mask(summary.Result)
	nodes, err := s.store.Workflow2Nodes(ctx, run.ID)
	if err != nil {
		return response, failure(err)
	}
	for i := range nodes {
		maskNode(&nodes[i])
	}
	items, err := s.store.Workflow2Items(ctx, run, cmp.Or(req.Items, workflow2Items), req.Before)
	if err != nil {
		return response, failure(err)
	}
	for i := range items {
		maskItem(&items[i])
	}
	if nodes == nil {
		nodes = []contract.Workflow2Node{}
	}
	return contract.Workflow2StatusResponse{Run: summary, Nodes: nodes, Items: items}, nil
}

// Workflow2Node reads what a node row leaves out, for the drawer.
func (s *Service) Workflow2Node(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeRequest) (contract.Workflow2NodeResponse, *contract.Error) {
	run, problem := s.readWorkflow2(ctx, req.Run)
	if problem != nil {
		return contract.Workflow2NodeResponse{}, problem
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return contract.Workflow2NodeResponse{}, problem
	}
	out, err := s.store.Workflow2NodeOutput(ctx, run.ID, req.Key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return contract.Workflow2NodeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "no node of run " + string(run.ID) + " has a key starting " + req.Key}
	case errors.Is(err, store.ErrWorkflow2Ambiguous):
		return contract.Workflow2NodeResponse{}, invalid("several nodes' keys start with " + req.Key + "; give more of the key")
	case err != nil:
		return contract.Workflow2NodeResponse{}, failure(err)
	}
	out.Detail, out.Result, out.RawText = harness.Mask(out.Detail), harness.Mask(out.Result), harness.Mask(out.RawText)
	return out, nil
}

// callerWorkflow2 finds a run the calling box runs: its owner's.
func (s *Service) callerWorkflow2(ctx context.Context, caller contract.Principal, id contract.WorkflowRunID) (store.Workflow2Run, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return store.Workflow2Run{}, forbidden()
	}
	run, err := s.store.Workflow2Run(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && run.Session != caller.Session {
		return run, &contract.Error{Code: contract.ErrNotFound, Message: "no workflow run " + string(id) + " of this session"}
	}
	if err != nil {
		return run, failure(err)
	}
	return run, nil
}

// liveWorkflow2 is callerWorkflow2 for a call that only a live run makes.
func (s *Service) liveWorkflow2(ctx context.Context, caller contract.Principal, id contract.WorkflowRunID) (store.Workflow2Run, *contract.Error) {
	run, problem := s.callerWorkflow2(ctx, caller, id)
	if problem == nil && !run.State.Live() {
		problem = &contract.Error{Code: contract.ErrConflict, Message: "run " + string(run.ID) + " has ended (" + string(run.State) + ")"}
	}
	return run, problem
}

// Workflow2NodeStart looks a node up for the box: a done agent node's saved result, or "run it now", recording its start.
func (s *Service) Workflow2NodeStart(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, *contract.Error) {
	var response contract.Workflow2NodeStartResponse
	run, problem := s.liveWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if req.Kind != contract.Workflow2Agent && req.Kind != contract.Workflow2Exec {
		return response, invalid("kind is agent or exec")
	}
	if req.Key == "" || len(req.Key) > workflow2KeyBytes || len(req.Label) > workflow2KeyBytes || len(req.Phase) > workflow2KeyBytes || len(req.Lane) > workflow2KeyBytes || len(req.Name) > workflow2KeyBytes {
		return response, invalid("key is required, and key, label, phase, lane and name are at most 256 bytes")
	}
	if req.Kind == contract.Workflow2Agent {
		if !slices.Contains(run.Profiles, req.Profile) {
			return response, invalid("profile " + string(req.Profile) + " is not in the run's meta.profiles")
		}
	}
	if req.Kind == contract.Workflow2Agent && req.Grant != nil {
		grant := *req.Grant
		session, problem := s.callerSession(ctx, caller)
		if problem != nil {
			return response, problem
		}
		switch {
		case grant.Worktree:
			if len(req.Key) < 12 || strings.Trim(req.Key, "0123456789abcdef") != "" {
				return response, invalid("invalid worktree key")
			}
			grant.Cwd = filepath.Join("/box/work/.runs", string(run.ID), req.Key[:12])
		case !filepath.IsAbs(grant.Cwd):
			grant.Cwd = filepath.Join("/box/work", string(session.Repo), grant.Cwd)
		default:
			grant.Cwd = filepath.Clean(grant.Cwd)
		}
		if !strings.HasPrefix(grant.Cwd, "/box/") && !strings.HasPrefix(grant.Cwd, "/tmp/") && grant.Cwd != "/tmp" && grant.Cwd != "/box" {
			return response, invalid("agent cwd must be in /box or /tmp")
		}
		req.Grant = &grant
	}
	agent, err := id("agent_", s.now())
	if err != nil {
		return response, failure(err)
	}
	response, changed, err := s.store.StartWorkflow2Node(ctx, run, req, contract.AgentID(agent), s.now())
	if err != nil {
		return response, failure(err)
	}
	if changed {
		s.publishWorkflow2Node(ctx, run, req.Key)
		s.publishWorkflow2(ctx, run.ID)
	}
	return response, nil
}

// Workflow2NodeEnd records a node's outcome. A node the run's end already stopped keeps that end.
func (s *Service) Workflow2NodeEnd(ctx context.Context, caller contract.Principal, req contract.Workflow2NodeEndRequest) (contract.Workflow2NodeEndResponse, *contract.Error) {
	var response contract.Workflow2NodeEndResponse
	run, problem := s.callerWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	switch req.State {
	case contract.Workflow2NodeDone, contract.Workflow2NodeFailed, contract.Workflow2NodeStopped:
	default:
		return response, invalid("state is done, failed or stopped")
	}
	if req.Result != "" && !json.Valid([]byte(req.Result)) {
		return response, invalid("result is not JSON")
	}
	s.transcriptMu.Lock()
	err := s.store.EndWorkflow2Node(ctx, run.ID, req, s.now())
	s.transcriptMu.Unlock()
	if errors.Is(err, store.ErrWorkflow2Ended) {
		return response, nil
	}
	if err != nil {
		return response, failure(err)
	}
	s.publishWorkflow2Node(ctx, run, req.Key)
	s.publishWorkflow2(ctx, run.ID)
	if node, err := s.store.Workflow2Node(ctx, run.ID, req.Key); err == nil && node.Agent != "" {
		if node.State == req.State {
			s.relays.forget(node.Agent)
		}
		s.reapWorkers()
		if owner, err := s.store.Session(ctx, run.Session); err == nil {
			s.agentChanged(caller, owner, store.Agent{ID: node.Agent})
		}
	}
	return response, nil
}

// Workflow2Take hands the run's box items from its inbox.
func (s *Service) Workflow2Take(ctx context.Context, caller contract.Principal, req contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, *contract.Error) {
	var response contract.Workflow2TakeResponse
	run, problem := s.liveWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if !run.Inbox {
		return response, invalid("this run has no inbox: its script's meta has no inbox: true")
	}
	if !req.Retake && (req.Max < 1 || req.Max > 100) {
		return response, invalid("max is 1 to 100")
	}
	items, changed, err := s.store.TakeWorkflow2Items(ctx, run, req.Max, req.Retake, s.now())
	if err != nil {
		return response, failure(err)
	}
	if !req.Retake {
		for _, item := range items {
			s.publishWorkflow2Item(run.Room, item)
		}
	}
	if changed || len(items) > 0 {
		s.publishWorkflow2(ctx, run.ID)
	}
	if items == nil {
		items = []contract.Workflow2Item{}
	}
	return contract.Workflow2TakeResponse{Items: items}, nil
}

// Workflow2ItemEnd ends a taken item. A failed one tells the owner which stage failed and why; the run goes on.
func (s *Service) Workflow2ItemEnd(ctx context.Context, caller contract.Principal, req contract.Workflow2ItemEndRequest) (contract.Workflow2ItemEndResponse, *contract.Error) {
	var response contract.Workflow2ItemEndResponse
	run, problem := s.liveWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if req.State != contract.Workflow2ItemDone && req.State != contract.Workflow2ItemFailed {
		return response, invalid("state is done or failed")
	}
	item, stopped, err := s.store.EndWorkflow2Item(ctx, run.ID, req.Item, req.State, statusLine(req.Stage), req.Reason, s.now())
	if errors.Is(err, store.ErrWorkflow2Ended) {
		return response, &contract.Error{Code: contract.ErrConflict, Message: "item " + string(req.Item) + " is not taken by this run"}
	}
	if err != nil {
		return response, failure(err)
	}
	if len(stopped) > 0 {
		s.reapWorkers()
	}
	for _, key := range stopped {
		s.sendWorkflow2(run.Session, contract.Workflow2Stop{Run: run.ID, Node: key, By: "its item's end"})
		s.publishWorkflow2Node(ctx, run, key)
	}
	s.publishWorkflow2Item(run.Room, item)
	s.publishWorkflow2(ctx, run.ID)
	if req.State == contract.Workflow2ItemFailed {
		name := cmp.Or(item.Key, string(item.ID))
		text := fmt.Sprintf("Item %s failed", name)
		if item.Stage != "" {
			text += " at " + item.Stage
		}
		if req.Reason != "" {
			text += ": " + req.Reason
		}
		s.workflow2Input(ctx, run, contract.WorkflowVia{Label: item.Stage, Item: item.ID}, contract.PostRequest{Text: text + "."})
	}
	return response, nil
}

// Workflow2Post is a script's post(): an input to the owner.
func (s *Service) Workflow2Post(ctx context.Context, caller contract.Principal, req contract.Workflow2PostRequest) (contract.Workflow2PostResponse, *contract.Error) {
	var response contract.Workflow2PostResponse
	run, problem := s.liveWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if strings.TrimSpace(req.Text) == "" && req.Data == "" && len(req.Attachments) == 0 {
		return response, invalid("post text, data or a file is required")
	}
	if len(req.Attachments) > 16 {
		return response, invalid("a post can carry at most 16 attachments")
	}
	for _, file := range req.Attachments {
		if _, problem := s.postFile(ctx, caller, run.Room, file.SHA256, "attachment not found"); problem != nil {
			return response, problem
		}
	}
	owner, err := s.store.Session(ctx, run.Session)
	if err != nil {
		return response, failure(err)
	}
	post := contract.PostRequest{Text: req.Text, Data: req.Data, Attachments: req.Attachments}
	if req.Key != "" {
		// The owner's posts are deduplicated by client ID, so one per run and key reaches it.
		sum := sha256.Sum256([]byte(string(run.ID) + "\x00" + req.Key))
		post.ClientID = "wf2:" + hex.EncodeToString(sum[:30])
	}
	return response, s.ownerInput(ctx, owner, contract.WorkflowVia{Run: run.ID, Name: run.Name}, "", post)
}

// Workflow2StatusLine keeps a script's status() line.
func (s *Service) Workflow2StatusLine(ctx context.Context, caller contract.Principal, req contract.Workflow2StatusLineRequest) (contract.Workflow2StatusLineResponse, *contract.Error) {
	var response contract.Workflow2StatusLineResponse
	run, problem := s.liveWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if err := s.store.SetWorkflow2Status(ctx, run.ID, statusLine(req.Text), s.now()); errors.Is(err, store.ErrWorkflow2Ended) {
		return response, nil
	} else if err != nil {
		return response, failure(err)
	}
	s.publishWorkflow2(ctx, run.ID)
	return response, nil
}

// Workflow2Ended ends a run whose script returned or threw, and gives the owner its result: a string is the
// reply, another value is data (attached as data.json when large), and what failed is named.
func (s *Service) Workflow2Ended(ctx context.Context, caller contract.Principal, req contract.Workflow2EndedRequest) (contract.Workflow2EndedResponse, *contract.Error) {
	var response contract.Workflow2EndedResponse
	run, problem := s.callerWorkflow2(ctx, caller, req.Run)
	if problem != nil {
		return response, problem
	}
	if req.State != contract.Workflow2Done && req.State != contract.Workflow2Failed {
		return response, invalid("state is done or failed")
	}
	if req.Version < 1 {
		return response, invalid("version is the script version that ended")
	}
	if req.Result != "" && !json.Valid([]byte(req.Result)) {
		return response, invalid("result is not JSON")
	}
	result := req.Result
	if req.State == contract.Workflow2Failed {
		result = req.Reason
	}
	// An older version's end, raced by a continue, is ignored: the new version runs on.
	ended, err := s.endWorkflow2(ctx, run, req.Version, req.State, result, req.Reason)
	if err != nil {
		return response, failure(err)
	}
	if !ended {
		return response, nil
	}
	nodes, err := s.store.Workflow2Nodes(ctx, run.ID)
	if err != nil {
		return response, failure(err)
	}
	input := workflow2Output(run.Name, req, nodes)
	s.workflow2Input(ctx, run, contract.WorkflowVia{}, input)
	return response, nil
}

// workflow2Output is the post the owner reads when a run ends.
func workflow2Output(name string, req contract.Workflow2EndedRequest, nodes []contract.Workflow2Node) contract.PostRequest {
	var failed []string
	count := 0
	for _, node := range nodes {
		if node.State == contract.Workflow2NodeFailed {
			count++
			if len(failed) < workflow2FailedNames {
				failed = append(failed, node.Label)
			}
		}
	}
	note := ""
	if count > 0 {
		note = fmt.Sprintf("\n\nFailed nodes (%d): %s", count, strings.Join(failed, ", "))
	}
	if req.State == contract.Workflow2Failed {
		return contract.PostRequest{Text: "Workflow " + name + " failed: " + req.Reason + note}
	}
	var text string
	if req.Result != "" && json.Unmarshal([]byte(req.Result), &text) == nil && strings.TrimSpace(text) != "" {
		return contract.PostRequest{Text: text + note}
	}
	post := contract.PostRequest{Text: "Workflow " + name + " finished." + note}
	if req.Result != "" && req.Result != "null" && req.Result != `""` {
		post.Data = contract.JSONData(req.Result)
	}
	return post
}

// workflow2Input gives the owner an input from the run. A closing owner hears nothing, which is logged.
func (s *Service) workflow2Input(ctx context.Context, run store.Workflow2Run, via contract.WorkflowVia, req contract.PostRequest) {
	via.Run, via.Name = run.ID, run.Name
	owner, err := s.store.Session(ctx, run.Session)
	if err == nil {
		if problem := s.ownerInput(ctx, owner, via, "", req); problem != nil {
			err = errors.New(problem.Message)
		}
	}
	if err != nil {
		slog.Warn("workflow owner input", "run", run.ID, "err", err)
	}
}

// syncWorkflow2Progress advances the running agent nodes whose agents write to path: their tool calls and last activity, from
// complete records past where each stands. Callers hold transcriptMu.
func (s *Service) syncWorkflow2Progress(ctx context.Context, caller contract.Principal, path string, file *os.File, end int64) error {
	nodes, err := s.store.RunningWorkflow2Agents(ctx, caller.Session, path)
	if err != nil || len(nodes) == 0 {
		return err
	}
	for _, node := range nodes {
		from := max(node.Start, node.Progress)
		if end <= from {
			continue
		}
		delta, consumed, err := pig.ReadProgress(io.NewSectionReader(file, from, end-from))
		if err != nil {
			return err
		}
		if consumed == 0 {
			continue
		}
		if err := s.store.Workflow2Progress(ctx, node.Run, node.Key, from+consumed, delta.ToolCalls, delta.LastActivity); err != nil {
			return err
		}
		run := store.Workflow2Run{ID: node.Run, Room: node.Room}
		s.publishWorkflow2Node(ctx, run, node.Key)
		if event, err := s.event(node.Room, caller, contract.TranscriptChanged{Session: caller.Session, Turn: contract.TurnID(node.Agent)}); err == nil {
			s.live.Publish(node.Room, event, true)
		}
	}
	return nil
}

// announceWorkflow2Fed tells pages of the items subscriptions fed inboxes, and each live run that holds such an inbox that items
// wait; the reconciler wakes a stopped box.
func (s *Service) announceWorkflow2Fed(ctx context.Context) {
	fed := s.store.TakeWorkflow2Fed()
	nudged := map[contract.WorkflowRunID]bool{}
	for _, item := range fed {
		if stored, err := s.store.Workflow2Item(ctx, item.Item); err == nil {
			s.publishWorkflow2Item(item.Room, stored)
		}
		if item.Run == "" || nudged[item.Run] {
			continue
		}
		nudged[item.Run] = true
		if run, err := s.store.Workflow2Run(ctx, item.Run); err == nil && run.State.Live() {
			s.sendWorkflow2(run.Session, contract.Workflow2Items{Run: run.ID})
			s.publishWorkflow2(ctx, run.ID)
		}
	}
	if len(nudged) > 0 {
		s.reconciler.Kick()
	}
}
