package engine

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/live"
	"github.com/resident-labs/dyna/engine/store"
)

const (
	wf2OneShot = "export const meta = { name: 'sweep', profiles: ['fast', 'deep'] }\nreturn await agent('look')\n"
	wf2Inbox   = "export const meta = { name: 'reviews', profiles: ['fast'], inbox: true }\nawait pipeline(inbox(), item => agent(item.text))\n"
)

// wf2Rig is a goal rig whose child session owns workflows v2 runs, with a box channel standing in for the child's box.
type wf2Rig struct {
	*goalRig
	channel *live.Channel
	owner   contract.Principal
}

func newWF2Rig(t *testing.T) *wf2Rig {
	r := &wf2Rig{goalRig: newGoalRig(t)}
	r.s.profiles = crewProfiles{}
	r.s.SetLayout(box.Layout{Data: t.TempDir(), HostData: t.TempDir()}) // transcripts a test syncs stay out of the repository
	r.owner = asSession(r.child)
	handle, _ := r.s.live.CreateSession(r.child)
	handle.Lock()
	r.channel = live.NewChannel(func() {})
	handle.SetChannel(r.channel)
	handle.Unlock()
	return r
}

func (r *wf2Rig) run(script string) contract.Workflow2RunResponse {
	r.t.Helper()
	started, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script})
	if problem != nil {
		r.t.Fatal(problem)
	}
	return started
}

// boxGets is the next message the owner's box is sent.
func (r *wf2Rig) boxGets() contract.BoxMessageBody {
	r.t.Helper()
	select {
	case message := <-r.channel.Agents():
		// The same message follows under its other name, for a box of the other build (removed with workflows v1).
		select {
		case twin := <-r.channel.Agents():
			if want := twinName(string(message.Body.BoxMessageType())); string(twin.Body.BoxMessageType()) != want {
				r.t.Fatalf("after %s came %s, want %s", message.Body.BoxMessageType(), twin.Body.BoxMessageType(), want)
			}
		case <-time.After(5 * time.Second):
			r.t.Fatalf("%s came without its twin", message.Body.BoxMessageType())
		}
		return message.Body
	case <-time.After(5 * time.Second):
		r.t.Fatal("the box was sent nothing")
		return nil
	}
}

// boxQuiet checks that nothing is waiting for the box, draining what is.
func (r *wf2Rig) drain() {
	for {
		select {
		case <-r.channel.Agents():
		default:
			return
		}
	}
}

func (r *wf2Rig) nodeStart(run contract.WorkflowRunID, key string, kind contract.Workflow2NodeKind, extra ...func(*contract.Workflow2NodeStartRequest)) contract.Workflow2NodeStartResponse {
	r.t.Helper()
	req := contract.Workflow2NodeStartRequest{Run: run, Key: key, Kind: kind, Label: key, Profile: "fast", Detail: "do " + key}
	for _, f := range extra {
		f(&req)
	}
	got, problem := r.s.Workflow2NodeStart(r.ctx, r.owner, req)
	if problem != nil {
		r.t.Fatal(problem)
	}
	return got
}

func (r *wf2Rig) nodeEnd(run contract.WorkflowRunID, key string, state contract.Workflow2NodeState, result string) {
	r.t.Helper()
	if _, problem := r.s.Workflow2NodeEnd(r.ctx, r.owner, contract.Workflow2NodeEndRequest{Run: run, Key: key, State: state, Result: result, Usage: contract.Usage{Model: "m", InputTokens: 10, OutputTokens: 2}}); problem != nil {
		r.t.Fatal(problem)
	}
}

func (r *wf2Rig) status(run contract.WorkflowRunID) contract.Workflow2StatusResponse {
	r.t.Helper()
	got, problem := r.s.Workflow2Status(r.ctx, ownerCaller, contract.Workflow2StatusRequest{Run: run})
	if problem != nil {
		r.t.Fatal(problem)
	}
	return got
}

// ownerInputs are the posts the owner session sent itself from its runs, with whether each wakes it.
func (r *wf2Rig) ownerInputs() []contract.PostCreated {
	r.t.Helper()
	rows, err := r.st.Read().QueryContext(r.ctx, "SELECT e.body,d.wake FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_kind='session' AND d.to_id=? AND e.type='post.created' ORDER BY d.seq", r.child)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var posts []contract.PostCreated
	for rows.Next() {
		var body string
		var wake bool
		if err := rows.Scan(&body, &wake); err != nil {
			r.t.Fatal(err)
		}
		var post contract.PostCreated
		if err := json.Unmarshal([]byte(body), &post); err != nil {
			r.t.Fatal(err)
		}
		if post.Via != nil {
			if !wake {
				r.t.Fatalf("an input from a run does not wake its owner: %+v", post)
			}
			posts = append(posts, post)
		}
	}
	return posts
}

func (r *wf2Rig) held(session contract.SessionID) store.Held {
	r.t.Helper()
	held, err := r.st.Responsibilities(r.ctx, session)
	if err != nil {
		r.t.Fatal(err)
	}
	return held
}

func TestWorkflow2RunRecordsTheRunAndStartsItInTheOwnersBox(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	if started.Version != 1 || !strings.HasPrefix(string(started.Run), "wf_") {
		t.Fatalf("started: %+v", started)
	}
	start, ok := r.boxGets().(contract.Workflow2Start)
	if !ok || start.Run.Run != started.Run || start.Run.Script != wf2OneShot || len(start.Run.Profiles) != 2 || start.Run.Profiles[0].Name != "fast" || start.Run.Profiles[0].Model.ID != crewFastModel {
		t.Fatalf("the box was told %+v", start)
	}
	status := r.status(started.Run)
	if status.Run.Session != r.child || status.Run.State != contract.Workflow2Running || status.Run.Name != "sweep" || status.Run.Inbox {
		t.Fatalf("status: %+v", status.Run)
	}
	hello, problem := r.s.BoxHello(r.ctx, r.owner, contract.BoxHelloRequest{})
	if problem != nil {
		t.Fatal(problem)
	}
	if len(hello.Workflows2) != 1 || hello.Workflows2[0].Run != started.Run || hello.AgentSlots < 1 {
		t.Fatalf("hello: %+v slots %d", hello.Workflows2, hello.AgentSlots)
	}
	listed, problem := r.s.Workflow2List(r.ctx, asSession(r.root), contract.Workflow2ListRequest{})
	if problem != nil || len(listed.Runs) != 1 || listed.Runs[0].Run != started.Run || listed.Runs[0].Result != "" {
		t.Fatalf("list: %v %+v", problem, listed)
	}
	again, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2OneShot, ClientID: "c1"})
	if problem != nil {
		t.Fatal(problem)
	}
	retried, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2OneShot, ClientID: "c1"})
	if problem != nil || retried.Run != again.Run {
		t.Fatalf("a retried client ID started another run: %v %v %v", problem, again.Run, retried.Run)
	}
}

func TestAgentSlotsLeaveTheOwnersTurnAGiB(t *testing.T) {
	for memory, want := range map[int64]int{1 << 30: 1, 3 << 30: 4, 12 << 30: 22, 24 << 30: 46} {
		if got := agentSlots(memory); got != want {
			t.Errorf("agentSlots(%d GiB) = %d, want %d", memory>>30, got, want)
		}
	}
}

