package main

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// Workflow runs for the web's strip, graph and drawer, kept in memory since a run lives in its owner's box and the dev engine runs none: a finished
// fan-out and fan-in of about 150 nodes like Ari's reference, a running run with queued, running and failed nodes that moves by
// itself, a persistent inbox run with items (Send adds one, which the run then handles), a failed run and one that ended days
// ago. Their events go out on the room's stream through Events and CombinedEvents.

type devRuns struct {
	mu      sync.Mutex
	runs    map[contract.WorkflowRunID]*devRun
	order   []contract.WorkflowRunID
	subs    map[chan contract.Event]contract.RoomID
	next    int
	started bool
}

type devRun struct {
	run    contract.Workflow2Run
	nodes  []contract.Workflow2Node
	detail map[string]contract.Workflow2NodeResponse
	items  []contract.Workflow2Item // newest first
}

var fixtureRuns = &devRuns{runs: map[contract.WorkflowRunID]*devRun{}, subs: map[chan contract.Event]contract.RoomID{}}

func (r *devRun) count() {
	r.run.Queued, r.run.Running, r.run.Done, r.run.Failed = 0, 0, 0, 0
	for _, n := range r.nodes {
		switch n.State {
		case contract.Workflow2NodeQueued:
			r.run.Queued++
		case contract.Workflow2NodeRunning:
			r.run.Running++
		case contract.Workflow2NodeDone:
			r.run.Done++
		case contract.Workflow2NodeFailed:
			r.run.Failed++
		}
	}
	r.run.Waiting = 0
	for _, item := range r.items {
		if item.State == contract.Workflow2ItemWaiting || item.State == contract.Workflow2ItemTaken {
			r.run.Waiting++
		}
	}
}

// node adds a node row. took > 0 ends it that long after it started; a zero took leaves it running, or queued when queued.
type devNode struct {
	label, phase, lane, profile, name string
	kind                              contract.Workflow2NodeKind
	state                             contract.Workflow2NodeState
	took                              time.Duration
	reason, result, detail, rawText   string
	item                              contract.WorkflowItemID
	branch, commit                    string
}

func (r *devRun) add(at time.Time, n devNode) *contract.Workflow2Node {
	seq := len(r.nodes) + 1
	key := fmt.Sprintf("n%03d", seq)
	if n.kind == "" {
		n.kind = contract.Workflow2Agent
	}
	if n.state == "" {
		n.state = contract.Workflow2NodeDone
	}
	row := contract.Workflow2Node{Run: r.run.Run, Key: key, Seq: seq, Kind: n.kind, Label: n.label, Phase: n.phase, Lane: n.lane, Item: n.item, Name: n.name,
		Profile: contract.ProfileName(n.profile), State: n.state, Reason: n.reason, Branch: n.branch, Commit: n.commit}
	if n.state != contract.Workflow2NodeQueued {
		row.Started = at
	}
	if n.kind == contract.Workflow2Agent && n.state != contract.Workflow2NodeQueued {
		row.Agent = contract.AgentID(fmt.Sprintf("fxw_%s_%s", r.run.Run, key))
		sum := int(crc32.ChecksumIEEE([]byte(n.label)))
		row.ToolCalls = 3 + sum%28
		row.Usage = contract.Usage{InputTokens: int64(20 + sum%40), OutputTokens: int64(800 + sum%4000), CacheReadTokens: int64(18000 + sum%90000), CacheWriteTokens: int64(1200 + sum%8000)}
	}
	if n.took > 0 {
		row.Ended = at.Add(n.took)
	}
	if n.detail == "" {
		if n.kind == contract.Workflow2Exec {
			n.detail = n.label
		} else {
			n.detail = "You are one agent of the workflow " + r.run.Name + ". " + n.label + ".\n\nWork in the owner's tree; commit what you change, and say in a few lines what you did and what is left."
		}
	}
	if n.result == "" && n.state == contract.Workflow2NodeDone {
		if n.kind == contract.Workflow2Exec {
			n.result = `{"code":0,"stdout":"","stderr":"","durationMs":` + fmt.Sprint(n.took.Milliseconds()) + `}`
		} else {
			text, _ := json.Marshal(fmt.Sprintf("**%s**: done. Changed 3 files, and the focused tests pass.", n.label))
			n.result = string(text)
		}
	}
	r.nodes = append(r.nodes, row)
	r.detail[key] = contract.Workflow2NodeResponse{Detail: n.detail, Result: n.result, RawText: n.rawText}
	return &r.nodes[len(r.nodes)-1]
}

