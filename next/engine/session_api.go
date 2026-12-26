package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/compose"
	enginegit "github.com/resident-labs/dyna/engine/git"
	"github.com/resident-labs/dyna/engine/lifecycle"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/room"
)

func (s *Service) SessionStart(ctx context.Context, caller contract.Principal, req contract.SessionStartRequest) (contract.SessionStartResponse, *contract.Error) {
	return s.startChild(ctx, caller, req, 0, 0)
}

func (s *Service) startChild(ctx context.Context, caller contract.Principal, req contract.SessionStartRequest, taskDuration, taskEvery time.Duration) (contract.SessionStartResponse, *contract.Error) {
	if len(req.ClientID) > 64 {
		return contract.SessionStartResponse{}, invalid("clientId is longer than 64 characters")
	}
	if e := checkLength("goal", req.Goal, contract.GoalTextLimit, "brief or a file"); e != nil {
		return contract.SessionStartResponse{}, e
	}
	if e := checkLength("doneWhen", req.DoneWhen, contract.GoalTextLimit, "brief or a file"); e != nil {
		return contract.SessionStartResponse{}, e
	}
	if req.Name != "" {
		if e := checkSessionName(req.Name); e != nil {
			return contract.SessionStartResponse{}, e
		}
	}
	// Only a task has a goal of its own. One from an older CLI is part of the brief.
	if taskDuration == 0 {
		brief := contract.SessionStarted{Goal: req.Goal, DoneWhen: req.DoneWhen, Brief: req.Brief}
		req.Brief, req.Goal, req.DoneWhen = brief.Text(), "", ""
	}
	return s.startSession(ctx, caller, req, "", taskDuration, taskEvery)
}

// purpose is what an agent was started for, in one line: its task's goal, else the first line of its brief.
func purpose(req contract.SessionStartRequest) string {
	if req.Goal != "" {
		return req.Goal
	}
	line, _, _ := strings.Cut(strings.TrimLeft(req.Brief, "# \t\r\n"), "\n")
	line, _ = clipRunes(strings.TrimSpace(line), contract.SearchGoalChars)
	return line
}

func checkSessionName(name string) *contract.Error {
	// The rule for a room, and single spaces between words.
	if !mentionName.MatchString(contract.MentionName(name)) || strings.Contains(name, "  ") || strings.HasSuffix(name, " ") {
		return invalid("session name must be 1–64 letters, digits, dots, underscores, hyphens or single spaces and start with a letter or digit")
	}
	if sessionID.MatchString(name) {
		return invalid("session name cannot be a session ID")
	}
	switch contract.MentionName(name) {
	case "root", "council", "council-all", "parent", "children", "siblings", "everyone":
		// room.ParseAddress reads these names as roles, so no one could mention the session by its name.
		return invalid("session name " + name + " is reserved for a mention role")
	}
	return nil
}

// SessionRename gives a session another name. Its box, branch and conversation stay.
func (s *Service) SessionRename(ctx context.Context, caller contract.Principal, req contract.SessionRenameRequest) (contract.SessionRenameResponse, *contract.Error) {
	var response contract.SessionRenameResponse
	target, problem := s.managedSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	if req.Name != "" {
		if e := checkSessionName(req.Name); e != nil {
			return response, e
		}
	}
	event, err := s.event(target.Room, caller, contract.SessionRenamed{Session: target.ID, Name: req.Name})
	if err != nil {
		return response, failure(err)
	}
	response.Name, err = s.store.RenameSession(ctx, event)
	if errors.Is(err, store.ErrTreeForbidden) {
		return response, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("session %s is not under you; you manage only sessions below you, so ask your parent", target.Name)}
	}
	var tree *store.TreeError
	if errors.As(err, &tree) {
		return response, invalid(tree.Error())
	}
	if err != nil {
		return response, failure(err)
	}
	return response, nil
}