func TestWorkflow2MetaRefusesWhatARunInItsOwnersBoxCannotUse(t *testing.T) {
	r := newWF2Rig(t)
	for field, value := range map[string]string{"size": "'large'", "gpu": "8", "host": "'hermeslab'", "repo": "'o/r'"} {
		script := fmt.Sprintf("export const meta = { name: 'x', profiles: ['fast'], %s: %s }\n", field, value)
		if _, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script}); problem == nil || !strings.Contains(problem.Message, "meta."+field) || !strings.Contains(problem.Message, "child session") {
			t.Errorf("meta.%s: %v", field, problem)
		}
	}
	for script, want := range map[string]string{
		"export const meta = { name: 'x', profiles: ['nope'] }":             "unknown profile",
		"export const meta = { name: 'x y', profiles: ['fast'] }":           "meta.name",
		"export const meta = { name: 'x', profiles: ['fast'], bogus: 1 }":   "unknown field",
		"export const meta = { name: 'x', profiles: ['fast'], inbox: 'y' }": "meta",
	} {
		if _, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: script}); problem == nil || !strings.Contains(problem.Message, want) {
			t.Errorf("%s: %v, want %q", script, problem, want)
		}
	}
	if _, problem := r.s.Workflow2Run(r.ctx, ownerCaller, contract.Workflow2RunRequest{Script: wf2OneShot}); problem == nil {
		t.Error("the owner (human) started a run, which has no box")
	}
	if _, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2OneShot, Args: "{"}); problem == nil {
		t.Error("args that are not JSON started a run")
	}
	// v1 refuses meta.inbox, which only v2 has.
	if _, _, problem := r.s.workflowScript(r.ctx, r.room, wf2Inbox); problem == nil || !strings.Contains(problem.Message, "workflows v2") {
		t.Errorf("v1 with meta.inbox: %v", problem)
	}
}

func TestOneLiveRunPerInboxNamePerRoom(t *testing.T) {
	r := newWF2Rig(t)
	first := r.run(wf2Inbox)
	_, problem := r.s.Workflow2Run(r.ctx, asSession(r.lead), contract.Workflow2RunRequest{Script: wf2Inbox})
	if problem == nil || problem.Code != contract.ErrConflict || !strings.Contains(problem.Message, string(first.Run)) || !strings.Contains(problem.Message, "--continue") {
		t.Fatalf("a second run of the inbox name: %v", problem)
	}
	// A one-shot run of the same name holds no inbox.
	r.run(strings.Replace(wf2OneShot, "sweep", "reviews", 1))
	if _, problem := r.s.Workflow2Stop(r.ctx, r.owner, contract.Workflow2StopRequest{Run: first.Run}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Run(r.ctx, asSession(r.lead), contract.Workflow2RunRequest{Script: wf2Inbox}); problem != nil {
		t.Fatalf("the name stayed taken after its run stopped: %v", problem)
	}
}

func TestContinueGivesTheSameRunANewScriptAndKeepsItsCache(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.drain()
	first := r.nodeStart(started.Run, "k1", contract.Workflow2Agent)
	r.nodeEnd(started.Run, "k1", contract.Workflow2NodeDone, `"found it"`)
	next := wf2OneShot + "// v2\n"
	continued, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: next, Continue: started.Run})
	if problem != nil || continued.Run != started.Run || continued.Version != 2 {
		t.Fatalf("continue: %v %+v", problem, continued)
	}
	if start := r.boxGets().(contract.Workflow2Start); start.Run.Version != 2 || start.Run.Script != next {
		t.Fatalf("the box was told %+v", start)
	}
	// A retried continue with the same script is no new version, and a live run keeps meta.inbox.
	if again, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: next, Continue: started.Run}); problem != nil || again.Version != 2 {
		t.Fatalf("a repeated continue: %v %+v", problem, again)
	}
	r.drain()
	withInbox := strings.Replace(next, "profiles: ['fast', 'deep'] }", "profiles: ['fast', 'deep'], inbox: true }", 1)
	if _, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: withInbox, Continue: started.Run}); problem == nil || !strings.Contains(problem.Message, "meta.inbox") {
		t.Fatalf("continue a live run with inbox added: %v", problem)
	}
	cached := r.nodeStart(started.Run, "k1", contract.Workflow2Agent)
	if cached.State != contract.Workflow2NodeDone || cached.Result != `"found it"` || cached.Agent != first.Agent {
		t.Fatalf("a finished node after continue: %+v", cached)
	}
	// Version 1's end, raced by the continue, is ignored; version 2's ends the run.
	before := len(r.ownerInputs())
	if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 1, State: contract.Workflow2Done, Result: `"old"`}); problem != nil {
		t.Fatal(problem)
	}
	if got := r.status(started.Run).Run; got.State != contract.Workflow2Running || len(r.ownerInputs()) != before {
		t.Fatalf("an older version's end: %+v", got)
	}
	if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 2, State: contract.Workflow2Done, Result: `"new"`}); problem != nil {
		t.Fatal(problem)
	}
	if got := r.status(started.Run).Run; got.State != contract.Workflow2Done {
		t.Fatalf("the current version's end: %+v", got)
	}
	// An ended run opens again.
	reopened, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: next, Continue: started.Run})
	if problem != nil || reopened.Version != 3 || r.status(started.Run).Run.State != contract.Workflow2Running || r.status(started.Run).Run.Result != "" {
		t.Fatalf("reopen: %v %+v %+v", problem, reopened, r.status(started.Run).Run)
	}
	if _, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: strings.Replace(next, "sweep", "other", 1), Continue: started.Run}); problem == nil || !strings.Contains(problem.Message, "meta.name") {
		t.Fatalf("continue with another name: %v", problem)
	}
	if _, problem := r.s.Workflow2Run(r.ctx, asSession(r.lead), contract.Workflow2RunRequest{Script: next, Continue: started.Run}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("another session continued the run: %v", problem)
	}
}

