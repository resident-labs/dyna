package engine

import (
	"context"
	"errors"
	"log"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/resident-labs/dyna/engine/prompt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

var errStaleLaunch = &contract.Error{Code: contract.ErrConflict, Message: "this box was made before its session changed harness and is being replaced"}

func (s *Service) BoxHello(ctx context.Context, caller contract.Principal, req contract.BoxHelloRequest) (contract.BoxHelloResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.BoxHelloResponse{}, forbidden()
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	var harness contract.Harness
	computeOnly := false
	// A cold catalog must not choose a local harness by default. Warm it
	// outside the registry lock, then resolve the startup mode in one snapshot.
	snapshot, err := s.store.ProviderActivations(ctx)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	if len(snapshot.Providers) > 0 && acpProvider(s.profiles.Harness(session.Profile)) == "" {
		if _, err := s.providerGate.catalog(ctx); err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
	}
	err = s.withConversationProfile(session.Profile, func(p conversationProfile) error {
		harness = p.Harness
		admission, err := s.providerGate.admitModel(ctx, session, p.admitTarget)
		computeOnly = admission.Activation.Account != "" || admission.Hold != ""
		return err
	})
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	if harness == contract.HarnessAgy && !snapshot.Providers[contract.ProviderAgy].Serving() {
		return contract.BoxHelloResponse{}, &contract.Error{Code: contract.ErrConflict, Message: contract.AgyLegacyRetired}
	}
	if harness == contract.HarnessVibe && !snapshot.Providers[contract.ProviderVibe].Serving() {
		return contract.BoxHelloResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "the isolated Vibe runtime is not active"}
	}
	if computeOnly && (!req.ComputeOnly || !req.Conversations || req.Workspace == "") {
		return contract.BoxHelloResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "this session needs a compute-only agent; retire the legacy box before migration"}
	}
	// A capability on a newer agent is not permission to replace legacy native state.
	req.Conversations = computeOnly
	// A container made before the session's handoff became due has the old harness's layout: it lacks the mounts and the label the new
	// harness needs, so it is told nothing, given no startup time and replaced. A box already up with a turn running is left to finish
	// it: the stored fence stops it between turns.
	if session.HandoffGen > 0 && req.LaunchGen != session.HandoffGen {
		stopped, err := s.store.StopStartingBox(ctx, session.Box)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
		if stopped {
			s.reconciler.Kick()
			return contract.BoxHelloResponse{}, errStaleLaunch
		}
	}
	// The old box also knows its session id. Don't treat its requested
	// generation as evidence of recreation: check the running container.
	if legacy, previous, err := s.store.LegacyAgyLaunch(ctx, session.Box); err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	} else if legacy {
		refuse := &contract.Error{Code: contract.ErrConflict, Message: "this legacy Antigravity box must be recreated for PiG; choose a PiG profile and ask the owner to replace the stopped box"}
		if session.Turn != "" {
			return contract.BoxHelloResponse{}, &contract.Error{Code: contract.ErrConflict, Message: "unfinished legacy Antigravity turn: request session stop, then have the owner replace the stopped box on a PiG profile"}
		}
		if harness != contract.HarnessPig || req.LaunchGen <= previous || req.LaunchGen != session.HandoffGen {
			return contract.BoxHelloResponse{}, refuse
		}
		status, found, err := s.boxes.Inspect(ctx, session.Box)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
		if !found || !status.Running || status.StaleLayout || status.Handoff != strconv.FormatInt(req.LaunchGen, 10) {
			return contract.BoxHelloResponse{}, refuse
		}
	}
	// This goes before the box is ready, or a mark from its last run could stop it again.
	if handle, ok := s.lookupSession(session.ID); ok {
		handle.ClearRefresh()
		handle.Unlock()
	}
	current, err := s.store.Box(ctx, session.Box)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	if req.WaitForChannel && (current.State == contract.BoxCreating || current.State == contract.BoxStarting) {
		event, eventErr := s.engineEvent(session.Room, contract.BoxChanged{})
		if eventErr != nil {
			return contract.BoxHelloResponse{}, failure(eventErr)
		}
		obsolete, err := s.store.BeginSessionStartup(ctx, current, req.LaunchGen, event)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
		if obsolete {
			s.reconciler.Kick()
			return contract.BoxHelloResponse{}, errStaleLaunch
		}
	} else if current.State == contract.BoxCreating || current.State == contract.BoxStarting || current.State == contract.BoxLost {
		_, err = s.transition(ctx, session.Room, current, contract.BoxReady, "", "")
		if errors.Is(err, store.ErrNotFound) && current.State == contract.BoxCreating {
			current, err = s.store.Box(ctx, session.Box)
			if err == nil && current.State == contract.BoxStarting {
				_, err = s.transition(ctx, session.Room, current, contract.BoxReady, "", "")
			} else if err == nil && current.State != contract.BoxReady {
				err = store.ErrNotFound
			}
		}
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
	} else if current.State != contract.BoxReady && current.State != contract.BoxClosing {
		return contract.BoxHelloResponse{}, invalid("box is not starting, ready, or closing")
	}
	model, _, err := s.profiles.Model(session.Profile)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	var repos []contract.BoxRepo
	if s.repos != nil {
		current, err := s.store.Box(ctx, session.Box)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
		// A session's first setup cuts its branch from the cache, so the cache is made current now, not at box creation.
		hadTurns, err := s.store.SessionHasTurns(ctx, session.ID)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
		if hadTurns {
			repos, err = s.repos.Get(ctx, session.ID, current.Host, false)
		} else {
			var stale string
			repos, stale, err = s.repos.Seed(ctx, session.ID, current.Host)
			if err == nil && stale != "" {
				var event contract.Event
				if event, err = s.engineEvent(session.Room, contract.SessionNotice{Session: session.ID, Text: stale, ClientID: "seed-stale:" + string(session.Box)}); err == nil {
					err = s.store.SendSessionNotice(ctx, event, session.ID)
				}
			}
		}
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
	}
	var files []contract.TranscriptFile
	if !computeOnly {
		files, err = s.store.Transcripts(ctx, session.ID)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
	}
	// Unnamed workflow agents are never resumed. Their transcript stays in the engine for inspection.
	files = slices.DeleteFunc(files, func(file contract.TranscriptFile) bool { return strings.HasPrefix(file.Path, agentsFolder+"once-") })
	vars, err := s.sessionPrompt(ctx, session, current.Size, repos)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	workflows2, err := s.boxWorkflows2(ctx, session.ID)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	account, err := s.store.GitHubAccount(ctx, session.Room)
	if err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	gitName, gitEmail := s.gitIdentity(account)
	signingKey, problem := s.boxSigningKey(ctx, session.Room)
	if problem != nil {
		return contract.BoxHelloResponse{}, problem
	}
	githubAvailable, discordAvailable := s.sessionTools(ctx, session.ID, account)
	if computeOnly {
		harness = ""
		session.Handoff, session.HandoffGen = false, 0
	}
	var hostJobs []contract.BoxHostJob
	if req.HostJobs {
		hostJobs, err = s.store.RunningHostJobs(ctx, session.ID)
		if err != nil {
			return contract.BoxHelloResponse{}, failure(err)
		}
	}
	if err := s.store.NoteBoxHello(ctx, session.Box, req, harness, hostJobs...); err != nil {
		return contract.BoxHelloResponse{}, failure(err)
	}
	return contract.BoxHelloResponse{HostJobs: hostJobs, ComputeOnly: computeOnly, Harness: harness, Discord: discordAvailable, Room: session.Room, GitName: gitName, GitEmail: gitEmail, GitSigningKey: signingKey, Session: session.ID, Box: session.Box, Model: model, ModelInstructions: prompt.ModelInstructions(model), TextOnlyModels: s.profiles.TextOnlyModels(), CompactTokens: s.profiles.CompactionTokens(session.Profile), Repos: repos, Transcripts: files, Instructions: prompt.Session(vars), WorkerInstructions: prompt.CoreAgent, Root: vars.Role == prompt.Root, Workflows2: workflows2, AgentSlots: agentSlots(current.Size.MemBytes), GitHub: githubAvailable, Fresh: !computeOnly && session.ClearedAt > 0, Handoff: session.Handoff, HandoffGen: handoffGen(session), Codemode: s.profileCodemode(session.Profile)}, nil
}

