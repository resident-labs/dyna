package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/resident-labs/dyna/engine/prompt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/workflowmeta"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/room"
)

const (
	workflowScriptBytes = 1 << 20
	// workerMemory is what one Pi process of a crew is given. The box's memory.high divided by it bounds the fan-out.
	workerMemory = 512 << 20
)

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

// workflowScript reads a script's meta, with its profiles and its repository among the room's.
func (s *Service) workflowScript(ctx context.Context, roomID contract.RoomID, script string) (workflowmeta.Meta, contract.RepoName, *contract.Error) {
	if len(script) > workflowScriptBytes {
		return workflowmeta.Meta{}, "", invalid("the script is over 1 MiB")
	}
	meta, err := workflowmeta.Parse(script)
	if err != nil {
		return meta, "", invalid(err.Error())
	}
	if meta.Inbox {
		return meta, "", invalid("meta.inbox is for workflows v2 (dyna workflow2 run); workflows v1 has no inbox")
	}
	for _, name := range meta.Profiles {
		if _, _, err := s.profiles.Model(name); err != nil {
			return meta, "", invalid("unknown profile " + string(name))
		}
		if problem := s.pigOnly(name, "workflow workers"); problem != nil {
			return meta, "", problem
		}
	}
	repos, err := s.store.RoomRepos(ctx, roomID)
	if err != nil {
		return meta, "", failure(err)
	}
	repo, err := room.RepoForSession(repos, meta.Repo, "")
	if err != nil {
		return meta, "", invalid(err.Error())
	}
	return meta, repo, nil
}

// WorkflowRun checks a script and starts its crew: one child session of the caller, in one box, whose only turn runs it.
// Everything a script can get wrong in its meta fails here, before a box or a model is spent on it.
func (s *Service) WorkflowRun(ctx context.Context, caller contract.Principal, req contract.WorkflowRunRequest) (contract.WorkflowRunResponse, *contract.Error) {
	return s.workflowRun(ctx, caller, req, "")
}

func (s *Service) workflowRun(ctx context.Context, caller contract.Principal, req contract.WorkflowRunRequest, service contract.SubscriptionID) (contract.WorkflowRunResponse, *contract.Error) {
	var response contract.WorkflowRunResponse
	roomID, problem := s.workflowRoom(ctx, caller, req.Room)
	if problem != nil {
		return response, problem
	}
	effective, err := s.store.WorkflowEffective(ctx, roomID)
	if err != nil {
		return response, failure(err)
	}
	if problem := s.workflowStarters(ctx, caller, roomID, effective); problem != nil {
		return response, problem
	}
	if req.Resume != "" && !effective.Resume {
		return response, workflowRefusal(contract.WorkflowSetting(contract.WorkflowFeatureResume), "starting a run with resume is turned off in this room")
	}
	if len(req.ClientID) > 64 {
		return response, invalid("clientId is longer than 64 characters")
	}
	if req.Args != "" && !json.Valid([]byte(req.Args)) {
		return response, invalid("args is not JSON")
	}
	meta, repo, problem := s.workflowScript(ctx, roomID, req.Script)
	if problem != nil {
		return response, problem
	}
	if problem := workflowProfiles(effective, meta.Profiles); problem != nil {
		return response, problem
	}
	if req.Host != "" && req.SameHost {
		return response, invalid("host and sameHost cannot be used together")
	}
	var host contract.HostName
	if req.Resume != "" {
		resumed, err := s.store.WorkflowRun(ctx, req.Resume)
		if err != nil {
			return response, failure(err)
		}
		if resumed.Room != roomID {
			return response, forbidden()
		}
		if resumed.State == contract.WorkflowRunning {
			return response, &contract.Error{Code: contract.ErrConflict, Message: "that run is still going; it resumes by itself after a box loss, and reload changes its script"}
		}
		if resumed.Repo != repo {
			return response, invalid("a resumed run stays on its repository, " + string(resumed.Repo))
		}
		if req.Host == "" && !req.SameHost && meta.Host == "" {
			prevHost, err := s.store.SessionPinnedHost(ctx, roomID, resumed.Session)
			if err != nil {
				return response, failure(err)
			}
			host = prevHost
		}
	}
	if !req.SameHost {
		host = cmp.Or(req.Host, meta.Host, host)
	}
	runID, err := id("wf_", s.now())
	if err != nil {
		return response, failure(err)
	}
	name := meta.Name + "-" + strings.ToLower(runID[len(runID)-6:])
	if !mentionName.MatchString(name) {
		return response, invalid("meta.name must be letters, digits, dots, underscores or hyphens, at most 57 of them, and start with a letter or digit")
	}
	run := store.WorkflowRun{Subscription: service, ID: contract.WorkflowRunID(runID), Room: roomID, Name: meta.Name, Description: meta.Description, Script: req.Script, Args: req.Args, Profiles: meta.Profiles, Repo: repo, Resume: req.Resume, MaxRuns: effective.MaxRuns}
	started, problem := s.startSession(ctx, caller, contract.SessionStartRequest{Room: roomID, Name: name, Profile: meta.Profiles[0], Repo: repo, Size: cmp.Or(meta.Size, effective.Size), GPU: meta.GPU, Host: host, SameHost: req.SameHost, Brief: "Run workflow " + meta.Name + ".", ClientID: req.ClientID}, "", &run)
	if problem != nil {
		return response, problem
	}
	// A retried client ID returns the first run.
	stored, err := s.store.SessionWorkflow(ctx, started.Session)
	if err != nil {
		return response, failure(err)
	}
	return contract.WorkflowRunResponse{Run: stored.ID, Session: started.Session, Box: started.Box}, nil
}