func (s *Service) startSession(ctx context.Context, caller contract.Principal, req contract.SessionStartRequest, roomName string, taskDuration, taskEvery time.Duration) (contract.SessionStartResponse, *contract.Error) {
	if roomName == "" {
		if e := s.roomAccess(ctx, caller, req.Room); e != nil {
			return contract.SessionStartResponse{}, e
		}
	}
	req.Soul = strings.TrimSpace(req.Soul)
	if problem := contract.CheckSoul(req.Soul); problem != "" {
		return contract.SessionStartResponse{}, invalid(problem)
	}
	if req.ClientID != "" && taskDuration == 0 {
		response, err := s.store.SessionReplay(ctx, caller, req.ClientID)
		if err == nil {
			return response, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return contract.SessionStartResponse{}, failure(err)
		}
	}

	if req.Host != "" {
		if req.SameHost {
			return contract.SessionStartResponse{}, invalid("host and sameHost cannot be used together")
		}
		if problem := s.validateSessionHost(ctx, req.Room, req.Host); problem != nil {
			return contract.SessionStartResponse{}, problem
		}
	}
	if req.Profile == "" {
		return contract.SessionStartResponse{}, invalid("profile is required")
	}
	if _, ok := box.Size(req.Size); req.Size != "" && !ok {
		return contract.SessionStartResponse{}, invalid("unknown size")
	}
	if req.GPU > 0 {
		hosts, err := s.store.Hosts(ctx)
		if err != nil {
			return contract.SessionStartResponse{}, failure(err)
		}
		var largest int64
		cards := 0
		for _, h := range hosts {
			for _, g := range h.GPUs {
				cards++
				largest = max(largest, box.GPUUsable(g))
			}
		}
		if cards == 0 {
			return contract.SessionStartResponse{}, &contract.Error{Code: contract.ErrNoGPU, Message: "no host reports a GPU"}
		}
		if int64(req.GPU)*box.GiB > largest {
			return contract.SessionStartResponse{}, &contract.Error{Code: contract.ErrGPUTooLarge, Message: fmt.Sprintf("the largest card has %d GiB for boxes after its reserve, and the request is %d GiB", largest/box.GiB, req.GPU)}
		}
	}
	if _, _, err := s.profiles.Model(req.Profile); err != nil {
		if roomName != "" {
			return contract.SessionStartResponse{}, invalid("unknown profile")
		}
		return contract.SessionStartResponse{}, failure(err)
	}
	tree, err := s.store.RoomTree(ctx, req.Room)
	if err != nil {
		return contract.SessionStartResponse{}, failure(err)
	}
	parent := contract.SessionID("")
	if roomName == "" && !req.Member {
		if req.Parent != "" {
			named, problem := s.resolveSession(ctx, caller, req.Parent)
			if problem != nil {
				return contract.SessionStartResponse{}, problem
			}
			req.Parent = named.ID
		}
		parent, err = tree.ParentFor(caller, req.Parent)
		if err != nil {
			return contract.SessionStartResponse{}, invalid(err.Error())
		}
	}
	var repo contract.RepoName
	if roomName == "" {
		repos, err := s.store.RoomRepos(ctx, req.Room)
		if err != nil {
			return contract.SessionStartResponse{}, failure(err)
		}
		var p store.Session
		if parent != "" {
			if p, err = s.store.Session(ctx, parent); err != nil {
				return contract.SessionStartResponse{}, failure(err)
			}
		}
		repo, err = room.RepoForSession(repos, req.Repo, p.Repo)
		if err != nil {
			return contract.SessionStartResponse{}, invalid(err.Error())
		}
	}
	now := s.now()
	sid, err := id("ses_", now)
	if err != nil {
		return contract.SessionStartResponse{}, failure(err)
	}
	bid, err := id("box_", now)
	if err != nil {
		return contract.SessionStartResponse{}, failure(err)
	}
	var composeName string
	var composeFile *compose.File
	if roomName == "" && !req.Member && taskEvery == 0 {
		var problem *contract.Error
		if composeName, composeFile, problem = s.startCompose(ctx, req, repo); problem != nil {
			return contract.SessionStartResponse{}, problem
		}
	}
	session := store.Session{ID: contract.SessionID(sid), Room: req.Room, Name: req.Name, Repo: repo, Profile: req.Profile, Box: contract.BoxID(bid), NewRoomName: roomName, TaskDuration: taskDuration, TaskEvery: taskEvery, Compose: composeName, GPU: req.GPU, Member: req.Member, Soul: req.Soul}
	event, err := s.event(req.Room, caller, contract.SessionStarted{Session: session.ID, Name: req.Name, Parent: parent, Profile: req.Profile, Goal: req.Goal, DoneWhen: req.DoneWhen, Brief: req.Brief, Soul: req.Soul})
	if err != nil {
		return contract.SessionStartResponse{}, failure(err)
	}
	// Root's children are mostly leads, which coordinate and sometimes run a test suite.
	sizeName := contract.BoxSizeAgent
	if tree.IsMember(parent) {
		sizeName = contract.BoxSizeSmall
	}
	if req.Size != "" {
		sizeName = req.Size
	} else if s.images != nil { // set with the layout
		if s.migrator != nil {
			s.migrator.Room(ctx, req.Room, true)
		}
		wanted := ""
		if composeFile != nil {
			wanted = composeFile.Agent.Build
		}
		sizeText, err := s.images.Size(req.Room, wanted)
		if err != nil {
			return contract.SessionStartResponse{}, failure(err)
		}
		size := contract.BoxSizeName(sizeText)
		if _, ok := box.Size(size); size != "" && !ok {
			return contract.SessionStartResponse{}, invalid("the image's size file is not a size")
		}
		if size != "" {
			sizeName = size
		}
	}
	if composeFile != nil {
		size, _ := box.Size(sizeName)
		if err := composeFile.CheckLimits(size); err != nil {
			return contract.SessionStartResponse{}, composeProblem(err)
		}
	}
	initial, err := s.engineEvent(req.Room, contract.BoxChanged{Box: session.Box, Session: session.ID, To: contract.BoxPending})
	if err != nil {
		return contract.SessionStartResponse{}, failure(err)
	}
	var response contract.SessionStartResponse
	problem := s.withProfile(req.Profile, func(_ profileView, p conversationProfile) *contract.Error {
		if problem := s.harnessPlacement(ctx, p.Harness); problem != nil {
			return problem
		}
		var err error
		response, err = s.store.StartSession(ctx, session, parent, sizeName, purpose(req), event, initial, "", req.SameHost, req.Host, req.ClientID, s.maxDepth)
		if err != nil {
			var treeErr *store.TreeError
			if errors.As(err, &treeErr) {
				return invalid(treeErr.Error())
			}
			if errors.Is(err, store.ErrParentHostAbsent) || errors.Is(err, store.ErrRepoNotFound) {
				return invalid(err.Error())
			}
			return failure(err)
		}
		return nil
	})
	if problem != nil {
		return contract.SessionStartResponse{}, problem
	}
	return response, nil
}