func (d *devRuns) create(room contract.RoomID, session contract.SessionID, name, description string, profiles []contract.ProfileName, inbox bool, started time.Time) *devRun {
	d.next++
	id := contract.WorkflowRunID(fmt.Sprintf("wf_dev%02d", d.next))
	r := &devRun{run: contract.Workflow2Run{Run: id, Room: room, Session: session, Name: name, Description: description, Profiles: profiles, Inbox: inbox, Version: 1,
		State: contract.Workflow2Running, Started: started}, detail: map[string]contract.Workflow2NodeResponse{}}
	d.runs[id] = r
	d.order = append(d.order, id)
	return r
}

func (r *devRun) end(state contract.Workflow2State, result string) {
	r.run.State, r.run.Result = state, result
	for _, n := range r.nodes {
		if n.Ended.After(r.run.Ended) {
			r.run.Ended = n.Ended
		}
	}
	if r.run.Ended.IsZero() {
		r.run.Ended = r.run.Started.Add(time.Minute)
	}
	r.usage()
}

func (r *devRun) usage() {
	r.run.Usage = contract.Usage{}
	for _, n := range r.nodes {
		r.run.Usage.InputTokens += n.Usage.InputTokens
		r.run.Usage.OutputTokens += n.Usage.OutputTokens
		r.run.Usage.CacheReadTokens += n.Usage.CacheReadTokens
		r.run.Usage.CacheWriteTokens += n.Usage.CacheWriteTokens
	}
}