// WorkflowReload gives a running run a new script, which its crew runs in place of the old one in the same box, on the same
// branches and journal. The meta must keep the run's name, repo and size, which its session and box were made for.
func (s *Service) WorkflowReload(ctx context.Context, caller contract.Principal, req contract.WorkflowReloadRequest) (contract.WorkflowReloadResponse, *contract.Error) {
	run, problem := s.managedWorkflow(ctx, caller, req.Run)
	if problem != nil {
		return contract.WorkflowReloadResponse{}, problem
	}
	if run.Subscription != "" && run.Key == "" {
		return contract.WorkflowReloadResponse{}, invalid("this run is a workflow service: subscription update ID --workflow FILE reloads it and keeps the script for restarts")
	}
	return s.reloadRun(ctx, run, req.Script)
}

// reloadRun makes script the newest version of a running run.
func (s *Service) reloadRun(ctx context.Context, run store.WorkflowRun, script string) (contract.WorkflowReloadResponse, *contract.Error) {
	var response contract.WorkflowReloadResponse
	ended := &contract.Error{Code: contract.ErrConflict, Message: "run " + string(run.ID) + " has ended; reload is for a running run, and workflow run with resume starts a new one from an ended run"}
	meta, repo, problem := s.workflowScript(ctx, run.Room, script)
	if problem != nil {
		return response, problem
	}
	effective, err := s.store.WorkflowEffective(ctx, run.Room)
	if err != nil {
		return response, failure(err)
	}
	if problem := workflowProfiles(effective, meta.Profiles); problem != nil {
		return response, problem
	}
	current, err := workflowmeta.Parse(run.Script)
	if err != nil {
		return response, failure(err)
	}
	for _, field := range []struct{ name, now, was string }{{"name", meta.Name, run.Name}, {"repo", string(repo), string(run.Repo)}, {"size", string(meta.Size), string(current.Size)}, {"gpu", strconv.Itoa(int(meta.GPU)), strconv.Itoa(int(current.GPU))}, {"host", string(meta.Host), string(current.Host)}} {
		if field.now != field.was {
			return response, invalid(fmt.Sprintf("a reload keeps the run's meta.%s, which is %s, and this script has %s; a different %s needs a new run", field.name, metaText(field.was), metaText(field.now), field.name))
		}
	}
	version, err := s.store.ReloadWorkflow(ctx, run.ID, script, meta.Description, meta.Profiles, s.now())
	if errors.Is(err, store.ErrWorkflowEnded) {
		return response, ended
	}
	if err != nil {
		return response, failure(err)
	}
	return contract.WorkflowReloadResponse{Run: run.ID, Version: version}, nil
}

// metaText quotes a meta value for a message, which says so when the script left it out.
func metaText(value string) string {
	if value == "" {
		return "unset"
	}
	return fmt.Sprintf("%q", value)
}