func (s *Service) sessionTools(ctx context.Context, session contract.SessionID, account store.GitHubIdentity) (github, discord bool) {
	_, problem := s.discordClient(ctx, contract.Principal{Kind: contract.PrincipalSession, Session: session})
	return s.githubTools != nil && (s.githubAccounts == nil || account.Login != "" || s.githubAccounts.DefaultToken != ""), problem == nil
}

// currentPrompt reads the same session facts for a newly opened worker and one
// that stayed alive across an engine restart. Neither claims a new branch.
func (s *Service) currentPrompt(ctx context.Context, session store.Session, size contract.BoxSize) (prompt.Vars, *contract.Error) {
	var repos []contract.BoxRepo
	if session.Repo != "" {
		branches, err := s.store.SessionBranches(ctx, session.Repo, session.ID)
		if err != nil {
			return prompt.Vars{}, failure(err)
		}
		if len(branches) == 0 {
			return prompt.Vars{}, staleConversation()
		}
		repos = []contract.BoxRepo{{Name: session.Repo, Branch: branches[0]}}
	}
	vars, err := s.sessionPrompt(ctx, session, size, repos)
	if err != nil {
		return prompt.Vars{}, failure(err)
	}
	return vars, nil
}

// sessionPrompt describes the session and its compute, independent of where the model runs.
// Unlike BoxHello it never acknowledges startup, seeds a checkout or forgets running jobs.
func (s *Service) sessionPrompt(ctx context.Context, session store.Session, size contract.BoxSize, repos []contract.BoxRepo) (prompt.Vars, error) {
	roomName, parentName, soul, err := s.store.SessionPromptFacts(ctx, session.ID)
	if err != nil {
		return prompt.Vars{}, err
	}
	vars := prompt.Vars{Role: prompt.Worker, Name: session.Name, ID: session.ID, Room: roomName, RoomID: session.Room, Parent: parentName, Soul: soul, CPUs: size.CPUs, MemBytes: size.MemBytes}
	if len(repos) > 0 {
		vars.Repo = &repos[0]
	}
	if parentName == "" {
		vars.Role = prompt.Root
		hosts, err := s.store.Hosts(ctx)
		if err != nil {
			return prompt.Vars{}, err
		}
		vars.Host = "the engine host"
		for _, h := range hosts {
			if h.EngineHost != nil && *h.EngineHost {
				vars.Host = string(h.Name)
				break
			}
		}
		members, err := s.store.Members(ctx, session.Room)
		if err != nil {
			return prompt.Vars{}, err
		}
		for _, m := range members {
			if m.ID != session.ID {
				vars.Council = append(vars.Council, m.Name)
			}
		}
		vars.Shared, vars.GlobalRules, vars.RoomRules = s.layout.Shared(session.Room), s.layout.Instructions(""), s.layout.Instructions(session.Room)
	} else {
		hasChildren, err := s.store.SessionHasChildren(ctx, session.ID)
		if err != nil {
			return prompt.Vars{}, err
		}
		if hasChildren {
			vars.Role = prompt.Lead
		}
	}
	return vars, nil
}