// seedRuns builds the runs. root owns the big finished run and the failed one; lead owns the running one; review owns the
// inbox run.
func seedRuns(ctx context.Context, room contract.RoomID, root, lead, reviewer contract.SessionID) {
	d := fixtureRuns
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()

	// A port in waves, like the reference: serial steps, review fan-outs of four, a 40-wide fan-out and its fan-in, two leads
	// that fan out again, then proofs and final reviews.
	port := d.create(room, root, "engine-port", "Port the engine to the new runtime in waves, reviewing each wave before the next", []contract.ProfileName{"opus", "sonnet"}, false, now.Add(-3*time.Hour))
	at := port.run.Started
	step := func(n devNode) *contract.Workflow2Node {
		row := port.add(at, n)
		at = at.Add(70 * time.Second)
		return row
	}
	areas := []string{"spine", "practices", "sync perf", "persistence"}
	reviews := func(phase, wave string) {
		for i, area := range areas {
			port.add(at, devNode{label: fmt.Sprintf("%s Review area %d (%s)", wave, i+1, area), phase: phase, lane: "area-" + fmt.Sprint(i+1), profile: "sonnet", took: time.Duration(4+i) * time.Minute})
		}
		at = at.Add(6 * time.Minute)
	}
	step(devNode{label: "git merge --no-ff base/433c", phase: "W1 Base", kind: contract.Workflow2Exec, took: 3 * time.Second})
	for i, area := range []string{"engine", "render", "audio", "net", "save", "mods", "ai", "ui"} {
		port.add(at, devNode{label: "W1 Survey " + area, phase: "W1 Survey", profile: "sonnet", took: time.Duration(3+i%4) * time.Minute})
	}
	at = at.Add(7 * time.Minute)
	step(devNode{label: "W1 Frozen contracts", phase: "W1 Contracts", profile: "opus", took: 9 * time.Minute})
	step(devNode{label: "W2 Stages A-C and W2-R1", phase: "W2 Stages", profile: "opus", took: 14 * time.Minute})
	step(devNode{label: "W2-R4 Lean compile", phase: "W2 Compile", kind: contract.Workflow2Exec, took: 4 * time.Minute})
	reviews("W2 Review", "W2-R4")
	step(devNode{label: "W3 Generate joint manifest", phase: "W3 Manifest", profile: "opus", took: 6 * time.Minute})
	step(devNode{label: "W3 (a) Serial mechanics", phase: "W3 Serial", profile: "opus", took: 11 * time.Minute})
	shards := []string{"Components", "SyncedEffects", "SCHED: Unified bus", "RidingGraph, Kinematics", "Cross-dim Transfer", "Transactions", "Save routes", "Tracker + Recorder", "Live TeamsView", "Mob families", "Non-mob families",
		"Client mappings", "Client renderers", "SPAWN: Natural spawns", "LOOT: K-PI caller", "Lendable, Racks", "K12 vocab", "K12 server", "K12 client", "LOOT Tests Shard 1", "LOOT Tests Shard 2", "LOOT Tests Shard 3", "LOOT Tests Shard 4"}
	for i := range 72 {
		label := fmt.Sprintf("W3 (o) Lead %d/49: cut compile errors", i-22)
		if i < len(shards) {
			label = "W3-" + string(rune('a'+i%26)) + ": " + shards[i]
		}
		n := devNode{label: label, phase: "W3 Fan-out", lane: fmt.Sprintf("w3-%02d", i), profile: []string{"sonnet", "opus"}[i%3/2], took: time.Duration(6+i%17) * time.Minute}
		if i == 9 {
			n.branch, n.commit = "engine-port-w3-mobs", "8f2a4c19be03d7716a0e9b5f2c4d18a7e6b3c901"
		}
		port.add(at, n)
	}
	at = at.Add(24 * time.Minute)
	step(devNode{label: "W3 Integration wire-up", phase: "W3 Integrate", profile: "opus", took: 12 * time.Minute})
	reviews("W3 Review", "W3")
	step(devNode{label: "W4 Generate MANIFEST", phase: "W4 Manifest", profile: "opus", took: 5 * time.Minute})
	step(devNode{label: "W4 P4.0 (serial): Registries", phase: "W4 Serial", profile: "opus", took: 16 * time.Minute})
	port.add(at, devNode{label: "W4 (Lead): Family systems", phase: "W4 Leads", lane: "family", profile: "opus", took: 8 * time.Minute})
	port.add(at, devNode{label: "W4 (Lead): Remaining core", phase: "W4 Leads", lane: "core", profile: "opus", took: 9 * time.Minute})
	at = at.Add(10 * time.Minute)
	parts := []string{"FamilyCodecs", "R-E perf", "perf: NS/NB rewrite", "P4.1 Dragon and End", "P4.2 Mob look and AI", "P4.3 Damage and gear", "P4.4 Environment", "P4.5 Player motion", "P4.6 Interactions",
		"P4.7 Vehicles", "P4.8 Commands, help", "P4.9 Spawn passes", "P4.10 Leads", "P4.11 Loot tables", "P4.12 Weather", "P4.13 Redstone",
		"P4.14 Villages", "P4.15 Trading", "P4.16 Enchanting", "P4.17 Brewing", "P4.18 Maps", "P4.19 Structures", "P4.20 Biomes", "P4.21 Fluids"}
	for i, part := range parts {
		port.add(at, devNode{label: "W4 " + part, phase: "W4 Parts", lane: []string{"family", "core"}[i%2], profile: "sonnet", took: time.Duration(5+i%9) * time.Minute})
	}
	at = at.Add(14 * time.Minute)
	port.add(at, devNode{label: "W4-C Part 2: client shaders", phase: "W4 Client", lane: "client-a", profile: "sonnet", took: 7 * time.Minute})
	port.add(at, devNode{label: "W4 P4.10-P4.15 (Lead)", phase: "W4 Client", lane: "client-b", profile: "opus", took: 9 * time.Minute})
	at = at.Add(10 * time.Minute)
	step(devNode{label: "W4 Integration wire-up", phase: "W4 Integrate", profile: "opus", took: 11 * time.Minute})
	reviews("W4 Review", "W4")
	for i, check := range []string{"Mod API changes", "Modding migration guide", "Practices ratchet"} {
		port.add(at, devNode{label: "W5 " + check, phase: "W5 Checks", lane: "check-" + fmt.Sprint(i), profile: "sonnet", took: time.Duration(4+i) * time.Minute})
	}
	at = at.Add(6 * time.Minute)
	step(devNode{label: "cargo build --release && cargo clippy", phase: "W5 Build", kind: contract.Workflow2Exec, took: 6 * time.Minute})
	for i, proof := range []string{"Proof: UnitUtility", "Proof: Parity run", "Proof: Paired perf", "Proof: Save round-trip", "Proof: Mod load", "Proof: Soak test"} {
		port.add(at, devNode{label: "W5 " + proof, phase: "W5 Proofs", lane: "proof-" + fmt.Sprint(i), profile: "opus", took: time.Duration(8+i*3) * time.Minute})
	}
	at = at.Add(15 * time.Minute)
	for i, area := range append(areas, "client", "server", "tooling", "docs") {
		port.add(at, devNode{label: fmt.Sprintf("W5 Final Review area %d (%s)", i+1, area), phase: "W5 Final", lane: "area-" + fmt.Sprint(i+1), profile: "opus", took: time.Duration(5+i) * time.Minute})
	}
	at = at.Add(9 * time.Minute)
	step(devNode{label: "W5 Open single branch PR", phase: "W5 PR", profile: "sonnet", took: 3 * time.Minute, branch: "engine-port", commit: "c41be2d08a9f3e5d7b61a0f9e4c2d3b8a7f60e15"})
	port.end(contract.Workflow2Done, `"## Engine port: done\n\nAll five waves landed on `+"`engine-port`"+` and the PR is open.\n\n- **`+fmt.Sprint(len(port.nodes))+` nodes**, none failed\n- Parity run matches the old engine on 12 of 12 scenes\n- Paired perf: frame time **-18%** at p50, **-11%** at p99\n\nLeft for a human: the migration guide's section on custom mob AI reads thin."`)

	// A failed run, with the script's error.
	nightly := d.create(room, root, "nightly-build", "Build and test, then tag the release", []contract.ProfileName{"sonnet"}, false, now.Add(-70*time.Minute))
	nightly.add(nightly.run.Started, devNode{label: "npm ci", phase: "Prepare", kind: contract.Workflow2Exec, took: 41 * time.Second})
	nightly.add(nightly.run.Started.Add(42*time.Second), devNode{label: "Write the release notes from the merged PRs", phase: "Prepare", profile: "sonnet", took: 3 * time.Minute})
	nightly.add(nightly.run.Started.Add(4*time.Minute), devNode{label: "npm test", phase: "Check", kind: contract.Workflow2Exec, state: contract.Workflow2NodeFailed, took: 73 * time.Second,
		reason: "exit code 1: 2 tests failed", result: `{"code":1,"stdout":"PASS 412 tests\nFAIL sync client retries after a 503\nFAIL banner keeps its height on resize","stderr":"FAIL test/sync-client.test.ts > retries after a 503\nAssertionError: expected 1 call, got 3\n    at test/sync-client.test.ts:61:5","durationMs":73000}`})
	nightly.end(contract.Workflow2Failed, "Error: exec failed: npm test: exit code 1: 2 tests failed\n    at script:14:3")

	// One that ended days ago, behind "more".
	old := d.create(room, root, "dependency-audit", "Check every dependency for advisories", []contract.ProfileName{"sonnet"}, false, now.Add(-74*time.Hour))
	for i, dep := range []string{"svelte", "vite", "marked", "dompurify"} {
		old.add(old.run.Started.Add(time.Duration(i)*time.Second), devNode{label: "Audit " + dep, phase: "Audit", profile: "sonnet", took: time.Duration(2+i) * time.Minute})
	}
	old.end(contract.Workflow2Done, `{"advisories":0,"checked":4}`)

	// The running run, which advanceRuns moves.
	docs := d.create(room, lead, "docs-sweep", "Review every docs page against the code and fix what is stale", []contract.ProfileName{"sonnet", "opus"}, false, now.Add(-9*time.Minute))
	docs.run.Status = "Reviewing 24 pages · 2 need a second look"
	start := docs.run.Started
	docs.add(start, devNode{label: "git fetch origin && git log -1 --format=%h", phase: "Survey", kind: contract.Workflow2Exec, took: 900 * time.Millisecond, result: `{"code":0,"stdout":"daa14cb\n","stderr":"","durationMs":900}`})
	docs.add(start.Add(time.Second), devNode{label: "List the docs pages and the code each one describes", phase: "Survey", profile: "opus", took: 2 * time.Minute})
	pages := []string{"getting-started", "install", "configuration", "rooms", "sessions", "workflows", "subscriptions", "hosts", "pools", "images", "accounts", "profiles", "sharing", "devices", "voice", "computer",
		"terminal", "files", "goals", "questions", "approvals", "discord", "api-reference-with-a-very-long-page-name-that-has-to-truncate", "faq"}
	for i, page := range pages {
		n := devNode{label: "Review docs/" + page + ".md", phase: "Review", lane: page, profile: []string{"sonnet", "sonnet", "opus"}[i%3]}
		switch {
		case i < 8:
			n.took = time.Duration(2+i%4) * time.Minute
		case i == 8 || i == 15:
			n.state, n.took, n.reason = contract.Workflow2NodeFailed, 3*time.Minute, "no reply matched the schema in 3 attempts: missing required property \"stale\""
			n.rawText = "I checked the page against the code. The flags section lists --pool and --gpu, which no longer exist."
		case i < 14:
			n.state = contract.Workflow2NodeRunning
		default:
			n.state = contract.Workflow2NodeQueued
		}
		docs.add(start.Add(2*time.Minute+time.Duration(i)*10*time.Second), n)
	}
	for i := range 4 {
		docs.add(start.Add(6*time.Minute+time.Duration(i)*20*time.Second), devNode{label: "Fix docs/" + pages[i] + ".md", phase: "Fix", lane: pages[i], profile: "sonnet", state: contract.Workflow2NodeRunning,
			detail: "Fix what the review of docs/" + pages[i] + ".md found. Work in a worktree and commit."})
	}
	docs.usage()

	// The inbox run: one remembering reviewer per PR.
	inbox := d.create(room, reviewer, "pr-review", "Review each PR head as it changes", []contract.ProfileName{"sonnet"}, true, now.Add(-26*time.Hour))
	// 36 items, so the graph shows the newest 30 and offers the rest behind Show earlier.
	prs := make([]string, 36)
	for i := range prs {
		prs[i] = fmt.Sprintf("acme/%s#%d", []string{"site", "api", "site", "docs"}[i%4], 40+i*2)
	}
	taken := len(prs) - 3
	for i, pr := range prs {
		created := now.Add(-time.Duration(len(prs)-i) * 40 * time.Minute)
		id := contract.WorkflowItemID(fmt.Sprintf("wi_dev%02d", i))
		item := contract.Workflow2Item{ID: id, Name: "pr-review", Key: pr, From: contract.Principal{Kind: contract.PrincipalEngine}, Subscription: "sub_pr", Text: pr + " was pushed", State: contract.Workflow2ItemDone, Run: inbox.run.Run, Created: created, Ended: created.Add(6 * time.Minute)}
		review := devNode{label: "Review " + pr, phase: "Review", lane: pr, name: pr, profile: "sonnet", item: id, took: time.Duration(3+i%5) * time.Minute}
		switch {
		case i%11 == 6:
			item.State, item.Stage, item.Reason = contract.Workflow2ItemFailed, "Review", "the agent's turn failed: the provider returned 529 three times"
			review.state, review.reason = contract.Workflow2NodeFailed, item.Reason
		case i == taken:
			item.State, item.Ended = contract.Workflow2ItemTaken, time.Time{}
			review.state, review.took = contract.Workflow2NodeRunning, 0
		case i > taken:
			item.State, item.Ended, item.Run = contract.Workflow2ItemWaiting, time.Time{}, ""
		}
		inbox.items = append([]contract.Workflow2Item{item}, inbox.items...)
		if i > taken {
			continue
		}
		inbox.add(created.Add(time.Minute), review)
		if i%3 == 1 {
			inbox.add(created.Add(5*time.Minute), devNode{label: "Re-check " + pr + " after the fix", phase: "Re-check", lane: pr, profile: "sonnet", item: id, took: 2 * time.Minute})
		}
	}
	inbox.run.Status = "Reviewing " + prs[taken]
	inbox.usage()
	for _, r := range d.runs {
		r.count()
	}
	if !d.started {
		d.started = true
		go advanceRuns(ctx, docs.run.Run, inbox.run.Run)
	}
}