// startCompose chooses a new session's compose file. Only a child takes one: a room's root starts plain.
func (s *Service) startCompose(ctx context.Context, req contract.SessionStartRequest, repo contract.RepoName) (string, *compose.File, *contract.Error) {
	if s.compose == nil {
		if req.Compose != "" {
			return "", nil, invalid("compose files are not available here")
		}
		return "", nil, nil
	}
	name, file, err := s.compose.Start(ctx, req.Room, repo, req.Compose)
	if err != nil {
		return "", nil, composeProblem(err)
	}
	return name, file, nil
}

// composeProblem makes a refused file the caller's to fix, and anything else the engine's.
func composeProblem(err error) *contract.Error {
	var refused box.StackError
	if errors.As(err, &refused) {
		return invalid(refused.Error())
	}
	return failure(err)
}

// ComposeList lists the compose files a child session could start with.
func (s *Service) ComposeList(ctx context.Context, caller contract.Principal, req contract.ComposeListRequest) (contract.ComposeListResponse, *contract.Error) {
	if e := s.roomAccess(ctx, caller, req.Room); e != nil {
		return contract.ComposeListResponse{}, e
	}
	repos, err := s.store.RoomRepos(ctx, req.Room)
	if err != nil {
		return contract.ComposeListResponse{}, failure(err)
	}
	var own contract.RepoName
	if caller.Kind == contract.PrincipalSession {
		session, err := s.store.Session(ctx, caller.Session)
		if err != nil {
			return contract.ComposeListResponse{}, failure(err)
		}
		own = session.Repo
	}
	repo, err := room.RepoForSession(repos, req.Repo, own)
	if err != nil {
		return contract.ComposeListResponse{}, invalid(err.Error())
	}
	response := contract.ComposeListResponse{Files: []contract.ComposeFile{}}
	if s.compose == nil {
		return response, nil
	}
	if response.Files, err = s.compose.List(ctx, req.Room, repo); err != nil {
		return contract.ComposeListResponse{}, failure(err)
	}
	return response, nil
}

func (s *Service) Connected(id contract.SessionID) bool {
	handle, ok := s.live.LookupSession(id)
	if !ok {
		return false
	}
	connected, _ := handle.Connected()
	return connected
}

// Stale reports whether a session's box runs an older box agent than the engine or was marked to restart, or started before its session changed harness. Boxes report on every connection, so the first is rebuilt as
// they reconnect after an engine restart. A mark is only in memory and is forgotten; the handoff fence is stored.
func (s *Service) Stale(id contract.SessionID) bool {
	handle, ok := s.live.LookupSession(id)
	if !ok {
		return false
	}
	fence, err := s.store.HandoffFence(context.Background(), id)
	return handle.Stale() || err == nil && fence > 0
}

// resolveSession resolves a session ID or a name in the caller's room.
func (s *Service) resolveSession(ctx context.Context, caller contract.Principal, id contract.SessionID) (store.Session, *contract.Error) {
	if !sessionID.MatchString(string(id)) && caller.Kind == contract.PrincipalSession {
		self, problem := s.callerSession(ctx, caller)
		if problem != nil {
			return store.Session{}, problem
		}
		session, err := s.store.SessionByName(ctx, self.Room, string(id))
		if errors.Is(err, store.ErrNotFound) {
			return store.Session{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("no open session named %q in this room", id)}
		}
		if err != nil {
			return store.Session{}, failure(err)
		}
		return session, nil
	}
	session, err := s.store.Session(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Session{}, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("session %s is closed or does not exist", id)}
	}
	if err != nil {
		return store.Session{}, failure(err)
	}
	return session, nil
}

// managedSession loads a target and checks the caller's authority over it.
func (s *Service) managedSession(ctx context.Context, caller contract.Principal, id contract.SessionID) (store.Session, *contract.Error) {
	session, problem := s.resolveSession(ctx, caller, id)
	if problem != nil {
		return store.Session{}, problem
	}
	if problem := s.roomAccess(ctx, caller, session.Room); problem != nil {
		return store.Session{}, problem
	}
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return store.Session{}, failure(err)
	}
	if !tree.CanManage(caller, session.ID) {
		return store.Session{}, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("session %s is not under you; you manage only sessions below you, so ask your parent", session.Name)}
	}
	return session, nil
}