func (s *Service) DeliveryDone(ctx context.Context, caller contract.Principal, req contract.DeliveryDoneRequest) (contract.DeliveryDoneResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.DeliveryDoneResponse{}, forbidden()
	}
	if err := s.store.DeliveryDone(ctx, caller.Session, req.Delivery); err != nil {
		return contract.DeliveryDoneResponse{}, failure(err)
	}
	return contract.DeliveryDoneResponse{}, nil
}

func (s *Service) TurnOutput(ctx context.Context, caller contract.Principal, req contract.TurnOutputRequest) (contract.TurnOutputResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.TurnOutputResponse{}, forbidden()
	}
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return contract.TurnOutputResponse{}, failure(err)
	}
	if req.Outcome != contract.TurnCompleted && req.Outcome != contract.TurnFailed && req.Outcome != contract.TurnStopped {
		return contract.TurnOutputResponse{}, invalid("invalid turn outcome")
	}
	if req.Cause == contract.CauseNotStarted {
		if req.Outcome != contract.TurnStopped {
			return contract.TurnOutputResponse{}, invalid("not_started needs a stopped outcome")
		}
	} else if req.Cause != "" && req.Outcome != contract.TurnFailed {
		return contract.TurnOutputResponse{}, invalid("turn cause needs a failed outcome")
	}
	switch req.Cause {
	case "", contract.CauseSetupFailed, contract.CauseModelFailed, contract.CauseOutputLimit, contract.CauseHarnessFailed, contract.CauseSetModelFailed, contract.CauseNotStarted:
	default:
		return contract.TurnOutputResponse{}, invalid("invalid turn cause")
	}
	if req.ModelRetryAfterSeconds < 0 || req.ModelRetryAfterSeconds > contract.MaxModelQuotaResetSeconds || (req.ModelRetryAfterSeconds != 0 && req.Cause != contract.CauseModelFailed) {
		return contract.TurnOutputResponse{}, invalid("model retry reset needs a model failure and a valid duration")
	}
	// Close stops the agent program under a running turn, so that turn reports the program's end. The session is closing, so
	// the turn was ended by the close and did not fail.
	if session.Closing && req.Outcome == contract.TurnFailed && req.Cause == contract.CauseHarnessFailed {
		req.Outcome, req.Cause, req.Error = contract.TurnStopped, contract.CauseClosed, ""
	}
	req.Usage.Model = req.Model
	// The harness that served the turn is that of the box it was dispatched on, not the session's now: the session may have changed
	// harness, or its profile been edited, while it ran.
	served, err := s.store.TurnHarness(ctx, session.ID, req.Turn)
	if err != nil {
		return contract.TurnOutputResponse{}, failure(err)
	}
	if served == "" {
		served = s.profiles.Harness(session.Profile)
	}
	// A cooperative stop can beat the task.done response. Older PiG workers
	// can also ask for another model response and report the engine's exact
	// refusal as a failure. Neither is success without this turn's receipt.
	const legacyTaskEnded = `OpenAI API error (409): {"code":"task_ended","message":"the task ended; no new work can start in this session"}`
	stopped := req.Outcome == contract.TurnStopped && req.Cause == "" && req.Error == ""
	refused := served == contract.HarnessPig && req.Outcome == contract.TurnFailed && req.Cause == contract.CauseModelFailed && req.Error == legacyTaskEnded && req.ModelRetryAfterSeconds == 0
	if stopped || refused {
		completed, err := s.store.CompletedTaskTurn(ctx, session.Room, session.ID, req.Turn)
		if err != nil {
			return contract.TurnOutputResponse{}, failure(err)
		}
		if completed {
			req.Outcome, req.Cause, req.Error = contract.TurnCompleted, "", ""
		}
	}
	req.OneWake = served == contract.HarnessAgy || served == contract.HarnessVibe && req.OneWake
	last, err := s.finishSaid(ctx, session, req.Turn)
	if err == nil && req.Outcome == contract.TurnCompleted {
		req.Named, err = s.namedReplies(ctx, session, req.Turn, last)
	}
	if err != nil {
		log.Printf("turn %s: messages to agents: %v", req.Turn, err)
	}
	if len(req.Data) > 0 {
		return contract.TurnOutputResponse{}, invalid("turn output does not accept structured result data")
	}
	event, err := s.event(session.Room, caller, contract.TurnEnded{Session: session.ID, Turn: req.Turn, Outcome: req.Outcome, Final: req.Final, Data: req.Data, DataAttachment: req.DataAttachment, Attachments: req.Attachments, Usage: req.Usage, Error: req.Error, Cause: req.Cause, ShellJobs: req.ShellJobs, Jobs: req.Jobs, HostJobs: req.HostJobs})
	if err != nil {
		return contract.TurnOutputResponse{}, failure(err)
	}
	if err = s.store.EndTurn(ctx, session.ID, req, event); err != nil {
		return contract.TurnOutputResponse{}, failure(err)
	}
	return contract.TurnOutputResponse{}, nil
}

