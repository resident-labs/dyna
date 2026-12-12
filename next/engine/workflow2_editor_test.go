package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/store"
)

// Exercise the web mux with two devices and a real service. A graph reader must never get the source by loading the graph.
func TestWorkflowEditorRequiresTerminalScopeAndReadsSourceOnDemand(t *testing.T) {
	r := newWF2Rig(t)
	const script = wf2OneShot + "// private-source-marker  \r\n"
	started := r.run(script)
	web, err := api.NewWeb(api.New(boxService{Service: r.s}, nil), "127.0.0.1:7790", nil, r.now, r.st)
	if err != nil {
		t.Fatal(err)
	}
	for device, scopes := range map[string][]contract.Scope{"reader": {contract.ScopeRead, contract.ScopeOperate, contract.ScopeAdmin}, "editor": {contract.ScopeTerminal}} {
		if err := r.st.CreateDevice(r.ctx, store.Device{ID: device, TokenHash: sha256.Sum256([]byte(device)), PairedAt: r.now(), LastSeenAt: r.now(), ExpiresAt: r.now().Add(store.DeviceLife), Scopes: scopes}); err != nil {
			t.Fatal(err)
		}
	}
	post := func(device, method string, req any, want int) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		const origin = "http://dyna.localhost:7790"
		request := httptest.NewRequest(http.MethodPost, origin+"/v1/workflow."+method, bytes.NewReader(body))
		request.Header.Set("Origin", origin)
		request.AddCookie(&http.Cookie{Name: "dyna_device", Value: device})
		out := httptest.NewRecorder()
		web.ServeHTTP(out, request)
		if out.Code != want || (method != "script" || want != http.StatusOK) && strings.Contains(out.Body.String(), "private-source-marker") {
			t.Fatalf("%s workflow.%s: %d %s", device, method, out.Code, out.Body)
		}
		return out
	}
	read := contract.Workflow2ScriptRequest{Run: started.Run}
	edit := contract.Workflow2ApplyRequest{Run: started.Run, Script: script + "// edited\n", Version: 1}
	post("reader", "script", read, http.StatusForbidden)
	post("reader", "apply", edit, http.StatusForbidden)
	post("reader", "list", contract.Workflow2ListRequest{Room: r.room}, http.StatusOK)
	post("reader", "status", contract.Workflow2StatusRequest{Run: started.Run}, http.StatusOK)
	got := post("editor", "script", read, http.StatusOK)
	var snapshot contract.Workflow2ScriptResponse
	if err := json.Unmarshal(got.Body.Bytes(), &snapshot); err != nil || snapshot.Script != script || snapshot.Version != 1 || snapshot.State != contract.Workflow2Running || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("source: %v %+v %v", err, snapshot, got.Header())
	}
	edit.Restart = true
	if w := post("editor", "apply", edit, http.StatusConflict); !strings.Contains(w.Body.String(), `"code":"conflict"`) {
		t.Fatalf("state mismatch: %s", w.Body)
	}
	edit.Restart = false
	applied := post("editor", "apply", edit, http.StatusOK)
	var next contract.Workflow2RunResponse
	if err := json.Unmarshal(applied.Body.Bytes(), &next); err != nil || next.Run != started.Run || next.Version != 2 {
		t.Fatalf("apply: %v %+v", err, next)
	}
	if w := post("editor", "apply", edit, http.StatusConflict); !strings.Contains(w.Body.String(), `"code":"stale"`) {
		t.Fatalf("replayed edit: %s", w.Body)
	}
}