// publish sends an event to every stream of its room. Call with d.mu held.
func (d *devRuns) publish(room contract.RoomID, body contract.EventBody) {
	event := contract.Event{ID: contract.EventID(fmt.Sprintf("dev-run-%d", time.Now().UnixNano())), Room: room, Time: time.Now(), From: contract.Principal{Kind: contract.PrincipalEngine}, Body: body}
	for ch, subscribed := range d.subs {
		if subscribed != room {
			continue
		}
		select {
		case ch <- event:
		default: // a slow page misses a live row and reads again on its next poll
		}
	}
}

func (d *devRuns) changed(r *devRun) {
	r.count()
	r.usage()
	d.publish(r.run.Room, contract.Workflow2Changed{Run: r.summary()})
}

func (r *devRun) summary() contract.Workflow2Run {
	s := r.run
	s.Result = ""
	return s
}

// advanceRuns moves the running run along every few seconds: a running node ends, a queued one starts, and a reviewed page gets
// a fix. Once all is done the run ends. The inbox run handles its waiting items one at a time.
func advanceRuns(ctx context.Context, docsID, inboxID contract.WorkflowRunID) {
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		tick++
		d := fixtureRuns
		d.mu.Lock()
		docs := d.runs[docsID]
		if docs.run.State == contract.Workflow2Running {
			now := time.Now()
			moved := false
			for i := range docs.nodes {
				n := &docs.nodes[i]
				if n.State == contract.Workflow2NodeRunning {
					n.ToolCalls++
					n.LastActivity = now
				}
			}
			// End the oldest running node, then start a queued one.
			if at := slices.IndexFunc(docs.nodes, func(n contract.Workflow2Node) bool { return n.State == contract.Workflow2NodeRunning }); at >= 0 && tick%10 == 0 {
				n := &docs.nodes[at]
				n.State, n.Ended = contract.Workflow2NodeDone, now
				text, _ := json.Marshal(fmt.Sprintf("**%s**: done. The page matches the code now.", n.Label))
				docs.detail[n.Key] = contract.Workflow2NodeResponse{Detail: docs.detail[n.Key].Detail, Result: string(text)}
				d.publish(docs.run.Room, contract.Workflow2NodeChanged{Node: *n})
				if n.Phase == "Review" && !slices.ContainsFunc(docs.nodes, func(o contract.Workflow2Node) bool { return o.Phase == "Fix" && o.Lane == n.Lane }) {
					fix := docs.add(now, devNode{label: "Fix docs/" + n.Lane + ".md", phase: "Fix", lane: n.Lane, profile: "sonnet", state: contract.Workflow2NodeRunning})
					d.publish(docs.run.Room, contract.Workflow2NodeChanged{Node: *fix})
				}
				moved = true
			}
			if at := slices.IndexFunc(docs.nodes, func(n contract.Workflow2Node) bool { return n.State == contract.Workflow2NodeQueued }); at >= 0 && tick%10 == 5 {
				n := &docs.nodes[at]
				n.State, n.Started, n.Agent = contract.Workflow2NodeRunning, now, contract.AgentID(fmt.Sprintf("fxw_%s_%s", docs.run.Run, n.Key))
				d.publish(docs.run.Room, contract.Workflow2NodeChanged{Node: *n})
				moved = true
			}
			for _, n := range docs.nodes {
				if n.State == contract.Workflow2NodeRunning {
					d.publish(docs.run.Room, contract.Workflow2NodeChanged{Node: n})
				}
			}
			if !slices.ContainsFunc(docs.nodes, func(n contract.Workflow2Node) bool {
				return n.State == contract.Workflow2NodeRunning || n.State == contract.Workflow2NodeQueued
			}) {
				docs.end(contract.Workflow2Done, `"Reviewed 24 pages and fixed 22. Two pages need a person: docs/hosts.md and docs/computer.md."`)
				moved = true
			}
			if moved {
				docs.run.Status = fmt.Sprintf("Reviewed %d of 24 pages", countPhase(docs.nodes, "Review"))
				d.changed(docs)
			}
			d.publish(docs.run.Room, contract.TranscriptChanged{Session: docs.run.Session})
		}
		if tick%20 == 0 {
			advanceInbox(d, d.runs[inboxID])
		}
		d.mu.Unlock()
	}
}