func (s *Service) workflowInfo(ctx context.Context, run store.WorkflowRun) (contract.WorkflowInfo, error) {
	summary, err := s.store.WorkflowSummary(ctx, run.ID)
	if err != nil {
		return contract.WorkflowInfo{}, err
	}
	_, running, _, err := s.store.WorkflowCounts(ctx, run.ID)
	if err != nil {
		return contract.WorkflowInfo{}, err
	}
	recorded, err := s.store.SessionBranches(ctx, run.Repo, run.Session)
	info := contract.WorkflowInfo{Subscription: run.Subscription, Key: run.Key, Run: run.ID, Room: run.Room, Session: run.Session, Name: run.Name, Description: run.Description, Profiles: run.Profiles, Repo: run.Repo, Commit: run.Commit, Version: run.Version, State: run.State, Paused: run.Paused, PausedSteps: run.PausedSteps, ReleasedSteps: run.ReleasedSteps, Result: run.Result, Steps: summary.Steps, Running: running, Failed: summary.Failed, FailedSteps: summary.FailedSteps, Usage: summary.Usage, Started: run.Started, Ended: run.Ended}
	if len(recorded) > 0 {
		info.Branch = recorded[0]
	}
	if n := len(run.StatusLines); n > 0 {
		info.Status, info.StatusAt = harness.Mask(run.StatusLines[n-1].Text), run.StatusLines[n-1].At
	}
	if err != nil {
		return info, err
	}
	return info, s.addService(ctx, &info, run.Served)
}

// addService fills what a service's run shows: its state and counts, its events by key while it runs, and the usage of the
// steps its journal no longer holds.
func (s *Service) addService(ctx context.Context, info *contract.WorkflowInfo, served store.Served) error {
	if info.Subscription == "" || info.Key != "" {
		return nil
	}
	info.Service = served.Info(info.State == contract.WorkflowRunning)
	info.Usage = info.Usage.Plus(served.Usage)
	if info.State != contract.WorkflowRunning {
		return nil
	}
	keys, err := s.store.ServiceKeys(ctx, info.Subscription)
	info.Service.Keys = keys
	return err
}

// statusLineRunes bounds a status() line: one line that a run's header and the Runs list show whole or nearly.
const statusLineRunes = 200

// statusLine is a script's status() text as one line.
func statusLine(text string) string {
	line := strings.Join(strings.Fields(text), " ")
	if runes := []rune(line); len(runes) > statusLineRunes {
		line = string(runes[:statusLineRunes-1]) + "…"
	}
	return line
}

func (s *Service) WorkflowStatus(ctx context.Context, caller contract.Principal, req contract.WorkflowStatusRequest) (contract.WorkflowStatusResponse, *contract.Error) {
	var run store.WorkflowRun
	var err error
	if req.Run != "" {
		run, err = s.store.WorkflowRun(ctx, req.Run)
	} else {
		run, err = s.store.SessionWorkflow(ctx, req.Session)
	}
	if err != nil {
		return contract.WorkflowStatusResponse{}, failure(err)
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return contract.WorkflowStatusResponse{}, problem
	}
	info, err := s.workflowInfo(ctx, run)
	if err != nil {
		return contract.WorkflowStatusResponse{}, failure(err)
	}
	steps, err := s.store.WorkflowSteps(ctx, run.ID)
	if err != nil {
		return contract.WorkflowStatusResponse{}, failure(err)
	}
	merge, err := s.store.WorkflowMerge(ctx, run.ID)
	if err != nil {
		return contract.WorkflowStatusResponse{}, failure(err)
	}
	info.Result = harness.Mask(info.Result)
	for i := range steps {
		maskStep(&steps[i])
	}
	lines := make([]contract.WorkflowStatusLine, 0, len(run.StatusLines))
	for _, line := range run.StatusLines {
		lines = append(lines, contract.WorkflowStatusLine{Text: harness.Mask(line.Text), At: line.At})
	}
	return contract.WorkflowStatusResponse{Run: info, Steps: steps, Merge: merge, StatusLines: lines}, nil
}

// WorkflowStep reads what a journal row leaves out, for the run page. A closed crew keeps it.
func (s *Service) WorkflowStep(ctx context.Context, caller contract.Principal, req contract.WorkflowStepRequest) (contract.WorkflowStepResponse, *contract.Error) {
	run, err := s.store.SessionWorkflow(ctx, req.Session)
	if err != nil {
		return contract.WorkflowStepResponse{}, failure(err)
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return contract.WorkflowStepResponse{}, problem
	}
	out, err := s.store.WorkflowStepOutput(ctx, run.ID, req.Key)
	if err != nil {
		return contract.WorkflowStepResponse{}, failure(err)
	}
	out.Detail, out.Result, out.RawText = harness.Mask(out.Detail), harness.Mask(out.Result), harness.Mask(out.RawText)
	return out, nil
}