func TestNodeStartSavesAgentResultsAndNeverExecResults(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.drain()
	agent := r.nodeStart(started.Run, "a1", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "reviewer"; q.Phase = "Review"; q.Lane = "pr-1" })
	if agent.State != "" || agent.Agent == "" || agent.Restarted {
		t.Fatalf("a new agent node: %+v", agent)
	}
	if node := r.status(started.Run).Nodes[0]; node.Phase != "Review" || node.Lane != "pr-1" || node.Name != "reviewer" || node.Agent != agent.Agent {
		t.Fatalf("the node row: %+v", node)
	}
	row, err := r.st.Agent(r.ctx, agent.Agent)
	if err != nil || row.Run != started.Run || row.Node != "a1" || row.Turn != "" || row.Session != r.child || row.Name != "reviewer" || row.State != store.AgentRunning {
		t.Fatalf("the agent's row: %v %+v", err, row)
	}
	// The box asks again for a node it runs, after a restart: same agent, and it hears the node had begun.
	again := r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	if again.State != "" || again.Agent != agent.Agent || !again.Restarted {
		t.Fatalf("a running node asked again: %+v", again)
	}
	exec := r.nodeStart(started.Run, "e1", contract.Workflow2Exec)
	if exec.Agent != "" {
		t.Fatalf("an exec node got an agent: %+v", exec)
	}
	r.nodeEnd(started.Run, "e1", contract.Workflow2NodeDone, `{"code":0}`)
	if rerun := r.nodeStart(started.Run, "e1", contract.Workflow2Exec); rerun.State != "" {
		t.Fatalf("an exec node returned a saved result: %+v", rerun)
	}
	r.nodeEnd(started.Run, "e1", contract.Workflow2NodeDone, `{"code":0}`)
	r.nodeEnd(started.Run, "a1", contract.Workflow2NodeFailed, "")
	retry := r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	if retry.State != "" || retry.Agent == agent.Agent || retry.Restarted {
		t.Fatalf("a failed node runs again with a new agent: %+v", retry)
	}
	queued := r.nodeStart(started.Run, "q1", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Queued = true })
	if r.status(started.Run).Run.Queued != 1 {
		t.Fatalf("a queued node does not count as queued: %+v", r.status(started.Run).Run)
	}
	if now := r.nodeStart(started.Run, "q1", contract.Workflow2Agent); now.Restarted || now.Agent != queued.Agent {
		t.Fatalf("a queued node that starts: %+v", now)
	}
	status := r.status(started.Run)
	if len(status.Nodes) != 3 || status.Nodes[0].Key != "a1" || status.Run.Running != 2 || status.Run.Done != 1 || status.Run.Usage.InputTokens != 30 {
		t.Fatalf("status: %+v %+v", status.Run, status.Nodes)
	}
	detail, problem := r.s.Workflow2Node(r.ctx, asSession(r.root), contract.Workflow2NodeRequest{Run: started.Run, Key: "e1"})
	if problem != nil || detail.Detail != "do e1" || detail.Result != `{"code":0}` {
		t.Fatalf("node: %v %+v", problem, detail)
	}
	// Only the owner's box speaks for its runs, and only about profiles in meta.
	if _, problem := r.s.Workflow2NodeStart(r.ctx, asSession(r.lead), contract.Workflow2NodeStartRequest{Run: started.Run, Key: "x", Kind: contract.Workflow2Exec}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("another session's box started a node: %v", problem)
	}
	if _, problem := r.s.Workflow2NodeStart(r.ctx, r.owner, contract.Workflow2NodeStartRequest{Run: started.Run, Key: "x", Kind: contract.Workflow2Agent, Profile: "test"}); problem == nil {
		t.Fatal("an agent node used a profile its meta does not list")
	}
	// A run's agent's transcript reads as one turn named by the agent.
	if err := r.st.AgentFile(r.ctx, r.child, agent.Agent, "agents/reviewer/1/s.jsonl", 0); err != nil {
		t.Fatal(err)
	}
	read, problem := r.s.TranscriptRead(r.ctx, ownerCaller, contract.TranscriptReadRequest{Session: r.child, Agent: retry.Agent})
	if problem != nil {
		t.Fatal(problem)
	}
	if read, problem = r.s.TranscriptRead(r.ctx, ownerCaller, contract.TranscriptReadRequest{Session: r.child, Agent: agent.Agent}); problem != nil || len(read.Turns) != 1 || read.Turns[0].ID != contract.TurnID(agent.Agent) {
		t.Fatalf("transcript.read of a run's agent: %v %+v", problem, read.Turns)
	}
}

// Unlike the advisor, a run's agent has no parent delivery. Its prompt and later
// inputs all carry deliveryId "0", even for another turn in the same named file.
func TestWorkflowAgentConversation(t *testing.T) {
	r := newWF2Rig(t)
	run := r.run(wf2OneShot).Run
	const path = "agents/wf-1/a.jsonl"
	start := func(key string, offset int64) contract.AgentID {
		t.Helper()
		agent := r.nodeStart(run, key, contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "reader" })
		if err := r.st.AgentFile(r.ctx, r.child, agent.Agent, path, offset); err != nil {
			t.Fatal(err)
		}
		return agent.Agent
	}
	id := start("first", 0)
	read := func() []contract.TranscriptItem {
		t.Helper()
		page, problem := r.s.TranscriptRead(r.ctx, ownerCaller, contract.TranscriptReadRequest{Session: r.child, Agent: id})
		if problem != nil || len(page.Turns) != 1 || page.Turns[0].ID != contract.TurnID(id) {
			t.Fatalf("agent turn: %v %+v", problem, page.Turns)
		}
		return page.Turns[0].Items
	}
	prompt := strings.Repeat("a", 8200)
	first := `{"type":"message","id":"p","message":{"role":"user","deliveryId":"0","content":[{"type":"text","text":"` + prompt + `"}]}}
{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"toolCall","id":"c","name":"read","arguments":{}}]}}
{"type":"message","id":"r","message":{"role":"toolResult","toolCallId":"c","content":[{"type":"text","text":"hello"},{"type":"image","mimeType":"image/png","data":"iVBORw0KGgo="}]}}
`
	if _, problem := appendTranscript(r.s, r.ctx, r.owner, path, 0, first); problem != nil {
		t.Fatal(problem)
	}
	items := read()
	if len(items) != 2 || items[0].Kind != contract.TranscriptSteer || !items[0].More || items[1].Tool != "read" || items[1].Output != "hello" {
		t.Fatalf("running agent: %+v", items)
	}
	media, data, problem := r.s.TranscriptImage(r.ctx, ownerCaller, r.child, items[1].Turn, items[1].ID)
	if problem != nil || media != "image/png" || string(data) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("agent image: %s %q %v", media, data, problem)
	}
	if _, _, problem := r.s.TranscriptImage(r.ctx, ownerCaller, r.root, items[1].Turn, items[1].ID); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("wrong session: %v", problem)
	}
	chunk, problem := r.s.TranscriptRead(r.ctx, ownerCaller, contract.TranscriptReadRequest{Session: r.child, Agent: id, Turn: contract.TurnID(id), Item: items[0].ID, Part: contract.TranscriptPartText})
	if problem != nil || chunk.Chunk != prompt {
		t.Fatalf("full prompt: %v, %d bytes", problem, len(chunk.Chunk))
	}
	last := `{"type":"message","id":"s","message":{"role":"user","deliveryId":"0","content":"use blue"}}
{"type":"message","id":"b","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
`
	if _, problem := appendTranscript(r.s, r.ctx, r.owner, path, int64(len(first)), last); problem != nil {
		t.Fatal(problem)
	}
	r.nodeEnd(run, "first", contract.Workflow2NodeDone, `"done"`)
	offset := int64(len(first) + len(last))
	second := start("second", offset)
	next := `{"type":"message","id":"p2","message":{"role":"user","deliveryId":"0","content":"next prompt"}}
{"type":"message","id":"a2","message":{"role":"assistant","content":[{"type":"text","text":"next reply"}]}}
`
	if _, problem := appendTranscript(r.s, r.ctx, r.owner, path, offset, next); problem != nil {
		t.Fatal(problem)
	}
	items = read()
	if len(items) != 4 || items[2].Kind != contract.TranscriptSteer || items[2].Text != "use blue" || items[2].ID == items[0].ID || items[3].Text != "done" {
		t.Fatalf("finished agent: %+v", items)
	}
	id = second
	if items = read(); len(items) != 2 || items[0].Text != "next prompt" || items[1].Text != "next reply" || items[1].Turn != contract.TurnID(second) {
		t.Fatalf("next agent: %+v", items)
	}
}