func countPhase(nodes []contract.Workflow2Node, phase string) int {
	n := 0
	for _, node := range nodes {
		if node.Phase == phase && (node.State == contract.Workflow2NodeDone || node.State == contract.Workflow2NodeFailed) {
			n++
		}
	}
	return n
}

// advanceInbox ends the item being handled and takes the oldest waiting one. Call with d.mu held.
func advanceInbox(d *devRuns, r *devRun) {
	if r.run.State != contract.Workflow2Running && r.run.State != contract.Workflow2Idle {
		return
	}
	now := time.Now()
	for i := range r.nodes {
		n := &r.nodes[i]
		if n.State != contract.Workflow2NodeRunning {
			continue
		}
		n.State, n.Ended = contract.Workflow2NodeDone, now
		text, _ := json.Marshal(fmt.Sprintf("%s: looks good. One nit on naming, left as a comment.", n.Name))
		r.detail[n.Key] = contract.Workflow2NodeResponse{Detail: r.detail[n.Key].Detail, Result: string(text)}
		d.publish(r.run.Room, contract.Workflow2NodeChanged{Node: *n})
		for j := range r.items {
			if r.items[j].ID == n.Item {
				r.items[j].State, r.items[j].Ended = contract.Workflow2ItemDone, now
				d.publish(r.run.Room, contract.Workflow2ItemChanged{Item: r.items[j]})
			}
		}
	}
	for j := len(r.items) - 1; j >= 0; j-- {
		item := &r.items[j]
		if item.State != contract.Workflow2ItemWaiting {
			continue
		}
		item.State, item.Run = contract.Workflow2ItemTaken, r.run.Run
		d.publish(r.run.Room, contract.Workflow2ItemChanged{Item: *item})
		label := item.Key
		if label == "" {
			label = item.Text
		}
		n := r.add(now, devNode{label: "Review " + label, phase: "Review", lane: label, name: item.Key, profile: "sonnet", item: item.ID, state: contract.Workflow2NodeRunning})
		d.publish(r.run.Room, contract.Workflow2NodeChanged{Node: *n})
		r.run.State, r.run.Status = contract.Workflow2Running, "Reviewing "+label
		d.changed(r)
		return
	}
	r.run.State, r.run.Status = contract.Workflow2Idle, ""
	d.changed(r)
}