func (s *Service) TurnActivity(ctx context.Context, caller contract.Principal, req contract.TurnActivityRequest) (contract.TurnActivityResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.TurnActivityResponse{}, forbidden()
	}
	if req.Kind == "" {
		req.Kind = contract.ActivityTool // a box agent that predates kinds reports tool calls only
	}
	if req.Kind != contract.ActivityTool && req.Kind != contract.ActivityCompaction && req.Kind != contract.ActivityModel && req.Kind != contract.ActivityModelWait {
		return contract.TurnActivityResponse{}, invalid("activity kind must be tool, compaction or model")
	}
	if !utf8.ValidString(req.Label) || strings.ContainsAny(req.Label, "\r\n") || utf8.RuneCountInString(req.Label) > 80 {
		return contract.TurnActivityResponse{}, invalid("activity label must be one line of at most 80 characters")
	}
	session, open, err := s.store.OpenSession(ctx, caller.Session)
	if err != nil {
		return contract.TurnActivityResponse{}, failure(err)
	}
	if !open {
		return contract.TurnActivityResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
	}
	if req.Finished != nil && (req.Finished.Call == "" || len(req.Finished.Call) > 300 || req.Finished.DurationMs < 0) {
		return contract.TurnActivityResponse{}, invalid("finished call must name a call and a duration of at least 0")
	}
	body := contract.TurnActivity{Session: caller.Session, Turn: req.Turn, Kind: req.Kind, Label: req.Label, Finished: req.Finished}
	event, err := s.event(session.Room, caller, body)
	if err != nil {
		return contract.TurnActivityResponse{}, failure(err)
	}
	handle, problem := s.createSession(ctx, session.ID)
	if problem != nil {
		return contract.TurnActivityResponse{}, problem
	}
	if err := s.store.MarkTurnActive(ctx, session.ID, req.Turn, s.now()); err != nil {
		return contract.TurnActivityResponse{}, failure(err)
	}
	if !handle.PublishActivity(session.Room, body, event) {
		return contract.TurnActivityResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "session is closed"}
	}
	return contract.TurnActivityResponse{}, nil
}