func (s *Service) SessionClose(ctx context.Context, caller contract.Principal, req contract.SessionCloseRequest) (contract.SessionCloseResponse, *contract.Error) {
	session, problem := s.managedSession(ctx, caller, req.Session)
	if problem != nil {
		return contract.SessionCloseResponse{}, problem
	}
	if !req.WithHelpers {
		tree, err := s.store.RoomTree(ctx, session.Room)
		if err != nil {
			return contract.SessionCloseResponse{}, failure(err)
		}
		if order, err := tree.CloseOrder(session.ID); err == nil {
			if err := s.store.RefuseWorkingHelpers(ctx, session.ID, order); err != nil {
				return contract.SessionCloseResponse{}, councilProblem(err)
			}
		}
	}
	return s.closeSession(ctx, session, false, false)
}

// SessionResponsibilities reads a session's list and what a close would do with it now.
func (s *Service) SessionResponsibilities(ctx context.Context, caller contract.Principal, req contract.SessionResponsibilitiesRequest) (contract.SessionResponsibilitiesResponse, *contract.Error) {
	var response contract.SessionResponsibilitiesResponse
	session, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	if problem := s.roomAccess(ctx, caller, session.Room); problem != nil {
		return response, problem
	}
	held, err := s.store.Responsibilities(ctx, session.ID)
	if err != nil {
		return response, failure(err)
	}
	response.Items = append([]contract.Responsibility{}, held...)
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return response, failure(err)
	}
	if order, err := tree.CloseOrder(session.ID); err == nil {
		if response.Close, err = s.store.ClosePlan(ctx, order, tree.Parent(session.ID)); err != nil {
			return response, failure(err)
		}
	}
	return response, nil
}

// closeSession never refuses over what a session holds: the list says what the close does with it, and the response says the same.
func (s *Service) closeSession(ctx context.Context, session store.Session, discard, dormant bool) (contract.SessionCloseResponse, *contract.Error) {
	var plan contract.SessionCloseResponse
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return plan, failure(err)
	}
	order, err := tree.CloseOrder(session.ID)
	if err != nil {
		return plan, forbidden()
	}
	if plan, err = s.store.ClosePlan(ctx, order, tree.Parent(session.ID)); err != nil {
		return plan, failure(err)
	}
	if dormant {
		changed, err := s.store.MarkDormantClosing(ctx, session.ID, s.now().Add(-7*24*time.Hour), s.now().Add(-diskLowWait))
		if err != nil {
			return plan, failure(err)
		}
		if !changed {
			return plan, nil
		}
	} else if err := s.store.MarkClosing(ctx, session.ID, discard, s.now()); err != nil {
		return plan, failure(err)
	}
	if err := s.stopWorkflows2(ctx, order); err != nil {
		return plan, failure(err)
	}
	if err := s.StopHostexecs(ctx); err != nil {
		return plan, failure(err)
	}
	s.reconciler.Kick()
	return plan, nil
}

// validateSessionHost applies the same placement boundary to start and restart.
func (s *Service) validateSessionHost(ctx context.Context, room contract.RoomID, name contract.HostName) *contract.Error {
	hosts, err := s.store.Hosts(ctx)
	if err != nil {
		return failure(err)
	}
	index := slices.IndexFunc(hosts, func(h box.Host) bool { return h.Name == name })
	if index < 0 || hosts[index].State == box.HostRemoved {
		return invalid("unknown host: " + string(name))
	}
	host := hosts[index]
	if host.ExecOnly {
		return invalid("host is exec-only: " + string(name))
	}
	if host.NoAgents {
		return invalid("host has agents disabled: " + string(name))
	}
	only, err := s.store.RoomOnly(ctx, room)
	if err != nil {
		return failure(err)
	}
	target := string(host.Name)
	if host.Pool != "" {
		target = host.Pool
	}
	if !host.Serves(room) || host.Box != "" || len(only) > 0 && !slices.Contains(only, target) {
		return invalid("host is outside the room host rule: " + string(name))
	}
	return nil
}

// Serialize across box IDs: a delayed destructive restart must not take the
// fresh box installed while the caller was resolving a session name.
func (s *Service) claimRestart(session contract.SessionID, entered time.Time) (*restartClaim, *contract.Error) {
	value, _ := s.restarts.LoadOrStore(session, new(restartClaim))
	claim := value.(*restartClaim)
	if !claim.TryLock() {
		return nil, &contract.Error{Code: contract.ErrConflict, Message: "box restart is already in progress"}
	}
	if claim.completed.After(entered) {
		claim.Unlock()
		return nil, &contract.Error{Code: contract.ErrConflict, Message: "session is closing or its box changed"}
	}
	return claim, nil
}