func TestWorkflowEditorContinuesInTheSameBoxAndRestartsOnlyOnRequest(t *testing.T) {
	r := newWF2Rig(t)
	const args = `{"limit":3}`
	started, problem := r.s.Workflow2Run(r.ctx, r.owner, contract.Workflow2RunRequest{Script: wf2Inbox, Args: args})
	if problem != nil {
		t.Fatal(problem)
	}
	id := started.Run
	read := contract.Workflow2ScriptRequest{Run: id}
	snapshot, problem := r.s.Workflow2Script(r.ctx, ownerCaller, read)
	if problem != nil || snapshot.State != contract.Workflow2Idle {
		t.Fatalf("read: %+v %v", snapshot, problem)
	}
	// Idle -> running is still live. An inbox item and a completed agent must survive both edits.
	sent, problem := r.s.Workflow2Send(r.ctx, r.owner, contract.Workflow2SendRequest{Name: "reviews", Text: "item"})
	if problem != nil {
		t.Fatal(problem)
	}
	first := r.nodeStart(id, "agent", contract.Workflow2Agent)
	r.nodeEnd(id, "agent", contract.Workflow2NodeDone, `"cached"`)
	r.drain()
	edit := contract.Workflow2ApplyRequest{Run: id, Version: snapshot.Version, Script: wf2Inbox + "// edited\n"}
	apply := func(version int) {
		t.Helper()
		updated, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, edit)
		if problem != nil || updated.Run != id || updated.Version != version {
			t.Fatalf("apply: %+v %v", updated, problem)
		}
		start := r.boxGets().(contract.Workflow2Start).Run
		if start.Run != id || start.Version != version || start.Script != edit.Script || start.Args != args || !start.Inbox {
			t.Fatalf("sent to box: %+v", start)
		}
	}
	apply(2)
	edit.Version = 2
	if got, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); problem != nil || got.Version != 2 || len(r.channel.Agents()) != 0 {
		t.Fatalf("unchanged live script dispatched again: %+v %v", got, problem)
	}
	if _, problem := r.s.Workflow2Ended(r.ctx, r.owner, contract.Workflow2EndedRequest{Run: id, Version: 2, State: contract.Workflow2Done, Result: `"done"`}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); problem == nil || problem.Code != contract.ErrConflict {
		t.Fatalf("live edit when run ended: %v", problem)
	}
	if got, problem := r.s.Workflow2Script(r.ctx, ownerCaller, read); problem != nil || got.State != contract.Workflow2Done || got.Version != 2 || got.Script != edit.Script {
		t.Fatalf("ended run: %+v %v", got, problem)
	}
	edit.Restart = true
	apply(3)
	if _, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); problem == nil || problem.Code != contract.ErrStale {
		t.Fatalf("replayed restart: %v", problem)
	}
	if got := r.status(id).Run; got.Session != r.child || got.Result != "" || got.Version != 3 || got.State != contract.Workflow2Running {
		t.Fatalf("reopened run: %+v", got)
	}
	if got := r.nodeStart(id, "agent", contract.Workflow2Agent); got.Agent != first.Agent || got.Result != `"cached"` {
		t.Fatalf("lost agent cache: %+v", got)
	}
	if got, problem := r.s.Workflow2Take(r.ctx, r.owner, contract.Workflow2TakeRequest{Run: id, Max: 1}); problem != nil || len(got.Items) != 1 || got.Items[0].ID != sent.Item {
		t.Fatalf("lost inbox: %+v %v", got, problem)
	}
}

func TestWorkflowEditorCannotCreateImpersonateOrBypassValidation(t *testing.T) {
	r := newWF2Rig(t)
	started := r.run(wf2OneShot)
	r.drain()
	edit := contract.Workflow2ApplyRequest{Run: started.Run, Version: 1, Script: wf2OneShot + "// new\n"}
	for _, caller := range []contract.Principal{r.owner, asSession(r.root), {Kind: contract.PrincipalEngine}} {
		if got, problem := r.s.Workflow2Script(r.ctx, caller, contract.Workflow2ScriptRequest{Run: started.Run}); problem == nil || problem.Code != contract.ErrForbidden || got.Script != "" {
			t.Fatalf("%v read: %+v %v", caller, got, problem)
		}
		if _, problem := r.s.Workflow2Apply(r.ctx, caller, edit); problem == nil || problem.Code != contract.ErrForbidden {
			t.Fatalf("%v edit: %v", caller, problem)
		}
	}
	for _, script := range []string{"", wf2Inbox, strings.Replace(wf2Inbox, "reviews", "sweep", 1), strings.Replace(wf2OneShot, "fast", "unknown", 1), strings.Repeat("x", workflowScriptBytes+1)} {
		if _, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, contract.Workflow2ApplyRequest{Run: started.Run, Version: 1, Script: script}); problem == nil || problem.Code != contract.ErrInvalid {
			t.Fatalf("invalid script (%d bytes): %v", len(script), problem)
		}
	}
	if _, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, contract.Workflow2ApplyRequest{Script: wf2OneShot, Version: 1, Restart: true}); problem == nil || problem.Code != contract.ErrNotFound {
		t.Fatalf("missing run: %v", problem)
	}
	if _, problem := r.s.RoomPause(r.ctx, ownerCaller, contract.RoomPauseRequest{Room: r.room, Paused: true}); problem != nil {
		t.Fatal(problem)
	}
	if _, problem := r.s.Workflow2Apply(r.ctx, ownerCaller, edit); problem == nil || problem.Code != contract.ErrConflict || !strings.Contains(problem.Message, "resume") {
		t.Fatalf("paused room: %v", problem)
	}
	if got, err := r.st.Workflow2Run(r.ctx, started.Run); err != nil || got.Version != 1 || got.Script != wf2OneShot || len(r.channel.Agents()) != 0 {
		t.Fatalf("refused edit changed the run or dispatched to its box: %+v, %v", got, err)
	}
}