func TestAReconnectingBoxLeavesItsRunsAgentsRunning(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	agent := r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	r.s.stopOrphanedAgents(r.ctx, r.child)
	if row, err := r.st.Agent(r.ctx, agent.Agent); err != nil || row.State != store.AgentRunning {
		t.Fatalf("a run's agent was stopped as an orphan: %v %+v", err, row)
	}
	// The advisor's catch-up reads its own turns' ends, not a run agent's of the same name.
	if _, problem := r.s.Workflow2NodeEnd(r.ctx, r.owner, contract.Workflow2NodeEndRequest{Run: started.Run, Key: "a1", State: contract.Workflow2NodeDone, Result: `"x"`}); problem != nil {
		t.Fatal(problem)
	}
	if at, err := r.st.LastAgentEnd(r.ctx, r.child, "a1"); err != nil || !at.IsZero() {
		t.Fatalf("a run agent's end counts as the advisor's: %v %v", at, err)
	}
}

func TestSteerAndStopNameNodesAndFollowV1Authority(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.drain()
	a := r.nodeStart(started.Run, "key-alpha-1", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Label = "review"; q.Name = "pr-1" })
	r.nodeStart(started.Run, "key-beta-22", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Label = "review" })
	r.nodeStart(started.Run, "key-idle-333", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "pr-2" })
	r.nodeEnd(started.Run, "key-idle-333", contract.Workflow2NodeDone, `"ok"`)
	steer := func(caller contract.Principal, node string) *contract.Error {
		_, problem := r.s.Workflow2Steer(r.ctx, caller, contract.Workflow2SteerRequest{Run: started.Run, Node: node, Text: "focus"})
		return problem
	}
	if problem := steer(r.owner, ""); problem != nil {
		t.Fatal(problem)
	}
	if got := r.boxGets().(contract.Workflow2Steer); got.Node != "" || got.Name != "" || got.Text != "focus" {
		t.Fatalf("steer every agent: %+v", got)
	}
	if problem := steer(asSession(r.lead), "key-beta-22"); problem != nil {
		t.Fatal(problem)
	}
	if got := r.boxGets().(contract.Workflow2Steer); got.Node != "key-beta-22" {
		t.Fatalf("steer by key: %+v", got)
	}
	if problem := steer(asSession(r.root), "review"); problem != nil {
		t.Fatal(problem)
	}
	if got := []string{r.boxGets().(contract.Workflow2Steer).Node, r.boxGets().(contract.Workflow2Steer).Node}; !slices.Contains(got, "key-alpha-1") || !slices.Contains(got, "key-beta-22") {
		t.Fatalf("steer by a shared label: %v", got)
	}
	if problem := steer(ownerCaller, "pr-2"); problem != nil {
		t.Fatal(problem)
	}
	// An idle named agent's steer waits for its next node start, so the box hears nothing now.
	if got := r.nodeStart(started.Run, "pr-2-next", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "pr-2" }); !slices.Equal(got.Steers, []string{"focus"}) {
		t.Fatalf("steer an idle named agent: %+v", got)
	}
	if problem := steer(r.owner, "nobody"); problem == nil || !strings.Contains(problem.Message, "running:") {
		t.Fatalf("steer an unknown node: %v", problem)
	}
	other, e := r.s.SessionStart(r.ctx, ownerCaller, contract.SessionStartRequest{Room: r.room, Name: "other", Profile: "test", Brief: "other work"})
	if e != nil {
		t.Fatal(e)
	}
	if problem := steer(asSession(other.Session), ""); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("a session on another branch steered the run: %v", problem)
	}
	if _, problem := r.s.Workflow2Stop(r.ctx, asSession(other.Session), contract.Workflow2StopRequest{Run: started.Run}); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("a session on another branch stopped the run: %v", problem)
	}
	if _, problem := r.s.Workflow2Stop(r.ctx, asSession(r.lead), contract.Workflow2StopRequest{Run: started.Run, Node: "key-alpha-1"}); problem != nil {
		t.Fatal(problem)
	}
	if got := r.boxGets().(contract.Workflow2Stop); got.Node != "key-alpha-1" || got.By != "lead" {
		t.Fatalf("stop a node: %+v", got)
	}
	if _, problem := r.s.Workflow2Stop(r.ctx, asSession(r.lead), contract.Workflow2StopRequest{Run: started.Run}); problem != nil {
		t.Fatal(problem)
	}
	if got := r.boxGets().(contract.Workflow2Stop); got.Node != "" || got.By != "lead" {
		t.Fatalf("stop the run: %+v", got)
	}
	status := r.status(started.Run)
	if status.Run.State != contract.Workflow2Stopped || status.Run.Running != 0 {
		t.Fatalf("a stopped run: %+v", status.Run)
	}
	for _, node := range status.Nodes {
		if node.Key != "key-idle-333" && (node.State != contract.Workflow2NodeStopped || node.Reason != "stopped by lead") {
			t.Fatalf("a node of a stopped run: %+v", node)
		}
	}
	if row, err := r.st.Agent(r.ctx, a.Agent); err != nil || row.State != string(contract.TurnStopped) {
		t.Fatalf("the agent of a stopped run: %v %+v", err, row)
	}
	inputs := r.ownerInputs()
	if len(inputs) != 1 || inputs[0].Text != "Workflow sweep stopped by lead." || inputs[0].Via.Run != started.Run {
		t.Fatalf("the owner hears of a stop by another: %+v", inputs)
	}
	if problem := steer(r.owner, ""); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("steer an ended run: %v", problem)
	}
}

func TestWorkflowInboxMasksStatusAndLiveJSONButDeliversTheOriginal(t *testing.T) {
	r := newWF2Rig(t)
	run := r.run(wf2Inbox)
	const raw = `{"key":"abcdefghijkl","other":[9007199254740993,1.23e+400,{"key":"state"}]}`
	const want = `{"key":"[masked]","other":[9007199254740993,1.23e+400,{"key":"state"}]}`
	const text = "review password=abcdefghij12"
	// A row already in the inbox and a newly sent item must both be safe to show.
	if _, err := r.st.AddWorkflow2Item(r.ctx, store.Workflow2NewItem{ID: "wi_old", Room: r.room, Name: "reviews", From: r.owner, Text: text, Data: raw, At: r.now()}); err != nil {
		t.Fatal(err)
	}
	sub, events := r.s.live.Subscribe(r.room, 16)
	defer r.s.live.Unsubscribe(sub)
	if _, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: text, Data: raw}); problem != nil {
		t.Fatal(problem)
	}
	check := func(item contract.Workflow2Item) {
		t.Helper()
		if string(item.Data) != want || item.Text != "review password=[masked]" {
			t.Errorf("masked item: %s, %q", item.Data, item.Text)
		}
	}
	status := r.status(run.Run)
	if _, err := json.Marshal(status); err != nil {
		t.Errorf("serialize status: %v", err)
	}
	if len(status.Items) != 2 {
		t.Fatalf("status: %d items", len(status.Items))
	}
	for _, item := range status.Items {
		check(item)
	}
	taken, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: run.Run, Max: 2})
	if problem != nil || len(taken.Items) != 2 {
		t.Fatalf("take: %v, %d items", problem, len(taken.Items))
	}
	for _, item := range taken.Items {
		if string(item.Data) != raw || item.Text != text {
			t.Errorf("changed the script's input: %s, %q", item.Data, item.Text)
		}
	}
	changes := 0
	for len(events) > 0 {
		event := <-events
		if item, ok := event.Body.(contract.Workflow2ItemChanged); ok {
			if _, err := json.Marshal(event); err != nil {
				t.Errorf("serialize live event: %v", err)
			}
			check(item.Item)
			changes++
		}
	}
	if changes != 3 {
		t.Fatalf("got %d live changes, want one send and two takes", changes)
	}
}