func (s *Service) SessionReplaceBox(ctx context.Context, caller contract.Principal, req contract.SessionReplaceBoxRequest) (contract.SessionReplaceBoxResponse, *contract.Error) {
	entered := time.Now()
	var result contract.SessionReplaceBoxResponse
	if req.Session == "" || req.Box == "" || req.Host == "" {
		return result, invalid("give session, current box ID from session list and a different host from host list")
	}
	session, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return result, problem
	}
	if problem := s.roomAdmin(ctx, caller, session.Room); problem != nil {
		return result, problem
	}
	if caller.Kind == contract.PrincipalSession && caller.Session == session.ID {
		return result, forbidden()
	}
	conflict := &contract.Error{Code: contract.ErrConflict, Message: "session is closing or its box changed; check session list"}
	if session.Closing || session.Box != req.Box {
		return result, conflict
	}
	claim, problem := s.claimRestart(session.ID, entered)
	if problem != nil {
		return result, problem
	}
	defer claim.Unlock()
	old, err := s.store.Box(ctx, req.Box)
	if errors.Is(err, store.ErrNotFound) {
		return result, conflict
	}
	if err != nil {
		return result, failure(err)
	}
	if old.State != contract.BoxFailed && old.State != contract.BoxStopped && old.State != contract.BoxLost {
		return result, &contract.Error{Code: contract.ErrConflict, Message: "only a stopped, failed or lost box can be replaced"}
	}
	if old.Host == "" || old.Host == req.Host {
		return result, invalid("choose a different host for a box with a known location")
	}
	if problem := s.validateSessionHost(ctx, session.Room, req.Host); problem != nil {
		return result, problem
	}
	if problem := s.harnessPlacement(ctx, s.profiles.Harness(session.Profile)); problem != nil {
		return result, problem
	}
	bid, err := id("box_", s.now())
	if err != nil {
		return result, failure(err)
	}
	fresh := contract.BoxID(bid)
	event, err := s.event(session.Room, caller, contract.BoxChanged{Box: fresh, Session: old.Session, Host: req.Host, To: contract.BoxPending})
	if err != nil {
		return result, failure(err)
	}
	notice, err := s.engineEvent(session.Room, contract.SessionRestarted{Session: old.Session, PreviousBox: old.ID, PreviousHost: old.Host})
	if err != nil {
		return result, failure(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ok, problem := s.replaceBox(ctx, old, fresh, req.Host, event, notice)
	if problem != nil {
		return result, problem
	}
	if !ok {
		return result, conflict
	}
	claim.completed = time.Now()
	return contract.SessionReplaceBoxResponse{Box: fresh}, nil
}

// SessionRestart discards a failed box's old resources, or re-places a pending box
// with positive never-created proof. Both paths fence lifecycle work before reset.
func (s *Service) SessionRestart(ctx context.Context, caller contract.Principal, req contract.SessionRestartRequest) (contract.SessionRestartResponse, *contract.Error) {
	entered := time.Now() // monotonic process-local API ordering, not the stored event clock
	session, problem := s.managedSession(ctx, caller, req.Session)
	if problem != nil {
		return contract.SessionRestartResponse{}, problem
	}
	claim, problem := s.claimRestart(session.ID, entered)
	if problem != nil {
		return contract.SessionRestartResponse{}, problem
	}
	defer claim.Unlock()
	conflict := &contract.Error{Code: contract.ErrConflict, Message: "session is closing or its box changed"}
	old, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	if old.State != contract.BoxFailed && old.State != contract.BoxPending {
		return contract.SessionRestartResponse{}, conflict
	}
	if problem := s.harnessPlacement(ctx, s.profiles.Harness(session.Profile)); problem != nil {
		return contract.SessionRestartResponse{}, problem
	}
	if req.Host != "" {
		if problem := s.validateSessionHost(ctx, session.Room, req.Host); problem != nil {
			return contract.SessionRestartResponse{}, problem
		}
	}
	current, err := s.store.CanRestartSession(ctx, old)
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	if !current {
		if old.State == contract.BoxPending {
			host := "a host"
			if old.Host != "" {
				host = "host " + string(old.Host)
			}
			return contract.SessionRestartResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "pending box cannot be relocated: its files may already be on " + host + "; files must stay on their host. Only a box never created on any host can restart while pending"}
		}
		return contract.SessionRestartResponse{}, conflict
	}
	// The claim is process-local, not a stored lifecycle/deletion permission.
	// Bound both joins and I/O; an uncertain result never resets the row.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	release, claimed, err := s.reconciler.QuiesceRestart(ctx, old)
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	if !claimed {
		return contract.SessionRestartResponse{}, conflict
	}
	defer release()
	current, err = s.store.CanRestartSession(ctx, old)
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	if !current {
		return contract.SessionRestartResponse{}, conflict
	}
	if old.State == contract.BoxFailed {
		remover, ok := s.boxes.(lifecycle.FailedBoxRemover)
		if !ok {
			return contract.SessionRestartResponse{}, &contract.Error{Code: contract.ErrUnavailable, Message: "runtime cannot remove failed box resources"}
		}
		debts, err := s.store.BoxLeftovers(ctx, old.ID)
		if err != nil {
			return contract.SessionRestartResponse{}, failure(err)
		}
		targets := []box.Box{old}
		known := map[contract.HostName]bool{old.Host: true}
		for _, debt := range debts {
			if !known[debt.Host] {
				targets = append(targets, box.Box{ID: old.ID, Session: old.Session, Host: debt.Host, Slice: debt.Slice, State: contract.BoxFailed})
				known[debt.Host] = true
			}
		}
		for _, target := range targets {
			if err := remover.RemoveFailedBox(ctx, target); err != nil {
				return contract.SessionRestartResponse{}, failure(fmt.Errorf("restart cleanup on host %s: %w; the session stays failed, so call restart again once that host answers", target.Host, err))
			}
			if err := ctx.Err(); err != nil {
				return contract.SessionRestartResponse{}, failure(fmt.Errorf("restart cleanup on host %s: %w; the session stays failed, so call restart again once that host answers", target.Host, err))
			}
			// Confirmed physical deletion and debt retirement are not rolled back if
			// a later host fails. Every unconfirmed host remains known for retry.
			for _, debt := range debts {
				if debt.Host == target.Host {
					if err := s.store.ForgetLeftover(ctx, debt); err != nil {
						return contract.SessionRestartResponse{}, failure(fmt.Errorf("retire restart cleanup on host %s: %w", target.Host, err))
					}
				}
			}
		}
	}
	event, err := s.event(session.Room, caller, contract.BoxChanged{})
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	notice, err := s.engineEvent(session.Room, contract.SessionRestarted{Session: session.ID})
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	restarted, err := s.store.RestartSession(ctx, old, event, notice, req.Host)
	if err != nil {
		return contract.SessionRestartResponse{}, failure(err)
	}
	if !restarted {
		return contract.SessionRestartResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "session is closing or its box changed"}
	}
	claim.completed = time.Now()
	s.reconciler.Kick()
	return contract.SessionRestartResponse{}, nil
}