// The user methods, answered from memory.

func (d devService) Workflow2List(_ context.Context, _ contract.Principal, req contract.Workflow2ListRequest) (contract.Workflow2ListResponse, *contract.Error) {
	fixtureRuns.mu.Lock()
	defer fixtureRuns.mu.Unlock()
	list := []contract.Workflow2Run{}
	for _, id := range slices.Backward(fixtureRuns.order) {
		r := fixtureRuns.runs[id]
		if r.run.Room == req.Room && (req.Session == "" || r.run.Session == req.Session) {
			list = append(list, r.summary())
		}
	}
	return contract.Workflow2ListResponse{Runs: list}, nil
}

func (d devService) Workflow2Status(_ context.Context, _ contract.Principal, req contract.Workflow2StatusRequest) (contract.Workflow2StatusResponse, *contract.Error) {
	fixtureRuns.mu.Lock()
	defer fixtureRuns.mu.Unlock()
	r, ok := fixtureRuns.runs[req.Run]
	if !ok {
		return contract.Workflow2StatusResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "no such workflow run"}
	}
	limit := req.Items
	if limit <= 0 {
		limit = 30
	}
	return contract.Workflow2StatusResponse{Run: r.run, Nodes: slices.Clone(r.nodes), Items: slices.Clone(r.items[:min(limit, len(r.items))])}, nil
}