func TestTheInboxTakesSendsAndHandsTakenItemsBackAfterARestart(t *testing.T) {
	r := newWF2Rig(t)
	send := func(caller contract.Principal, text, key string) (contract.Workflow2SendResponse, *contract.Error) {
		return r.s.Workflow2Send(r.ctx, caller, contract.Workflow2SendRequest{Room: r.room, Name: "reviews", Text: text, Key: key})
	}
	if _, problem := send(r.owner, "early", ""); problem == nil || !strings.Contains(problem.Message, "meta.inbox") {
		t.Fatalf("send with no run: %v", problem)
	}
	started := r.run(wf2Inbox)
	r.drain()
	if r.status(started.Run).Run.State != contract.Workflow2Idle {
		t.Fatal("a new persistent run with an empty inbox is not idle")
	}
	if held := r.held(r.child); held.Count(contract.ResponsibilityWorkflow) != 0 {
		t.Fatalf("a persistent run with nothing in hand holds its owner's box: %+v", held)
	}
	// Nothing to do: idle, and the box may stop.
	if got, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 5}); problem != nil || len(got.Items) != 0 {
		t.Fatalf("take from an empty inbox: %v %+v", problem, got)
	}
	if _, problem := r.s.Workflow2StatusLine(r.ctx, r.owner, contract.Workflow2StatusLineRequest{Run: started.Run, Text: "waiting  for\nPRs"}); problem != nil {
		t.Fatal(problem)
	}
	if status := r.status(started.Run); status.Run.State != contract.Workflow2Idle {
		t.Fatalf("a persistent run with nothing in hand is idle: %+v", status.Run)
	}
	first, problem := send(ownerCaller, "review 1", "pr-1")
	if problem != nil {
		t.Fatal(problem)
	}
	if got := r.boxGets().(contract.Workflow2Items); got.Run != started.Run {
		t.Fatalf("the box was nudged with %+v", got)
	}
	if _, problem := send(asSession(r.root), "review 2", "pr-2"); problem != nil {
		t.Fatal(problem)
	}
	other, e := r.s.SessionStart(r.ctx, ownerCaller, contract.SessionStartRequest{Room: r.room, Name: "other", Profile: "test", Brief: "other work"})
	if e != nil {
		t.Fatal(e)
	}
	if _, problem := send(asSession(other.Session), "intruder", ""); problem == nil || problem.Code != contract.ErrForbidden {
		t.Fatalf("another branch sent to the inbox: %v", problem)
	}
	took, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 1})
	if problem != nil || len(took.Items) != 1 || took.Items[0].ID != first.Item || took.Items[0].State != contract.Workflow2ItemTaken || took.Items[0].Key != "pr-1" || took.Items[0].From.Kind != contract.PrincipalOwner {
		t.Fatalf("take: %v %+v", problem, took)
	}
	// The next take hands the second item, not the first again.
	second, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 5})
	if problem != nil || len(second.Items) != 1 || second.Items[0].Key != "pr-2" {
		t.Fatalf("second take: %v %+v", problem, second)
	}
	// A restarted script asks once for what it held.
	retake, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 5, Retake: true})
	if problem != nil || len(retake.Items) != 2 || retake.Items[0].ID != first.Item {
		t.Fatalf("retake: %v %+v", problem, retake)
	}
	if status := r.status(started.Run); status.Run.Waiting != 2 || len(status.Items) != 2 || status.Run.Status != "waiting for PRs" {
		t.Fatalf("status: %+v %+v", status.Run, status.Items)
	}
	r.nodeStart(started.Run, "n1", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Item = first.Item })
	r.nodeEnd(started.Run, "n1", contract.Workflow2NodeDone, `"reviewed"`)
	if _, problem := r.s.Workflow2ItemEnd(r.ctx, r.owner, contract.Workflow2ItemEndRequest{Run: started.Run, Item: first.Item, State: contract.Workflow2ItemDone}); problem != nil {
		t.Fatal(problem)
	}
	// The item's saved results go with it: a later item never asks for them.
	if out, problem := r.s.Workflow2Node(r.ctx, ownerCaller, contract.Workflow2NodeRequest{Run: started.Run, Key: "n1"}); problem != nil || out.Result != "" {
		t.Fatalf("an ended item's node kept its result: %v %+v", problem, out)
	}
	if _, problem := r.s.Workflow2ItemEnd(r.ctx, r.owner, contract.Workflow2ItemEndRequest{Run: started.Run, Item: second.Items[0].ID, State: contract.Workflow2ItemFailed, Stage: "Review", Reason: "agent gave up"}); problem != nil {
		t.Fatal(problem)
	}
	inputs := r.ownerInputs()
	if len(inputs) != 1 || inputs[0].Text != "Item pr-2 failed at Review: agent gave up." || inputs[0].Via.Item != second.Items[0].ID || inputs[0].Via.Name != "reviews" {
		t.Fatalf("a failed item's input: %+v", inputs)
	}
	if status := r.status(started.Run); status.Run.State != contract.Workflow2Idle || status.Run.Waiting != 0 {
		t.Fatalf("a persistent run with nothing in hand: %+v", status.Run)
	}
	if held := r.held(r.child); held.Count(contract.ResponsibilityWorkflow) != 0 {
		t.Fatalf("an idle persistent run holds its owner's box: %+v", held)
	}
}