// maskStep covers what a read can show: a step's name quotes its command and its reason quotes the command's output.
func maskStep(step *contract.WorkflowStep) {
	step.Name, step.Reason = harness.Mask(step.Name), harness.Mask(step.Reason)
}

func (s *Service) WorkflowList(ctx context.Context, caller contract.Principal, req contract.WorkflowListRequest) (contract.WorkflowListResponse, *contract.Error) {
	roomID, problem := s.workflowRoom(ctx, caller, req.Room)
	if problem != nil {
		return contract.WorkflowListResponse{}, problem
	}
	runs, err := s.store.WorkflowList(ctx, roomID)
	if err != nil {
		return contract.WorkflowListResponse{}, failure(err)
	}
	for i := range runs {
		runs[i].Status = harness.Mask(runs[i].Status)
		if runs[i].Service != nil && runs[i].State == contract.WorkflowRunning {
			if runs[i].Service.Keys, err = s.store.ServiceKeys(ctx, runs[i].Subscription); err != nil {
				return contract.WorkflowListResponse{}, failure(err)
			}
		}
	}
	response := contract.WorkflowListResponse{Runs: runs}
	return response, nil
}

// callerWorkflow finds the run the calling box hosts. The box's identity is the journal's only key.
func (s *Service) callerWorkflow(ctx context.Context, caller contract.Principal) (store.WorkflowRun, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return store.WorkflowRun{}, forbidden()
	}
	run, err := s.store.SessionWorkflow(ctx, caller.Session)
	if errors.Is(err, store.ErrNotFound) {
		return run, &contract.Error{Code: contract.ErrForbidden, Message: "this session is not a workflow run"}
	}
	if err != nil {
		return run, failure(err)
	}
	return run, nil
}

func (s *Service) WorkflowPin(ctx context.Context, caller contract.Principal, req contract.WorkflowPinRequest) (contract.WorkflowPinResponse, *contract.Error) {
	run, problem := s.callerWorkflow(ctx, caller)
	if problem != nil {
		return contract.WorkflowPinResponse{}, problem
	}
	if err := s.store.PinWorkflowCommit(ctx, run.ID, req.Commit); err != nil {
		return contract.WorkflowPinResponse{}, failure(err)
	}
	return contract.WorkflowPinResponse{}, nil
}

func (s *Service) WorkflowStepStart(ctx context.Context, caller contract.Principal, req contract.WorkflowStepStartRequest) (contract.WorkflowStepStartResponse, *contract.Error) {
	run, problem := s.callerWorkflow(ctx, caller)
	if problem != nil {
		return contract.WorkflowStepStartResponse{}, problem
	}
	switch req.Kind {
	case contract.WorkflowStepAgent, contract.WorkflowStepCommand, contract.WorkflowStepPost, contract.WorkflowStepWorkflow, contract.WorkflowStepLog:
	default:
		return contract.WorkflowStepStartResponse{}, invalid("invalid step kind")
	}
	if req.Key == "" || run.State != contract.WorkflowRunning {
		return contract.WorkflowStepStartResponse{}, invalid("no running run for this step")
	}
	if req.Feature != "" {
		if !slices.Contains(contract.AllWorkflowFeatures, req.Feature) || req.Feature == contract.WorkflowFeatureResume {
			return contract.WorkflowStepStartResponse{}, invalid("invalid step feature")
		}
		effective, err := s.store.WorkflowEffective(ctx, run.Room)
		if err != nil {
			return contract.WorkflowStepStartResponse{}, failure(err)
		}
		if !effective.Allows(req.Feature) {
			return contract.WorkflowStepStartResponse{}, workflowRefusal(contract.WorkflowSetting(req.Feature), string(req.Feature)+" is turned off in this room's workflows")
		}
	}
	stored, err := s.store.StartWorkflowStep(ctx, run.ID, req, s.now())
	if err != nil {
		return contract.WorkflowStepStartResponse{}, failure(err)
	}
	if stored.State == "" {
		s.publishStep(ctx, run, req.Key)
	}
	return stored, nil
}