func (s *Service) ConversationRead(ctx context.Context, caller contract.Principal, req contract.ConversationReadRequest) (contract.ConversationReadResponse, *contract.Error) {
	if req.Seq < 0 || (req.Conversation.Kind != contract.ConversationFeed && req.Conversation.Kind != contract.ConversationDM) {
		return contract.ConversationReadResponse{}, invalid("invalid conversation or seq")
	}
	home := string(req.Conversation.Kind)
	if req.Conversation.Kind == contract.ConversationDM {
		session, err := s.store.Session(ctx, req.Conversation.Session)
		if err != nil {
			return contract.ConversationReadResponse{}, failure(err)
		}
		if session.Room != req.Room {
			return contract.ConversationReadResponse{}, invalid("session does not belong to room")
		}
		home += ":" + string(req.Conversation.Session)
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	seq, err := s.store.SetConversationRead(ctx, req.Room, home, req.Seq)
	if err != nil {
		return contract.ConversationReadResponse{}, failure(err)
	}
	event, err := s.event(req.Room, caller, contract.ConversationRead{Room: req.Room, Conversation: req.Conversation, Seq: seq})
	if err != nil {
		return contract.ConversationReadResponse{}, failure(err)
	}
	s.live.Publish(req.Room, event, false)
	return contract.ConversationReadResponse{}, nil
}

// handoffGen names a session's pending handoff for the box, empty when there is none.
func handoffGen(session store.Session) string {
	if !session.Handoff {
		return ""
	}
	return strconv.FormatInt(session.HandoffGen, 10)
}