func TestAnItemForAnIdleRunWakesItsOwnersStoppedBox(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2Inbox)
	sent, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: "one"})
	if problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: started.Run, Max: 1}); problem != nil {
		t.Fatal(problem)
	}
	if held := r.held(r.child); held.Count(contract.ResponsibilityWorkflow) != 1 || !held.NeedsBox() {
		t.Fatalf("a taken item does not hold the box: %+v", held)
	}
	if _, problem := r.s.Workflow2ItemEnd(r.ctx, r.owner, contract.Workflow2ItemEndRequest{Run: started.Run, Item: sent.Item, State: contract.Workflow2ItemDone}); problem != nil {
		t.Fatal(problem)
	}
	// The child's brief would wake it anyway: say its turn read it.
	r.exec("UPDATE deliveries SET state='done' WHERE to_id=?", r.child)
	r.exec("UPDATE boxes SET want='stop',state='stopped' WHERE session=?", r.child)
	if err := r.st.WakeStopped(r.ctx); err != nil {
		t.Fatal(err)
	}
	want := func() string {
		var want string
		if err := r.st.Read().QueryRowContext(r.ctx, "SELECT want FROM boxes WHERE session=?", r.child).Scan(&want); err != nil {
			t.Fatal(err)
		}
		return want
	}
	if got := want(); got != "stop" {
		t.Fatalf("an idle run woke its owner's box: %s", got)
	}
	if _, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: "two"}); problem != nil {
		t.Fatal(problem)
	}
	if err := r.st.WakeStopped(r.ctx); err != nil {
		t.Fatal(err)
	}
	if got := want(); got != "run" {
		t.Fatalf("a waiting item left its run's box stopped: %s", got)
	}
}

func TestInboxLatestReplacesOnlyAWaitingItemAndTheBackstopDropsTheOldest(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2Inbox)
	run, err := r.st.Workflow2Run(r.ctx, started.Run)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, key, text string, latest bool) store.Workflow2Added {
		added, err := r.st.AddWorkflow2Item(r.ctx, store.Workflow2NewItem{ID: contract.WorkflowItemID(id), Room: r.room, Name: "reviews", Key: key, From: contract.Principal{Kind: contract.PrincipalEngine}, Text: text, Latest: latest, At: r.now()})
		if err != nil {
			t.Fatal(err)
		}
		return added
	}
	add("wi_01", "pr-1", "head a", true)
	if got := add("wi_02", "pr-1", "head b", true); !got.Replaced || got.Item != "wi_01" {
		t.Fatalf("latest did not replace the waiting item: %+v", got)
	}
	if _, _, err := r.st.TakeWorkflow2Items(r.ctx, run, 1, false, r.now()); err != nil {
		t.Fatal(err)
	}
	if got := add("wi_03", "pr-1", "head c", true); got.Replaced || got.Item != "wi_03" {
		t.Fatalf("latest replaced a taken item: %+v", got)
	}
	item, err := r.st.Workflow2Item(r.ctx, "wi_01")
	if err != nil || item.Text != "head b" || item.State != contract.Workflow2ItemTaken {
		t.Fatalf("the taken item: %v %+v", err, item)
	}
	for i := range store.Workflow2InboxLimit {
		add(fmt.Sprintf("wi_1%05d", i), "", "flood", false)
	}
	waiting, err := r.st.Workflow2Items(r.ctx, run, 2000, "")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, item := range waiting {
		if item.State == contract.Workflow2ItemWaiting {
			count++
			if item.ID == "wi_03" {
				t.Fatal("the backstop kept the oldest waiting item")
			}
		}
	}
	if count != store.Workflow2InboxLimit {
		t.Fatalf("%d items wait, want %d", count, store.Workflow2InboxLimit)
	}
}

func TestARunsEndReachesItsOwnerByV1sOutputRules(t *testing.T) {
	r := newWF2Rig(t)
	for _, c := range []struct {
		state  contract.Workflow2State
		result string
		reason string
		text   string
		data   bool
	}{
		{contract.Workflow2Done, `"all clean"`, "", "all clean\n\nFailed nodes (1): flaky", false},
		{contract.Workflow2Done, `{"fixed":3}`, "", "Workflow sweep finished.\n\nFailed nodes (1): flaky", true},
		{contract.Workflow2Done, `null`, "", "Workflow sweep finished.\n\nFailed nodes (1): flaky", false},
		{contract.Workflow2Failed, "", "TypeError: x is undefined", "Workflow sweep failed: TypeError: x is undefined\n\nFailed nodes (1): flaky", false},
	} {
		started := r.run(wf2OneShot)
		r.nodeStart(started.Run, "f", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Label = "flaky" })
		r.nodeEnd(started.Run, "f", contract.Workflow2NodeFailed, "")
		if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 1, State: c.state, Result: c.result, Reason: c.reason}); problem != nil {
			t.Fatal(problem)
		}
		inputs := r.ownerInputs()
		got := inputs[len(inputs)-1]
		if got.Text != c.text || (got.Data != "") != c.data || got.Via.Run != started.Run || got.Via.Name != "sweep" {
			t.Errorf("%s %s: %q data %q via %+v", c.state, c.result, got.Text, got.Data, got.Via)
		}
		if status := r.status(started.Run); status.Run.State != c.state {
			t.Errorf("state %s, want %s", status.Run.State, c.state)
		}
		// A second end changes nothing and tells no one.
		before := len(r.ownerInputs())
		if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 1, State: contract.Workflow2Done}); problem != nil || len(r.ownerInputs()) != before {
			t.Errorf("a repeated end: %v", problem)
		}
	}
	started := r.run(wf2OneShot)
	if _, problem := r.s.Workflow2Post(r.ctx, r.owner, contract.Workflow2PostRequest{Run: started.Run, Text: "halfway", Data: `{"n":1}`}); problem != nil {
		t.Fatal(problem)
	}
	if inputs := r.ownerInputs(); inputs[len(inputs)-1].Text != "halfway" || inputs[len(inputs)-1].Via.Run != started.Run {
		t.Fatalf("a script's post: %+v", inputs[len(inputs)-1])
	}
	before := len(r.ownerInputs())
	for range 2 {
		if _, problem := r.s.Workflow2Post(r.ctx, r.owner, contract.Workflow2PostRequest{Run: started.Run, Key: "post-1", Text: "once"}); problem != nil {
			t.Fatal(problem)
		}
	}
	if got := len(r.ownerInputs()); got != before+1 {
		t.Fatalf("a script that starts again posted a keyed post %d times", got-before)
	}
}

func TestARunHoldsItsOwnersBoxAndItsModelsWhileLive(t *testing.T) {
	r := newWF2Rig(t)
	session, err := r.st.Session(r.ctx, r.child)
	if err != nil {
		t.Fatal(err)
	}
	models, err := r.s.AllowedModels(r.ctx, session)
	if err != nil || slices.Contains(models, crewDeepModel) {
		t.Fatalf("models before a run: %v %v", models, err)
	}
	started := r.run(wf2OneShot)
	if held := r.held(r.child); held.Count(contract.ResponsibilityWorkflow) != 1 || !held.NeedsBox() {
		t.Fatalf("a one-shot run does not hold its owner's box: %+v", held)
	}
	if models, err = r.s.AllowedModels(r.ctx, session); err != nil || !slices.Contains(models, crewDeepModel) {
		t.Fatalf("models with a run: %v %v", models, err)
	}
	if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 1, State: contract.Workflow2Done}); problem != nil {
		t.Fatal(problem)
	}
	if models, err = r.s.AllowedModels(r.ctx, session); err != nil || slices.Contains(models, crewDeepModel) {
		t.Fatalf("models after the run: %v %v", models, err)
	}
	if held := r.held(r.child); held.Count(contract.ResponsibilityWorkflow) != 0 {
		t.Fatalf("an ended run holds the box: %+v", held)
	}
}