func (s *Service) WorkflowStepEnd(ctx context.Context, caller contract.Principal, req contract.WorkflowStepEndRequest) (contract.WorkflowStepEndResponse, *contract.Error) {
	run, problem := s.callerWorkflow(ctx, caller)
	if problem != nil {
		return contract.WorkflowStepEndResponse{}, problem
	}
	if req.State != contract.WorkflowStepDone && req.State != contract.WorkflowStepFailed {
		return contract.WorkflowStepEndResponse{}, invalid("invalid step state")
	}
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	if err := s.store.EndWorkflowStep(ctx, run.ID, req, s.now()); err != nil {
		return contract.WorkflowStepEndResponse{}, failure(err)
	}
	s.publishStep(ctx, run, req.Key)
	return contract.WorkflowStepEndResponse{}, nil
}

func (s *Service) WorkflowStepTranscript(ctx context.Context, caller contract.Principal, req contract.WorkflowStepTranscriptRequest) (contract.WorkflowStepTranscriptResponse, *contract.Error) {
	run, problem := s.callerWorkflow(ctx, caller)
	if problem != nil {
		return contract.WorkflowStepTranscriptResponse{}, problem
	}
	if !filepath.IsLocal(req.Transcript) {
		return contract.WorkflowStepTranscriptResponse{}, invalid("transcript path must be local")
	}
	s.transcriptMu.Lock()
	defer s.transcriptMu.Unlock()
	if err := s.store.SetWorkflowStepTranscript(ctx, run.ID, req.Key, req.Transcript); err != nil {
		return contract.WorkflowStepTranscriptResponse{}, failure(err)
	}
	// Registration can race ahead of or behind the first transcript sync.
	ack, err := s.store.TranscriptOffset(ctx, run.Session, req.Transcript)
	if err != nil {
		return contract.WorkflowStepTranscriptResponse{}, failure(err)
	}
	if ack > 0 {
		file, err := os.Open(filepath.Join(s.layout.Transcripts(run.Room, run.Session), req.Transcript))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return contract.WorkflowStepTranscriptResponse{}, failure(err)
		}
		if file != nil {
			err = s.syncWorkflowProgress(ctx, run.Session, req.Transcript, file, ack)
			_ = file.Close()
			if err != nil {
				return contract.WorkflowStepTranscriptResponse{}, failure(err)
			}
		}
	}
	s.publishStep(ctx, run, req.Key)
	return contract.WorkflowStepTranscriptResponse{}, nil
}

// WorkflowSetStatus keeps a script's status() line on its run and tells open pages. An empty line clears it, so the page
// counts the steps again.
func (s *Service) WorkflowSetStatus(ctx context.Context, caller contract.Principal, req contract.WorkflowSetStatusRequest) (contract.WorkflowSetStatusResponse, *contract.Error) {
	run, problem := s.callerWorkflow(ctx, caller)
	if problem != nil {
		return contract.WorkflowSetStatusResponse{}, problem
	}
	if run.State != contract.WorkflowRunning {
		return contract.WorkflowSetStatusResponse{}, invalid("no running run for this line")
	}
	text := statusLine(req.Text)
	if err := s.store.SetWorkflowStatus(ctx, run.ID, text, s.now()); err != nil {
		return contract.WorkflowSetStatusResponse{}, failure(err)
	}
	event, err := s.event(run.Room, contract.Principal{Kind: contract.PrincipalEngine}, contract.WorkflowStatusChanged{Run: run.ID, Session: run.Session, Status: harness.Mask(text)})
	if err != nil {
		log.Printf("workflow %s status: %v", run.ID, err)
		return contract.WorkflowSetStatusResponse{}, nil
	}
	s.live.Publish(run.Room, event, false)
	return contract.WorkflowSetStatusResponse{}, nil
}

// publishStep tells open run pages about a step, and the Runs list about the run's counts. The journal already holds it, so a
// failure here costs a page one update.
func (s *Service) publishStep(ctx context.Context, run store.WorkflowRun, key string) {
	step, err := s.store.WorkflowStep(ctx, run.ID, key)
	if err != nil {
		log.Printf("workflow %s step %s: %v", run.ID, key, err)
		return
	}
	steps, running, failed, err := s.store.WorkflowCounts(ctx, run.ID)
	if err != nil {
		log.Printf("workflow %s step %s: %v", run.ID, key, err)
		return
	}
	maskStep(&step)
	event, err := s.event(run.Room, contract.Principal{Kind: contract.PrincipalEngine}, contract.WorkflowStepChanged{Run: run.ID, Session: run.Session, Step: step, Steps: steps, Running: running, Failed: failed})
	if err != nil {
		log.Printf("workflow %s step %s: %v", run.ID, key, err)
		return
	}
	s.live.Publish(run.Room, event, false)
}

