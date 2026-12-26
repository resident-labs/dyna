package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/resident-labs/dyna/engine/contextview"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/discord/policy"
	"github.com/resident-labs/dyna/engine/prompt"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/harness"
)

// requestChars keeps a question's line short enough for several in the section's budget.
const requestChars = 80

// holdsChars is the budget of dyna_holds, which contextview.HoldsLine also keeps to, so its first line always fits.
const holdsChars = 1000

// roomChars is the budget of dyna_room.
const roomChars = 400

// workflowsChars is the budget of dyna_workflows.
const workflowsChars = 1500

// rootApprovalNames name the root-approves kinds as Settings > Approvals does.
var rootApprovalNames = map[contract.RootApproval]string{
	contract.RootApprovesAddons: "global add-ons",
	contract.RootApprovesHosts:  "room host rules",
	contract.RootApprovesPools:  "node pools",
}

// ContextPrompt is explicit recovery for the main session's bash socket. The snapshot used for
// context diffs and workflow reads never includes these sections.
func (s *Service) ContextPrompt(ctx context.Context, caller contract.Principal, req contract.ContextPromptRequest) (contract.ContextPromptResponse, *contract.Error) {
	var result contract.ContextPromptResponse
	if caller.Kind != contract.PrincipalSession {
		return result, forbidden()
	}
	session, current, err := s.store.CheckSessionWorkspace(ctx, caller.Session, req.Workspace)
	if err != nil {
		return result, failure(err)
	}
	if !current || req.Turn == "" || req.Turn != session.Turn {
		return result, &contract.Error{Code: contract.ErrStale, Message: "prompt recovery needs the session's active turn and workspace"}
	}
	switch req.Section {
	case contract.ContextPreamble:
		box, err := s.store.Box(ctx, session.Box)
		if err != nil {
			return result, failure(err)
		}
		vars, problem := s.currentPrompt(ctx, session, box.Size)
		if problem != nil {
			return result, problem
		}
		// The profile can change mid-turn. Recover the harness that actually took the turn.
		vars.Harness, err = s.store.TurnHarness(ctx, session.ID, req.Turn)
		if err != nil {
			return result, failure(err)
		}
		result.Sections = []contract.ContextSection{{Key: req.Section, Text: prompt.Session(vars)}}
		// The program that is running can be older than its box or its profile's last change.
		codemode := s.codemode(session)
		if handle, ok := s.lookupSession(session.ID); ok {
			if link := handle.Runtime(); link != nil {
				codemode = link.Codemode
			}
			handle.Unlock()
		}
		if codemode {
			result.Sections[0].Text = contract.ExecPrompt(result.Sections[0].Text)
		}
	case contract.ContextSkills:
		answer, problem := s.compute(ctx, caller.Session, contract.ComputeCall{Workspace: req.Workspace, Turn: req.Turn, Context: true})
		if problem != nil {
			return result, problem
		}
		for _, section := range answer.Context {
			if section.Key == contract.ContextSkills {
				result.Sections = []contract.ContextSection{section}
				return result, nil
			}
		}
		return result, &contract.Error{Code: contract.ErrUnavailable, Message: "the workspace did not return its skills section"}
	default:
		return result, invalid("expected preamble or skills")
	}
	return result, nil
}