func TestClosingTheOwnerStopsItsRuns(t *testing.T) {
	r := newWF2Rig(t)
	oneShot := r.run(wf2OneShot)
	persistent := r.run(wf2Inbox)
	if r.status(persistent.Run).Run.State != contract.Workflow2Idle {
		t.Fatal("the persistent run is not idle")
	}
	agent := r.nodeStart(oneShot.Run, "a1", contract.Workflow2Agent)
	plan, problem := r.s.SessionResponsibilities(r.ctx, ownerCaller, contract.SessionResponsibilitiesRequest{Session: r.child})
	if problem != nil {
		t.Fatal(problem)
	}
	var ended []string
	for _, item := range plan.Close.Ended {
		if item.Kind == contract.ResponsibilityWorkflow {
			ended = append(ended, item.ID)
		}
	}
	if !slices.Contains(ended, string(oneShot.Run)) || !slices.Contains(ended, string(persistent.Run)) {
		t.Fatalf("the close plan's ended runs: %v", ended)
	}
	if _, problem := r.s.SessionClose(r.ctx, ownerCaller, contract.SessionCloseRequest{Session: r.child}); problem != nil {
		t.Fatal(problem)
	}
	for _, id := range []contract.WorkflowRunID{oneShot.Run, persistent.Run} {
		if status := r.status(id); status.Run.State != contract.Workflow2Stopped {
			t.Fatalf("run %s after its owner closed: %+v", id, status.Run)
		}
	}
	if row, err := r.st.Agent(r.ctx, agent.Agent); err != nil || row.State != string(contract.TurnStopped) {
		t.Fatalf("the agent after its owner closed: %v %+v", err, row)
	}
}

// disconnect is the owner's box going away: its channel is gone.
func (r *wf2Rig) disconnect() {
	handle, ok := r.s.live.LookupSession(r.child)
	if !ok {
		r.t.Fatal("no session handle")
	}
	handle.Lock()
	handle.SetChannel(nil)
	handle.Unlock()
}

func TestASteerForAnIdleNamedAgentWaitsForItsNextTurn(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.nodeStart(started.Run, "idle-key", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "pr-1" })
	r.nodeEnd(started.Run, "idle-key", contract.Workflow2NodeDone, `"ok"`)
	r.nodeStart(started.Run, "busy-key", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name = "pr-2" })
	r.drain()
	steer := func(node, text string) *contract.Error {
		_, problem := r.s.Workflow2Steer(r.ctx, ownerCaller, contract.Workflow2SteerRequest{Run: started.Run, Node: node, Text: text})
		return problem
	}
	// Connected or not, the idle name's steers wait in the engine; the box hears nothing.
	if problem := steer("pr-1", "first"); problem != nil {
		t.Fatal(problem)
	}
	r.disconnect()
	if problem := steer("pr-1", "second"); problem != nil {
		t.Fatalf("steer an idle named agent with no box: %v", problem)
	}
	// A running node, by name or key, and every agent are live-only.
	for _, node := range []string{"pr-2", "busy-key", ""} {
		if problem := steer(node, "lost"); problem == nil || problem.Code != contract.ErrUnavailable {
			t.Fatalf("steer %q with no box: %v", node, problem)
		}
	}
	start := func(key string, queued bool) contract.Workflow2NodeStartResponse {
		t.Helper()
		return r.nodeStart(started.Run, key, contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Name, q.Queued = "pr-1", queued })
	}
	// A queued start is no turn yet; the start that runs takes them, oldest first, once.
	if got := start("next-key", true); len(got.Steers) != 0 {
		t.Fatalf("a queued start took %v", got.Steers)
	}
	if got := start("next-key", false); !slices.Equal(got.Steers, []string{"first", "second"}) {
		t.Fatalf("the next turn's steers: %v", got.Steers)
	}
	if got := start("other-key", false); len(got.Steers) != 0 {
		t.Fatalf("steers came twice: %v", got.Steers)
	}
	// A run's end drops what it still holds.
	r.nodeEnd(started.Run, "next-key", contract.Workflow2NodeDone, `"ok"`)
	r.nodeEnd(started.Run, "other-key", contract.Workflow2NodeDone, `"ok"`)
	if problem := steer("pr-1", "too late"); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: started.Run, Version: 1, State: contract.Workflow2Done}); problem != nil {
		t.Fatal(problem)
	}
	var left int
	if err := r.st.Read().QueryRowContext(r.ctx, "SELECT COUNT(*) FROM wf_steers").Scan(&left); err != nil || left != 0 {
		t.Fatalf("an ended run's steers: %v %d", err, left)
	}
}

func TestAClosingOwnerHearsNothingFromItsRuns(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.exec("UPDATE sessions SET state='closing' WHERE id=?", r.child)
	if _, problem := r.s.Workflow2Post(r.ctx, r.owner, contract.Workflow2PostRequest{Run: started.Run, Text: "anyone?"}); problem != nil {
		t.Fatal(problem)
	}
	if inputs := r.ownerInputs(); len(inputs) != 0 {
		t.Fatalf("a closing owner got %+v", inputs)
	}
}

// A box restart starts a running agent again in a new session file, and the node's progress then comes from that file.
func TestARestartedAgentsProgressComesFromItsNewFile(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	agent := r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	line := `{"type":"message","timestamp":"2026-12-10T21:36:00Z","message":{"role":"assistant","usage":{"input":12,"output":5},"content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{}}]}}` + "\n"
	write := func(path string, offset int64, lines int) {
		t.Helper()
		if _, problem := appendTranscript(r.s, r.ctx, r.owner, path, offset, strings.Repeat(line, lines)); problem != nil {
			t.Fatal(problem)
		}
	}
	calls := func() int {
		t.Helper()
		for _, node := range r.status(started.Run).Nodes {
			if node.Key == "a1" {
				return node.ToolCalls
			}
		}
		t.Fatal("no node a1")
		return 0
	}
	if err := r.st.AgentFile(r.ctx, r.child, agent.Agent, "agents/wf-1/a.jsonl", 0); err != nil {
		t.Fatal(err)
	}
	write("agents/wf-1/a.jsonl", 0, 3)
	if got := calls(); got != 3 {
		t.Fatalf("tool calls before the restart: %d", got)
	}
	again := r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	if !again.Restarted || again.Agent != agent.Agent {
		t.Fatalf("the restart: %+v", again)
	}
	if err := r.st.AgentFile(r.ctx, r.child, agent.Agent, "agents/wf-1/b.jsonl", 0); err != nil {
		t.Fatal(err)
	}
	write("agents/wf-1/b.jsonl", 0, 1)
	if got := calls(); got != 4 {
		t.Fatalf("tool calls after the restart: %d", got)
	}
	// The same start sent again changes nothing.
	if err := r.st.AgentFile(r.ctx, r.child, agent.Agent, "agents/wf-1/b.jsonl", 0); err != nil {
		t.Fatal(err)
	}
	write("agents/wf-1/b.jsonl", 0, 1)
	if got := calls(); got != 4 {
		t.Fatalf("tool calls after a repeated start: %d", got)
	}
}