// boxWorkflow is what a hello tells a crew's box.
func (s *Service) boxWorkflow(ctx context.Context, run store.WorkflowRun, memory int64) (*contract.BoxWorkflow, error) {
	profiles, models := s.workflowProfiles(run.Profiles)
	return s.boxWorkflowWithProfiles(ctx, run, memory, profiles, models)
}

// boxWorkflowWithProfiles reuses the profiles read for a reload. The room's workflow settings
// narrow its workers and set its default timeout.
func (s *Service) boxWorkflowWithProfiles(ctx context.Context, run store.WorkflowRun, memory int64, profiles []contract.WorkflowProfile, models []contract.TextOnlyModel) (*contract.BoxWorkflow, error) {
	effective, err := s.store.WorkflowEffective(ctx, run.Room)
	if err != nil {
		return nil, err
	}
	workers := int(max(memory/workerMemory, 1))
	if effective.MaxWorkers > 0 {
		workers = min(workers, effective.MaxWorkers)
	}
	return &contract.BoxWorkflow{Subscription: run.Subscription, Run: run.ID, Name: run.Name, Script: run.Script, Version: run.Version, Paused: run.Paused, PausedSteps: run.PausedSteps, ReleasedSteps: run.ReleasedSteps, Args: run.Args, Workers: workers, Timeout: effective.Timeout, Profiles: profiles, TextOnlyModels: models}, nil
}

// workflowProfiles reads worker choices, caps and model definitions from one revision. Keep the declared
// order even if a profile was removed, so a bare agent() call does not silently switch defaults.
func (s *Service) workflowProfiles(names []contract.ProfileName) ([]contract.WorkflowProfile, []contract.TextOnlyModel) {
	profiles := make([]contract.WorkflowProfile, 0, len(names))
	if config, ok := s.profiles.(*ProfileConfig); ok {
		config.mu.RLock()
		// An edit replaces these values instead of modifying them in place.
		entries, models := config.entries, config.textOnly
		config.mu.RUnlock()
		for _, name := range names {
			if p, ok := entries[name]; ok {
				model := p.modelChoice()
				profiles = append(profiles, contract.WorkflowProfile{Name: name, Model: model, ModelInstructions: prompt.ModelInstructions(model), CompactTokens: p.CompactTokens, MaxConcurrent: p.MaxConcurrent})
			} else {
				profiles = append(profiles, contract.WorkflowProfile{Name: name, Unavailable: true})
			}
		}
		return profiles, slices.Clone(models)
	}
	// Read-only resolvers have no edits to serialize.
	for _, name := range names {
		profile, err := s.workflowProfile(name)
		if err != nil {
			profile = contract.WorkflowProfile{Name: name, Unavailable: true}
		}
		profiles = append(profiles, profile)
	}
	return profiles, s.profiles.TextOnlyModels()
}

// workflowProfile is a profile as an agent in a box needs it: its model, compaction trigger and concurrency limit.
func (s *Service) workflowProfile(name contract.ProfileName) (contract.WorkflowProfile, error) {
	model, _, err := s.profiles.Model(name)
	if err != nil {
		return contract.WorkflowProfile{}, err
	}
	profile := contract.WorkflowProfile{Name: name, Model: model, ModelInstructions: prompt.ModelInstructions(model), CompactTokens: s.profiles.CompactionTokens(name)}
	for _, summary := range s.profiles.List() {
		if summary.Name == name {
			profile.MaxConcurrent = summary.MaxConcurrent
		}
	}
	return profile, nil
}

// workflowSummary closes a run's journal, failing what its script left running, and totals it.
func (s *Service) workflowSummary(ctx context.Context, run store.WorkflowRun, state contract.WorkflowState) (contract.WorkflowEnded, error) {
	if err := s.store.AbandonWorkflowSteps(ctx, run.ID, s.now()); err != nil {
		return contract.WorkflowEnded{}, err
	}
	summary, err := s.store.WorkflowSummary(ctx, run.ID)
	summary.Session, summary.Name, summary.State = run.Session, run.Name, state
	summary.Usage = summary.Usage.Plus(run.Served.Usage)
	return summary, err
}