func (d devService) Workflow2Node(_ context.Context, _ contract.Principal, req contract.Workflow2NodeRequest) (contract.Workflow2NodeResponse, *contract.Error) {
	fixtureRuns.mu.Lock()
	defer fixtureRuns.mu.Unlock()
	r, ok := fixtureRuns.runs[req.Run]
	if !ok {
		return contract.Workflow2NodeResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "no such workflow run"}
	}
	return r.detail[req.Key], nil
}

// Steering is accepted and forgotten, as no agent runs.
func (d devService) Workflow2Steer(_ context.Context, _ contract.Principal, req contract.Workflow2SteerRequest) (contract.Workflow2SteerResponse, *contract.Error) {
	if strings.TrimSpace(req.Text) == "" {
		return contract.Workflow2SteerResponse{}, &contract.Error{Code: contract.ErrInvalid, Message: "steering needs text"}
	}
	return contract.Workflow2SteerResponse{}, nil
}

func (d devService) Workflow2Stop(_ context.Context, _ contract.Principal, req contract.Workflow2StopRequest) (contract.Workflow2StopResponse, *contract.Error) {
	fixtureRuns.mu.Lock()
	defer fixtureRuns.mu.Unlock()
	r, ok := fixtureRuns.runs[req.Run]
	if !ok {
		return contract.Workflow2StopResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "no such workflow run"}
	}
	now := time.Now()
	for i := range r.nodes {
		n := &r.nodes[i]
		if (req.Node == "" || n.Key == req.Node) && (n.State == contract.Workflow2NodeRunning || n.State == contract.Workflow2NodeQueued) {
			n.State, n.Ended, n.Reason = contract.Workflow2NodeStopped, now, "stopped by the owner"
			fixtureRuns.publish(r.run.Room, contract.Workflow2NodeChanged{Node: *n})
		}
	}
	if req.Node == "" {
		r.end(contract.Workflow2Stopped, "")
		r.run.Ended = now
	}
	fixtureRuns.changed(r)
	return contract.Workflow2StopResponse{}, nil
}

func (d devService) Workflow2Send(_ context.Context, caller contract.Principal, req contract.Workflow2SendRequest) (contract.Workflow2SendResponse, *contract.Error) {
	fixtureRuns.mu.Lock()
	defer fixtureRuns.mu.Unlock()
	for _, id := range fixtureRuns.order {
		r := fixtureRuns.runs[id]
		if r.run.Room != req.Room || r.run.Name != req.Name || !r.run.Inbox || (r.run.State != contract.Workflow2Running && r.run.State != contract.Workflow2Idle) {
			continue
		}
		item := contract.Workflow2Item{ID: contract.WorkflowItemID(fmt.Sprintf("wi_dev%02d", len(r.items))), Name: req.Name, Key: req.Key, From: caller, Text: req.Text, State: contract.Workflow2ItemWaiting, Created: time.Now()}
		r.items = append([]contract.Workflow2Item{item}, r.items...)
		fixtureRuns.publish(r.run.Room, contract.Workflow2ItemChanged{Item: item})
		fixtureRuns.changed(r)
		return contract.Workflow2SendResponse{Item: item.ID}, nil
	}
	return contract.Workflow2SendResponse{}, &contract.Error{Code: contract.ErrNotFound, Message: "no run named " + req.Name + " takes items in this room"}
}

// The room's stream carries these runs' events beside the engine's.
func (d devService) Events(ctx context.Context, p contract.Principal, room contract.RoomID, after int64) (<-chan contract.Event, *contract.Error) {
	ch, problem := d.Service.Events(ctx, p, room, after)
	if problem != nil {
		return ch, problem
	}
	return fixtureRuns.merge(ctx, room, ch), nil
}

func (d devService) CombinedEvents(ctx context.Context, p contract.Principal, room contract.RoomID, after, roomAfter int64) (<-chan contract.Event, *contract.Error) {
	ch, problem := d.Service.CombinedEvents(ctx, p, room, after, roomAfter)
	if problem != nil || room == "" {
		return ch, problem
	}
	return fixtureRuns.merge(ctx, room, ch), nil
}