// SessionRefresh marks running and stopped boxes stale, so the rule for an old binary applies to them whatever they run. A
// stopped box stays asleep, and its next start, by an input, is the first on the new version; the mark lasts until a new box agent
// says hello. A running box comes back on its own once its turn ends (BoxStopped), whoever asked, since its session might
// otherwise wait for a message that never comes.
func (s *Service) SessionRefresh(ctx context.Context, caller contract.Principal, req contract.SessionRefreshRequest) (contract.SessionRefreshResponse, *contract.Error) {
	response := contract.SessionRefreshResponse{Marked: []contract.SessionID{}}
	if (req.Session == "") == (req.Room == "") {
		return response, invalid("give a session or a room")
	}
	if req.Session != "" {
		session, problem := s.resolveSession(ctx, caller, req.Session)
		if problem != nil {
			return response, problem
		}
		req.Session = session.ID
	}
	self := caller.Kind == contract.PrincipalSession && req.Session == caller.Session
	roomID := req.Room
	switch {
	case self:
		session, err := s.store.Session(ctx, req.Session)
		if err != nil {
			return response, failure(err)
		}
		roomID = session.Room
	case req.Session != "":
		session, problem := s.managedSession(ctx, caller, req.Session)
		if problem != nil {
			return response, problem
		}
		roomID = session.Room
	default:
		if problem := s.roomAccess(ctx, caller, roomID); problem != nil {
			return response, problem
		}
	}
	tree, err := s.store.RoomTree(ctx, roomID)
	if err != nil {
		return response, failure(err)
	}
	if tree.Root() == "" {
		return response, &contract.Error{Code: contract.ErrNotFound, Message: "room not found"}
	}
	running, err := s.store.RunningSessions(ctx, roomID)
	if err != nil {
		return response, failure(err)
	}
	asleep, err := s.store.StoppedSessions(ctx, roomID)
	if err != nil {
		return response, failure(err)
	}
	for i, target := range append(running, asleep...) {
		wake := i < len(running)
		if req.Session != "" && target != req.Session || !self && !tree.CanManage(caller, target) {
			continue
		}
		if problem := s.markRefresh(ctx, target, wake); problem != nil {
			if problem.Code == contract.ErrNotFound {
				continue // It closed just now, so it needs nothing.
			}
			return response, problem
		}
		response.Marked = append(response.Marked, target)
	}
	s.reconciler.Kick()
	return response, nil
}

// markRefresh asks a session's box to restart once nothing runs in it, and with wake to come straight back.
func (s *Service) markRefresh(ctx context.Context, target contract.SessionID, wake bool) *contract.Error {
	mark, err := id("refresh_", s.now())
	if err != nil {
		return failure(err)
	}
	handle, problem := s.lockSession(ctx, target)
	if problem != nil {
		return problem
	}
	handle.MarkRefresh(mark, wake)
	if channel := handle.Channel(); channel != nil {
		channel.Wake()
	}
	handle.Unlock()
	return nil
}

// refreshBox restarts a session's box once its turn ends, so that it comes up on the container its new harness calls for. It does
// not wake the session: a wake already scheduled, or an input that follows, starts the box again.
func (s *Service) refreshBox(ctx context.Context, target store.Session) {
	if problem := s.markRefresh(ctx, target.ID, false); problem != nil && problem.Code != contract.ErrNotFound {
		log.Printf("session %s: box restart: %v", target.ID, problem)
	}
	s.reconciler.Kick()
}