// workflowOutput fills a crew's turn from its journal. The result stays as the script gave it, and the reply also names what
// failed, because the run's end is how the caller hears of it.
func (s *Service) workflowOutput(ctx context.Context, run store.WorkflowRun, req *contract.TurnOutputRequest) (contract.WorkflowEnded, error) {
	state := contract.WorkflowDone
	switch req.Outcome {
	case contract.TurnFailed:
		state = contract.WorkflowFailed
	case contract.TurnStopped:
		state = contract.WorkflowStopped
	}
	summary, err := s.workflowSummary(ctx, run, state)
	if err != nil {
		return summary, err
	}
	summary.Usage.Model = req.Model
	req.Usage = summary.Usage
	if req.Cause == contract.CauseNotStarted {
		req.Cause = "" // A stop before the script began still ends the run, so its input has no later turn to wait for.
	}
	// Null and the empty string are the script's empty returns. Manual runs still report them.
	if run.Subscription != "" && state == contract.WorkflowDone && (req.Final == "" && len(req.Data) == 0 || string(req.Data) == "null") {
		req.Final, req.Data = "", ""
		return summary, nil
	}
	if state == contract.WorkflowDone && len(req.Data) > 0 {
		data, files, index, err := s.preparePostData(ctx, run.Room, req.Data, nil)
		if err != nil {
			return summary, err
		}
		req.Data, req.Attachments, req.DataAttachment = data, files, index
		req.Final = "Workflow " + run.Name + " finished."
	}
	if state != contract.WorkflowDone {
		req.Data, req.Attachments, req.DataAttachment = "", nil, nil
	}
	failed := ""
	if summary.Failed > 0 {
		failed = fmt.Sprintf("\n\nFailed steps (%d): %s", summary.Failed, strings.Join(summary.FailedSteps, ", "))
	}
	switch {
	case state == contract.WorkflowFailed:
		req.Error = "workflow " + run.Name + ": " + req.Error + failed
	case state == contract.WorkflowStopped:
		req.Final = "Workflow " + run.Name + " stopped." + failed
	case req.Final == "":
		req.Final = "Workflow " + run.Name + " finished." + failed
	default:
		req.Final += failed
	}
	return summary, nil
}

// endsWorkflow says a turn ended the crew's run. A box that could not set up is a failed session like any other:
// session.failed tells the parent, and the run waits for a restart.
func endsWorkflow(req contract.TurnOutputRequest) bool {
	return req.Cause == "" || req.Cause == contract.CauseWorkflowFailed || req.Cause == contract.CauseNotStarted
}