func (d *devRuns) merge(ctx context.Context, room contract.RoomID, engine <-chan contract.Event) <-chan contract.Event {
	mine := make(chan contract.Event, 256)
	d.mu.Lock()
	d.subs[mine] = room
	d.mu.Unlock()
	out := make(chan contract.Event)
	go func() {
		defer close(out)
		defer func() { d.mu.Lock(); delete(d.subs, mine); d.mu.Unlock() }()
		for {
			var event contract.Event
			select {
			case <-ctx.Done():
				return
			case e, ok := <-engine:
				if !ok {
					return
				}
				event = e
			case event = <-mine:
			}
			select {
			case out <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// fixtureAgent answers a node's transcript: an agent that read, searched, edited and tested; a running one is still in its
// last call.
func fixtureAgent(req contract.TranscriptReadRequest) (contract.TranscriptReadResponse, bool) {
	id := string(req.Agent)
	if !strings.HasPrefix(id, "fxw_") {
		return contract.TranscriptReadResponse{}, false
	}
	rest := strings.TrimPrefix(id, "fxw_")
	cut := strings.LastIndex(rest, "_")
	runID, key := rest[:max(cut, 0)], rest[cut+1:]
	fixtureRuns.mu.Lock()
	r, ok := fixtureRuns.runs[contract.WorkflowRunID(runID)]
	var node contract.Workflow2Node
	if ok {
		at := slices.IndexFunc(r.nodes, func(n contract.Workflow2Node) bool { return n.Key == key })
		ok = at >= 0
		if ok {
			node = r.nodes[at]
		}
	}
	fixtureRuns.mu.Unlock()
	if !ok {
		return contract.TranscriptReadResponse{}, true
	}
	turn := contract.TurnID("fxw-" + node.Key)
	start := node.Started
	items := []contract.TranscriptItem{{ID: "t0", Turn: turn, Kind: contract.TranscriptText, At: start, Text: "I'll read what the task names first, then check it against the code before changing anything."}}
	tools := []struct{ name, key, input, output string }{
		{"grep", "pattern", "syncStatus|retrySync", "src/sync/status.ts:18:export function syncStatus\nsrc/sync/client.ts:42: retrySync()"},
		{"read", "path", "src/sync/status.ts", "export function syncStatus(result: SyncResult) {\n  return result.ok ? 'ready' : 'failed';\n}"},
		{"edit", "path", "src/ui/SyncBanner.tsx", "--- a/src/ui/SyncBanner.tsx\n+++ b/src/ui/SyncBanner.tsx\n@@ -21,3 +21,4 @@\n- Sync failed\n+ Sync failed. Check your connection.\n+ It is safe to try again."},
		{"bash", "command", "npm test -- sync-status.test.ts", "✓ test/sync-status.test.ts (3 tests)\nTest Files  1 passed (1)"},
		{"bash", "command", "git commit -am 'Say that a retry is safe'", "[engine-port 8f2a4c1] Say that a retry is safe\n 1 file changed, 2 insertions(+), 1 deletion(-)"},
	}
	running := node.State == contract.Workflow2NodeRunning
	shown := len(tools)
	if running {
		shown = 1 + node.ToolCalls%len(tools)
	}
	for j, tool := range tools[:shown] {
		at := start.Add(time.Duration(j+1) * 12 * time.Second)
		args, _ := json.Marshal(map[string]string{tool.key: tool.input})
		item := contract.TranscriptItem{ID: fmt.Sprintf("t%d", j+1), Turn: turn, Kind: contract.TranscriptTool, At: at, Tool: tool.name, Arguments: string(args)}
		if !running || j < shown-1 {
			done := at.Add(2 * time.Second)
			item.Ended, item.Output = &done, tool.output
			if tool.name == "edit" {
				item.Diff = tool.output
			}
		}
		items = append(items, item)
	}
	if j := 2; shown > 2 && node.Name == "" && strings.Contains(node.Label, "Fix") {
		items = slices.Insert(items, j+1, contract.TranscriptItem{ID: "steer", Turn: turn, Kind: contract.TranscriptSteer, At: start.Add(30 * time.Second), Text: "Keep the old anchor names so links from the blog still work."})
	}
	t := contract.TranscriptTurn{ID: turn, Started: start, Items: items}
	if !running {
		end := node.Ended
		if end.IsZero() {
			end = start.Add(time.Minute)
		}
		t.Ended, t.Outcome = &end, contract.TurnCompleted
		if node.State == contract.Workflow2NodeFailed {
			t.Outcome = contract.TurnFailed
		}
		t.Items = append(t.Items, contract.TranscriptItem{ID: "final", Turn: turn, Kind: contract.TranscriptText, At: end, Text: "Done. I changed the banner text so a failed sync says it is safe to try again, and the focused test passes. Committed as `8f2a4c1`."})
	}
	return contract.TranscriptReadResponse{Turns: []contract.TranscriptTurn{t}}, true
}