// What a running node was sent comes back with its node_start when the box restarts it, until the node ends.
func TestARestartedNodeGetsItsSteersAgain(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.nodeStart(started.Run, "a1", contract.Workflow2Agent)
	r.nodeStart(started.Run, "a2", contract.Workflow2Agent)
	r.drain()
	steer := func(node, text string) {
		t.Helper()
		if _, problem := r.s.Workflow2Steer(r.ctx, ownerCaller, contract.Workflow2SteerRequest{Run: started.Run, Node: node, Text: text}); problem != nil {
			t.Fatal(problem)
		}
	}
	steer("a1", "only a1")
	steer("", "everyone")
	if got := r.nodeStart(started.Run, "a1", contract.Workflow2Agent); !got.Restarted || !slices.Equal(got.Steers, []string{"only a1", "everyone"}) {
		t.Fatalf("a1 restarted with %+v", got)
	}
	// A queued restart is no turn yet; the start that runs gets them, and so does a second restart.
	if got := r.nodeStart(started.Run, "a2", contract.Workflow2Agent, func(q *contract.Workflow2NodeStartRequest) { q.Queued = true }); len(got.Steers) != 0 {
		t.Fatalf("a queued restart got %v", got.Steers)
	}
	for range 2 {
		if got := r.nodeStart(started.Run, "a2", contract.Workflow2Agent); !slices.Equal(got.Steers, []string{"everyone"}) {
			t.Fatalf("a2 restarted with %+v", got)
		}
	}
	// A steer the box never got is not kept.
	r.disconnect()
	if _, problem := r.s.Workflow2Steer(r.ctx, ownerCaller, contract.Workflow2SteerRequest{Run: started.Run, Node: "a1", Text: "lost"}); problem == nil {
		t.Fatal("a steer with no box was taken")
	}
	r.nodeEnd(started.Run, "a1", contract.Workflow2NodeDone, `"ok"`)
	var left int
	if err := r.st.Read().QueryRowContext(r.ctx, "SELECT COUNT(*) FROM wf_node_steers WHERE node='a1'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("an ended node's steers: %v %d", err, left)
	}
	if got := r.nodeStart(started.Run, "a1", contract.Workflow2Agent); got.Restarted || len(got.Steers) != 0 {
		t.Fatalf("a node run again after it ended: %+v", got)
	}
}

// The start of a node's key, as status shows it, names the node for node, steer and stop.
func TestAKeysStartNamesItsNode(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	long := strings.Repeat("0123456789abcdef", 4)
	r.nodeStart(started.Run, long, contract.Workflow2Agent)
	r.nodeStart(started.Run, "012345ffff", contract.Workflow2Exec)
	r.drain()
	if out, problem := r.s.Workflow2Node(r.ctx, ownerCaller, contract.Workflow2NodeRequest{Run: started.Run, Key: long[:10]}); problem != nil || out.Detail != "do "+long {
		t.Fatalf("node by its key's start: %v %+v", problem, out)
	}
	if _, problem := r.s.Workflow2Node(r.ctx, ownerCaller, contract.Workflow2NodeRequest{Run: started.Run, Key: "012345"}); problem == nil || !strings.Contains(problem.Message, "give more of the key") {
		t.Fatalf("a start two keys share: %v", problem)
	}
	if _, problem := r.s.Workflow2Node(r.ctx, ownerCaller, contract.Workflow2NodeRequest{Run: started.Run, Key: "fedcba98"}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("a start no key has: %v", problem)
	}
	if _, problem := r.s.Workflow2Steer(r.ctx, ownerCaller, contract.Workflow2SteerRequest{Run: started.Run, Node: long[:10], Text: "hi"}); problem != nil {
		t.Fatal(problem)
	}
	if got, ok := r.boxGets().(contract.Workflow2Steer); !ok || got.Node != long {
		t.Fatalf("the box got %+v", got)
	}
}

// A session woken by its own run's post answers its parent with that turn's final response, as after a brief.
func TestARunsPostAnswersItsOwnersParent(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	if _, problem := r.s.Workflow2Post(r.ctx, r.owner, contract.Workflow2PostRequest{Run: started.Run, Text: "review: no bugs"}); problem != nil {
		t.Fatal(problem)
	}
	var kind, target, home string
	if err := r.st.Read().QueryRowContext(r.ctx, "SELECT d.reply_kind,d.reply_target_id,d.reply_home FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND e.type='post.created' ORDER BY d.seq DESC LIMIT 1", r.child).Scan(&kind, &target, &home); err != nil {
		t.Fatal(err)
	}
	if kind != string(contract.ReplyFinal) || target != string(r.lead) || !strings.Contains(home, "feed") {
		t.Fatalf("reply %s to %s in %s", kind, target, home)
	}
}

// dyna_workflows lists the session's live runs, and root's also names the inboxes whose items wait with no run.
func TestTheWorkflowSectionListsLiveRunsAndRootsOrphanInboxes(t *testing.T) {
	r := newWF2Rig(t)
	section := func(who contract.SessionID) string {
		t.Helper()
		got, problem := r.s.ContextSnapshot(r.ctx, asSession(who), contract.ContextSnapshotRequest{Section: contract.ContextWorkflows})
		if problem != nil {
			t.Fatal(problem)
		}
		if len(got.Sections) == 0 {
			return ""
		}
		return got.Sections[0].Text
	}
	if text := section(r.child); text != "" {
		t.Fatalf("with no runs: %q", text)
	}
	oneShot := r.run(wf2OneShot)
	r.nodeStart(oneShot.Run, "a1", contract.Workflow2Agent)
	if _, problem := r.s.Workflow2StatusLine(r.ctx, r.owner, contract.Workflow2StatusLineRequest{Run: oneShot.Run, Text: "looking token=" + strings.Repeat("a1", 12)}); problem != nil {
		t.Fatal(problem)
	}
	inbox := r.run(wf2Inbox)
	for _, text := range []string{"one", "two"} {
		if _, problem := r.s.Workflow2Send(r.ctx, ownerCaller, contract.Workflow2SendRequest{Room: r.room, Name: "reviews", Text: text}); problem != nil {
			t.Fatal(problem)
		}
	}
	// Both started in the same millisecond, so their order is the IDs', which are random.
	want := []string{string(inbox.Run) + " reviews: running; nodes 0 running, 0 done, 0 failed; inbox 2 waiting", string(oneShot.Run) + " sweep: running; nodes 1 running, 0 done, 0 failed; status: looking token=[masked]"}
	if text := section(r.child); !slices.Contains([]string{want[0] + "\n" + want[1], want[1] + "\n" + want[0]}, text) {
		t.Fatalf("owner's section:\n%s\nwant:\n%s", text, want)
	}
	if text := section(r.root); text != "" {
		t.Fatalf("root's section with no orphan inbox: %q", text)
	}
	if _, problem := r.s.Workflow2Stop(r.ctx, r.owner, contract.Workflow2StopRequest{Run: inbox.Run}); problem != nil {
		t.Fatal(problem)
	}
	if text := section(r.root); text != "inbox reviews: 2 waiting, no run" {
		t.Fatalf("root's section: %q", text)
	}
	if text := section(r.child); strings.Contains(text, "reviews") {
		t.Fatalf("a stopped run is still listed: %q", text)
	}
}