// stopWorkflows ends the runs of sessions that are closing for any other reason, so no run stays running with no box.
func (s *Service) stopWorkflows(ctx context.Context, sessions []contract.SessionID) error {
	for _, id := range sessions {
		run, err := s.store.SessionWorkflow(ctx, id)
		if errors.Is(err, store.ErrNotFound) || err == nil && run.State != contract.WorkflowRunning {
			continue
		}
		if err != nil {
			return err
		}
		summary, err := s.workflowSummary(ctx, run, contract.WorkflowStopped)
		if err != nil {
			return err
		}
		event, err := s.event(run.Room, contract.Principal{Kind: contract.PrincipalEngine}, summary)
		if err != nil {
			return err
		}
		if err := s.store.EndWorkflow(ctx, run.ID, contract.WorkflowStopped, "", event); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) WorkflowSteer(ctx context.Context, caller contract.Principal, req contract.WorkflowSteerRequest) (contract.WorkflowSteerResponse, *contract.Error) {
	run, problem := s.managedWorkflow(ctx, caller, req.Run)
	if problem != nil {
		return contract.WorkflowSteerResponse{}, problem
	}
	if strings.TrimSpace(req.Text) == "" {
		return contract.WorkflowSteerResponse{}, invalid("text is required")
	}
	key, problem := s.runningWorker(ctx, run, req.Step)
	if problem != nil {
		return contract.WorkflowSteerResponse{}, problem
	}
	return s.Post(ctx, caller, contract.PostRequest{Room: run.Room, Mentions: []string{string(run.Session)}, Text: req.Text, WorkflowStep: key})
}

func (s *Service) WorkflowPause(ctx context.Context, caller contract.Principal, req contract.WorkflowPauseRequest) (contract.WorkflowPauseResponse, *contract.Error) {
	return s.workflowPause(ctx, caller, req.Run, req.Step, true)
}
func (s *Service) WorkflowUnpause(ctx context.Context, caller contract.Principal, req contract.WorkflowUnpauseRequest) (contract.WorkflowUnpauseResponse, *contract.Error) {
	return s.workflowPause(ctx, caller, req.Run, req.Step, false)
}
func (s *Service) workflowPause(ctx context.Context, caller contract.Principal, id contract.WorkflowRunID, step string, paused bool) (contract.WorkflowPauseResponse, *contract.Error) {
	run, problem := s.managedWorkflow(ctx, caller, id)
	if problem != nil {
		return contract.WorkflowPauseResponse{}, problem
	}
	if step != "" {
		step, problem = s.runningWorker(ctx, run, step)
		if problem != nil {
			return contract.WorkflowPauseResponse{}, problem
		}
	}
	if err := s.store.PauseWorkflow(ctx, run.ID, paused, step); errors.Is(err, store.ErrWorkflowEnded) {
		return contract.WorkflowPauseResponse{}, invalid("that run has ended")
	} else if err != nil {
		return contract.WorkflowPauseResponse{}, failure(err)
	}
	if step == "" {
		run.Paused = paused
	}
	event, err := s.event(run.Room, caller, contract.WorkflowPauseChanged{Run: run.ID, Session: run.Session, Paused: run.Paused, Step: step})
	if err != nil {
		log.Printf("workflow %s pause: %v", run.ID, err)
	} else {
		s.live.Publish(run.Room, event, false)
	}
	updated, err := s.store.WorkflowRun(ctx, run.ID)
	if err != nil {
		return contract.WorkflowPauseResponse{}, failure(err)
	}
	return contract.WorkflowPauseResponse{Paused: updated.Paused, PausedSteps: updated.PausedSteps, ReleasedSteps: updated.ReleasedSteps}, nil
}

// managedWorkflow applies the same authority boundary to reload, steering and pause.
func (s *Service) managedWorkflow(ctx context.Context, caller contract.Principal, id contract.WorkflowRunID) (store.WorkflowRun, *contract.Error) {
	run, err := s.store.WorkflowRun(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		var room contract.RoomID
		if caller.Kind == contract.PrincipalSession {
			self, problem := s.callerSession(ctx, caller)
			if problem != nil {
				return run, problem
			}
			room = self.Room
		}
		run, err = s.store.WorkflowRunNamed(ctx, room, string(id))
		if errors.Is(err, store.ErrNotFound) {
			return run, &contract.Error{Code: contract.ErrNotFound, Message: "no workflow run " + string(id) + " in this room; workflow list shows run IDs and session names"}
		}
	}
	if err != nil {
		return run, failure(err)
	}
	if problem := s.roomAccess(ctx, caller, run.Room); problem != nil {
		return run, problem
	}
	// An ended run's session may have closed, which no one manages, so say it ended before checking who asks.
	if run.State != contract.WorkflowRunning {
		return run, &contract.Error{Code: contract.ErrConflict, Message: "run " + string(run.ID) + " has ended (" + string(run.State) + "); workflow status shows its result, and workflow run with resume starts a new one from it"}
	}
	tree, err := s.store.RoomTree(ctx, run.Room)
	if err != nil {
		return run, failure(err)
	}
	if !tree.CanManage(caller, run.Session) {
		return run, &contract.Error{Code: contract.ErrForbidden, Message: "only the owner, the session that started a workflow or a session above it manages it"}
	}
	return run, nil
}

// runningWorker resolves one live agent step and lists the choices on refusal.
func (s *Service) runningWorker(ctx context.Context, run store.WorkflowRun, step string) (string, *contract.Error) {
	steps, err := s.store.WorkflowSteps(ctx, run.ID)
	if err != nil {
		return "", failure(err)
	}
	var matches, labels []string
	for _, worker := range steps {
		if worker.Kind != contract.WorkflowStepAgent || worker.State != contract.WorkflowStepRunning {
			continue
		}
		labels = append(labels, worker.Name+" ("+worker.Key+")")
		if step != "" && (worker.Name == step || strings.HasPrefix(worker.Key, step)) {
			matches = append(matches, worker.Key)
		}
	}
	if len(labels) == 0 {
		return "", invalid("no worker is running in that run")
	}
	if len(matches) != 1 {
		return "", invalid("step must name one running worker; running workers: " + strings.Join(labels, ", "))
	}
	return matches[0], nil
}