// BoxStopped starts a box marked to refresh straight back up. Its wake waits for the stop because Dispatch steers a
// wake into an open turn, so an earlier one would be read on the old binary and leave nothing to start the box. Held past its
// turn, the box then needs nothing different. It carries an update notice's ID, so it goes once per mark, however often the box
// stops before it says hello, and a close does not pass it to the parent.
func (s *Service) BoxStopped(ctx context.Context, id contract.SessionID) {
	handle, ok := s.live.LookupSession(id)
	if !ok {
		return
	}
	mark := handle.RefreshWake()
	if mark == "" {
		return
	}
	session, err := s.store.Session(ctx, id)
	if err != nil {
		log.Printf("session %s: box restart: %v", id, err)
		return
	}
	notice, err := s.engineEvent(session.Room, contract.SessionRestarted{Session: id, Refreshed: true, ClientID: store.BoxUpdateNoticeID(session.Box, "restarted:"+mark)})
	if err == nil {
		err = s.store.NoticeRestarted(ctx, notice)
	}
	if err != nil {
		log.Printf("session %s: box restart: %v", id, err)
	}
}

// SessionSetBranch makes branch the session's branch on its repository, which the owner does to move a live session to a new
// name. The session's earlier branches stay its own, and it gets a notice with the new one. Nothing is pushed or renamed.
func (s *Service) SessionSetBranch(ctx context.Context, caller contract.Principal, req contract.SessionSetBranchRequest) (contract.SessionSetBranchResponse, *contract.Error) {
	var response contract.SessionSetBranchResponse
	target, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	if target.Repo == "" {
		return response, invalid("the session has no repository")
	}
	if !enginegit.ValidBranch(req.Branch) {
		return response, invalid("branch must be letters, digits, dots, underscores or hyphens, start with a letter or digit, not end in . or .lock, not hold ..")
	}
	unavailable, err := s.repos.Unavailable(ctx, target.Repo)
	if err != nil {
		return response, failure(err)
	}
	if unavailable[req.Branch] {
		return response, invalid("branch " + req.Branch + " is main, master, HEAD, the repository's default branch or a branch on GitHub; no session may have it")
	}
	if err := s.store.AddBranch(ctx, target.Repo, target.ID, req.Branch, time.Now()); err != nil {
		if errors.Is(err, store.ErrBranchTaken) {
			return response, invalid("another session has that branch")
		}
		return response, failure(err)
	}
	text := "Your branch is now " + req.Branch + " on " + string(target.Repo) + ". Your earlier branches stay yours. Nothing was renamed on GitHub; `git branch -m " + req.Branch + "` and push when you move the work."
	notice, err := s.engineEvent(target.Room, contract.SessionNotice{Session: target.ID, Text: text, ClientID: "set-branch:" + req.Branch})
	if err == nil {
		err = s.store.SendSessionNotice(ctx, notice, target.ID)
	}
	if err != nil {
		return response, failure(err)
	}
	return response, nil
}

// SessionClear starts a fresh harness conversation on the session's next turn, keeping the session, box,
// files, branch, goal, children, holds, subscriptions and pending deliveries. Owner-only.
func (s *Service) SessionClear(ctx context.Context, caller contract.Principal, req contract.SessionClearRequest) (contract.SessionClearResponse, *contract.Error) {
	var response contract.SessionClearResponse
	if caller.Kind != contract.PrincipalOwner {
		return response, forbidden()
	}
	target, problem := s.resolveSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	event, err := s.event(target.Room, caller, contract.SessionCleared{Session: target.ID})
	if err != nil {
		return response, failure(err)
	}
	if err := s.store.ClearSession(ctx, target.ID, event); err != nil {
		if errors.Is(err, store.ErrTurnRunning) {
			return response, &contract.Error{Code: contract.ErrConflict, Message: "stop the turn first"}
		}
		if errors.Is(err, store.ErrSessionClosing) {
			return response, &contract.Error{Code: contract.ErrConflict, Message: "session is closing"}
		}
		if errors.Is(err, store.ErrNotFound) {
			return response, &contract.Error{Code: contract.ErrNotFound, Message: fmt.Sprintf("session %s is closed or does not exist", req.Session)}
		}
		return response, failure(err)
	}
	s.reapWorkers()
	return response, nil
}