func (s *Service) ContextSnapshot(ctx context.Context, caller contract.Principal, req contract.ContextSnapshotRequest) (contract.ContextSnapshotResponse, *contract.Error) {
	if caller.Kind != contract.PrincipalSession {
		return contract.ContextSnapshotResponse{}, forbidden()
	}
	switch req.Section {
	case "", contract.ContextTodos, contract.ContextChildren, contract.ContextContacts, contract.ContextRequests, contract.ContextHolds, contract.ContextProfiles, contract.ContextUsage, contract.ContextRoom, contract.ContextDiscord, contract.ContextWorkflows:
	default:
		return contract.ContextSnapshotResponse{}, invalid("unknown context section")
	}
	data, err := s.store.ContextDataForSession(ctx, caller.Session)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	result := contract.ContextSnapshotResponse{Sections: []contract.ContextSection{}}
	add := func(key contract.ContextSectionKey, lines []string, maxChars, limit int) {
		if len(lines) > 0 && (req.Section == "" || req.Section == key) {
			result.Sections = append(result.Sections, contextview.Section(key, lines, maxChars, req.Section != "", limit))
		}
	}
	var lines []string
	if data.TaskLead != "" {
		lines = append(lines, fmt.Sprintf("Task %s ends at %s, including waits and all descendants. No workflow or subscription starts.", data.TaskLead, time.UnixMilli(data.TaskDeadline).UTC().Format(time.RFC3339Nano)))
		if data.TaskLead == caller.Session {
			lines = append(lines, "End it with `dyna task done` and the result for root. Ending a turn with the task unfinished and nothing that will wake you blocks it.")
		}
	}
	// Anyone on Discord could ask for what a turn there sees, so the list stays out of it.
	discord, err := s.store.DiscordTurnInputs(ctx, caller.Session)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	if len(discord) == 0 {
		for _, step := range data.Todo {
			// When it began rather than how long ago, so the section only changes when the list does.
			line := "- [" + string(step.State)
			switch step.State {
			case contract.TodoDoing:
				line += " since " + step.Since.UTC().Format("Jan 2 15:04 UTC")
			case contract.TodoWaiting:
				line += " since " + step.Since.UTC().Format("Jan 2 15:04 UTC") + " for " + step.For
			}
			lines = append(lines, line+"] "+step.Text)
		}
	}
	add(contract.ContextTodos, lines, 6000, 0)
	lines = nil
	for _, c := range data.Children {
		line := fmt.Sprintf("%s: %s, %s", c.Name, c.Profile, c.State)
		if s.startStatus != nil && (c.State == contract.BoxCreating || c.State == contract.BoxStarting) {
			if start := s.startStatus(c.Box); start != nil {
				line += ", " + start.Label(s.now())
			}
		}
		if c.Item != "" {
			line += ", " + contextview.Excerpt(c.Item, 80)
		}
		if c.Waiting != nil {
			line += ", waiting: " + c.Waiting.Label()
		} else if c.Asking {
			line += ", waiting for the owner's answer"
		}
		lines = append(lines, line)
	}
	add(contract.ContextChildren, lines, 1000, 8)
	session, err := s.store.Session(ctx, caller.Session)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	lines = []string{"you: " + string(session.Profile)}
	if parent := data.Contacts.Parent; parent != nil {
		lines = append(lines, fmt.Sprintf("parent: %s (%s)", parent.Name, parent.Profile))
	}
	// These come before the siblings, so a long list never cuts them.
	for _, sibling := range data.Contacts.Siblings {
		if sibling.Wants != "" {
			lines = append(lines, fmt.Sprintf("%s:%s wants: %s", sibling.Room, sibling.Name, sibling.Wants))
		}
	}
	var siblings []string
	rootSiblings := len(data.Contacts.Siblings) > 0 && data.Contacts.Siblings[0].Room != ""
	siblingLimit := min(20, len(data.Contacts.Siblings))
	if rootSiblings && req.Section == contract.ContextContacts {
		siblingLimit = len(data.Contacts.Siblings)
	}
	for _, sibling := range data.Contacts.Siblings[:siblingLimit] {
		name := sibling.Name
		if sibling.Room != "" {
			name = string(sibling.Room) + ":" + name
		}
		siblings = append(siblings, fmt.Sprintf("%s (%s)", name, sibling.Profile))
	}
	if more := len(data.Contacts.Siblings) - len(siblings); more > 0 {
		discover := "session list"
		if rootSiblings {
			discover = "context show dyna_contacts"
		}
		siblings = append(siblings, fmt.Sprintf("and %d more (%s)", more, discover))
	}
	if len(siblings) > 0 {
		lines = append(lines, "siblings: "+strings.Join(siblings, ", "))
	}
	// The budget fits your profile, a parent and 20 siblings even at the name and profile length limits.
	add(contract.ContextContacts, lines, 3000, 0)
	lines = nil
	for _, r := range data.Requests {
		line := fmt.Sprintf("%s: %s, waiting", r.ID, r.Kind)
		if r.Text != "" {
			line += ": " + contextview.Excerpt(r.Text, requestChars)
		}
		lines = append(lines, line)
	}
	add(contract.ContextRequests, lines, 600, 0)
	lines = nil
	budget := holdsChars / 2
	if req.Section != "" {
		budget = 0
	}
	if line := contextview.HoldsLine(data.Held, budget); line != "" {
		lines = append(lines, line)
	}
	for _, p := range data.PRs {
		lines = append(lines, fmt.Sprintf("PR %s#%d: %s", p.Repo, p.Number, contextview.PRLine(p)))
	}
	add(contract.ContextHolds, lines, holdsChars, 0)
	lines = nil
	if s.maxDepth > 0 && data.Depth >= s.maxDepth {
		lines = append(lines, "none: this session is at the room's depth limit and starts no child; do the work yourself, or ask your parent to start one")
	} else {
		var agy, vibe string
		for _, p := range s.profiles.List() {
			line := fmt.Sprintf("%s: taste %d, diagnostics %d, intelligence %d, cost %d", p.Name, p.Taste, p.Diagnostics, p.Intelligence, p.Cost)
			if p.MaxConcurrent > 0 {
				line += fmt.Sprintf("; max concurrent %d", p.MaxConcurrent)
			}
			switch p.Harness {
			case contract.HarnessAgy:
				if agy == "" {
					agy = "; harness agy unavailable: Antigravity in boxes is retired; choose a PiG profile"
					if s.agyAvailable(ctx) {
						agy = "; harness agy: isolated Antigravity; available for sessions and workflow agents"
					}
				}
				line += agy
			case contract.HarnessVibe:
				if vibe == "" {
					vibe = "; harness vibe unavailable: isolated Vibe runtime inactive; choose another profile"
					if s.vibeAvailable(ctx) {
						vibe = "; harness vibe: isolated Mistral Vibe; available for sessions and workflow agents"
					}
				}
				line += vibe
			}
			lines = append(lines, line)
		}
	}
	add(contract.ContextProfiles, lines, 1200, 0)
	if s.usage != nil {
		add(contract.ContextUsage, contextview.UsageLines(data.Accounts, s.usage.Latest(), s.now()), contextview.UsageChars, 0)
	}
	// One line per room setting that is not at its default and changes what root may do; a new setting adds its line here.
	lines = nil
	var decide []string
	for _, kind := range contract.AllRootApprovals {
		if data.Depth == 1 && !slices.Contains(data.RootApproves, kind) {
			decide = append(decide, rootApprovalNames[kind])
		}
	}
	if len(decide) > 0 {
		lines = append(lines, "Approvals the owner keeps: "+strings.Join(decide, ", "))
	}
	account, err := s.store.GitHubAccount(ctx, session.Room)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	if account.Login != "" {
		lines = append(lines, "GitHub account: "+account.Login)
	}
	browserProfile, sharedWith, err := s.store.RoomBrowser(ctx, session.Room)
	if err != nil && !errors.Is(err, store.ErrRoomNotFound) {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	if browserProfile != "" {
		lines = append(lines, formatRoomBrowserLine(browserProfile, sharedWith))
	}
	// What the room allows every session, when it is on: the GitHub writes of its githubWrites setting (spec 7.9).
	granted, err := s.GitHubWritesOf(ctx, session.Room)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	if granted.On() {
		groups := make([]string, len(granted.Groups))
		for i, group := range granted.Groups {
			groups[i] = string(group)
		}
		repos := make([]string, len(granted.Repos))
		for i, repo := range granted.Repos {
			repos[i] = string(repo)
		}
		lines = append(lines, "GitHub writes: "+strings.Join(groups, ", ")+" on "+strings.Join(repos, ", "))
	}
	if data.Wants != "" {
		lines = append(lines, "Other rooms' roots are asked to send you: "+data.Wants)
	}
	repos, err := s.store.RoomRepos(ctx, session.Room)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	var prEvents, stepBranchExpiry []string
	for _, repo := range repos {
		if repo.StepBranchExpiry {
			stepBranchExpiry = append(stepBranchExpiry, string(repo.Repo))
		}
		if repo.PREvents {
			shown := string(repo.Repo)
			if status := s.store.PRPollStatus(ctx, repo.Repo); status != "" {
				shown += " (" + status + ")"
			}
			prEvents = append(prEvents, shown)
		}
	}
	if len(prEvents) > 0 {
		lines = append(lines, "Room-wide PR events: "+strings.Join(prEvents, ", "))
	}
	if len(stepBranchExpiry) > 0 {
		lines = append(lines, "Workflow step branch expiry: "+strings.Join(stepBranchExpiry, ", "))
	}
	ciRepos, err := s.store.CIRepos(ctx)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	var runners []string
	for _, repo := range ciRepos {
		if repo.Room == session.Room {
			name := string(repo.Repo)
			if len(repo.Hosts) > 0 {
				name += " [hosts: " + strings.Join(repo.Hosts, ", ") + "]"
			}
			runners = append(runners, name)
		}
	}
	if len(runners) > 0 {
		const prefix, suffix = "Dyna CI runners: ", " (dyna-ci skill)"
		names := strings.Join(runners, ", ")
		if req.Section == "" {
			budget := roomChars - len(prefix) - len(suffix)
			if len(lines) > 0 {
				budget -= len(fmt.Sprintf("\n%d more: context show", len(lines)))
			}
			if utf8.RuneCountInString(names) > budget {
				kept := 0
				for kept < len(runners) && utf8.RuneCountInString(strings.Join(runners[:kept+1], ", ")+", …") <= budget {
					kept++
				}
				names = strings.Join(runners[:kept], ", ")
				if kept > 0 {
					names += ", "
				}
				names += "…"
			}
		}
		// Put the CI line first so even a long list of settings leaves the skill discoverable.
		lines = append([]string{prefix + names + suffix}, lines...)
	}
	add(contract.ContextRoom, lines, roomChars, 0)
	routes, err := s.store.DiscordRoutes(ctx, session.Room)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	bot, err := s.store.DiscordBot(ctx)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	tree, err := s.store.RoomTree(ctx, session.Room)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	lines = nil
	allowed := s.discordOnPath(caller.Session, routes, tree)
	if bot.ID != "" && allowed {
		for _, r := range routes {
			answering, err := s.store.Session(ctx, r.Session)
			if err != nil {
				return contract.ContextSnapshotResponse{}, failure(err)
			}
			server := r.Guild
			if g, ok := s.discordDirectory.Server(r.Guild); ok {
				server = fmt.Sprintf("%s (ID %s)", g.Name, r.Guild)
			}
			place := "server " + server
			if r.Channel != "" {
				channel := r.Channel
				if c, ok := s.discordDirectory.Channel(r.Channel); ok {
					channel = fmt.Sprintf("%s (ID %s)", c.Name, r.Channel)
				}
				place = "#" + channel + " of " + server
			}
			line := fmt.Sprintf("Discord: bot %s; %s, answered by %s", bot.Name, place, answering.Name)
			if r.Bots {
				line += fmt.Sprintf("\nBots: this channel accepts other bots' messages as outside text; one that mentions or replies to the bot starts a turn, at most %d an hour per bot, and the rest are only history", discordBotTurnsPerHour)
			}
			if r.PolicyResolved != "" {
				var p policy.Policy
				if json.Unmarshal([]byte(r.PolicyResolved), &p) == nil && p.On() {
					line += "\nPolicy: on; the answering session is capped (discord policy)"
				}
			}
			if r.Channel == "" {
				// The live list, so a session knows a channel another session made. Categories, voice and threads are left out.
				var channels []string
				for _, c := range s.discordDirectory.Channels() {
					if c.Guild == r.Guild && (c.Type == 0 || c.Type == 5 || c.Type == 15) {
						channels = append(channels, fmt.Sprintf("#%s (%s)", c.Name, c.ID))
					}
				}
				if len(channels) > 50 {
					channels = append(channels[:50], "more: GET /guilds/"+r.Guild+"/channels")
				}
				line += "\nChannels: " + strings.Join(channels, ", ")
			}
			if answersRoute(tree, caller.Session, r) && r.Instructions != "" {
				line += "\nYour standing instructions, from the owner or root:\n" + r.Instructions
			}
			lines = append(lines, line)
		}
	}
	add(contract.ContextDiscord, lines, 20000, 0)
	// The session's live workflow runs, and for root the inboxes whose items wait with no run to take them.
	runs, err := s.store.Workflow2List(ctx, session.Room, session.ID)
	if err != nil {
		return contract.ContextSnapshotResponse{}, failure(err)
	}
	lines = nil
	for _, run := range runs {
		if !run.State.Live() {
			break // live runs come first
		}
		line := fmt.Sprintf("%s %s: %s; nodes %d running, %d done, %d failed", run.Run, run.Name, run.State, run.Running+run.Queued, run.Done, run.Failed)
		if run.Inbox {
			line += fmt.Sprintf("; inbox %d waiting", run.Waiting)
		}
		if run.Status != "" {
			line += "; status: " + contextview.Excerpt(harness.Mask(run.Status), 120)
		}
		lines = append(lines, line)
	}
	if session.Root {
		inboxes, err := s.store.InboxesWithNoRun(ctx, session.Room)
		if err != nil {
			return contract.ContextSnapshotResponse{}, failure(err)
		}
		for _, inbox := range inboxes {
			lines = append(lines, fmt.Sprintf("inbox %s: %d waiting, no run", inbox.Name, inbox.Waiting))
		}
	}
	add(contract.ContextWorkflows, lines, workflowsChars, 0)
	return result, nil
}