// SessionSetSize shrinks a live session's box. Admission reads sizes from the store on every pass, so the reservation drops at
// once, and the slice takes the size at the box's next start. A container keeps the --cpus and --memory it was made with, so a
// larger size could not be held to and is refused.
func (s *Service) SessionSetSize(ctx context.Context, caller contract.Principal, req contract.SessionSetSizeRequest) (contract.SessionSetSizeResponse, *contract.Error) {
	var response contract.SessionSetSizeResponse
	target, problem := s.managedSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	size, ok := box.Size(req.Size)
	if !ok {
		return response, invalid("size must be agent, small, medium, large or xlarge")
	}
	current, err := s.store.Box(ctx, target.Box)
	if err != nil {
		return response, failure(err)
	}
	if size.Name == current.Size.Name {
		return response, invalid(fmt.Sprintf("session %s already has size %s", target.Name, size.Name))
	}
	if size.MemBytes > current.Size.MemBytes {
		return response, invalid(fmt.Sprintf("session %s has size %s, and a box cannot grow: its container keeps the limits it was made with. Start a new session with size %s for the work that needs it.", target.Name, current.Size.Name, size.Name))
	}
	if target.Compose != "" && s.compose != nil {
		file, err := s.compose.Load(ctx, target.Room, target.Repo, target.Compose)
		if err == nil {
			err = file.CheckLimits(size)
		}
		if err != nil {
			return response, composeProblem(err)
		}
	}
	event, err := s.event(target.Room, caller, contract.SessionSizeChanged{Session: target.ID, Size: size.Name})
	if err != nil {
		return response, failure(err)
	}
	if err := s.store.SetBoxSize(ctx, target.ID, current.Size.Name, size.Name, event); err != nil {
		if errors.Is(err, store.ErrSizeChanged) {
			return response, &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s changed size while this request was being made; read its size again and decide from that", target.Name)}
		}
		if errors.Is(err, store.ErrTreeForbidden) {
			return response, &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("session %s is not under you; you manage only sessions below you, so ask your parent", target.Name)}
		}
		return response, failure(err)
	}
	return response, nil
}

// SessionSetProfile moves a session to another profile. A failed session wakes to carry its failed input with it.
func (s *Service) SessionSetProfile(ctx context.Context, caller contract.Principal, req contract.SessionSetProfileRequest) (contract.SessionSetProfileResponse, *contract.Error) {
	var response contract.SessionSetProfileResponse
	target, problem := s.managedSession(ctx, caller, req.Session)
	if problem != nil {
		return response, problem
	}
	event, err := s.event(target.Room, caller, contract.SessionProfileChanged{Session: target.ID, Profile: req.Profile})
	if err != nil {
		return response, failure(err)
	}
	switching := false
	// The harnesses are compared, the target checked and the write committed under one hold of the profile registry, so an edit of
	// either profile cannot land between the decision and the write.
	problem = s.withProfile(req.Profile, func(view profileView, next conversationProfile) *contract.Error {
		current, err := view(target.Profile)
		if err != nil {
			return failure(err)
		}
		var harness *store.HarnessSwitch
		admission, problem := s.profileAdmission(ctx, target, next.admitTarget)
		if problem != nil {
			return problem
		}
		split := admission.Activation.Account != ""
		if current.Harness != next.Harness {
			if problem := s.checkHarnessSwitch(ctx, target, req.Profile, split); problem != nil {
				return problem
			}
			if !split {
				switching = true
				harness = &store.HarnessSwitch{RequireHandoff: true}
			}
		}
		if err := s.store.SetSessionProfile(ctx, target.ID, target.Profile, req.Profile, event, harness, admission); err != nil {
			if errors.Is(err, store.ErrAdmissionStale) {
				return &contract.Error{Code: contract.ErrConflict, Message: "provider activation changed; retry the profile change"}
			}
			if harness != nil && errors.Is(err, store.ErrSessionClosing) {
				return &contract.Error{Code: contract.ErrConflict, Message: "session is closing"}
			}
			if errors.Is(err, store.ErrProfileChanged) {
				return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s changed profile while this request was being made; read its profile again and decide from that", target.Name)}
			}
			if errors.Is(err, store.ErrNoHandoff) {
				return &contract.Error{Code: contract.ErrConflict, Message: fmt.Sprintf("session %s runs in a box that cannot hand its conversation to another harness yet; try again after its box has restarted, or start a new session on profile %s", target.Name, req.Profile)}
			}
			if errors.Is(err, store.ErrTreeForbidden) {
				return &contract.Error{Code: contract.ErrForbidden, Message: fmt.Sprintf("session %s is not under you; you manage only sessions below you, so ask your parent", target.Name)}
			}
			return failure(err)
		}
		return nil
	})
	if problem == nil {
		s.providerGate.dropUnservedPins(ctx, []store.Session{target}, req.Profile)
		if switching {
			s.refreshBox(ctx, target)
		} else if harness, err := s.store.BoxHarness(ctx, target.Box); err == nil && harness == contract.HarnessPig {
			// A snapshot for the caller, never a second decision about when to stop.
			held, err := s.store.Responsibilities(ctx, target.ID)
			if err == nil && held.RunsInBox() {
				waiting := slices.DeleteFunc(held, func(item contract.Responsibility) bool { return !store.RunsInBox(item) })
				when := room.ResponsibilityNames(waiting) + " end"
				if len(waiting) == 1 {
					waiting[0].ID = ""
					when = "1 " + room.ResponsibilityName(waiting[0]) + " ends"
				}
				response.Notice = "Profile saved. The box will restart in compute-only mode when " + when + ". Your workspace is kept."
			}
		}
	}
	return response, problem
}

func checkLength(field, value string, limit int, detailIn string) *contract.Error {
	if utf8.RuneCountInString(value) > limit {
		return invalid(fmt.Sprintf("%s is longer than %d characters; keep the detail in %s", field, limit, detailIn))
	}
	return nil
}
