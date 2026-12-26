//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

// A fake engine on the actual box socket. A request waits for the test's answer,
// so an agent dispatch can stay open across compute calls on the same channel.
type bootCall struct {
	method contract.Method
	body   json.RawMessage
	answer chan any
}

type bootFixture struct {
	boxStart
	t     *testing.T
	ctx   context.Context
	calls chan bootCall
	send  chan contract.BoxMessageBody
	ended chan error
}

func boot(t *testing.T) *bootFixture {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	b := &bootFixture{
		boxStart: boxStart{
			WorkspaceLayout: box.WorkspaceLayout{Home: t.TempDir(), RunDir: t.TempDir()}, listener: listener,
			errs: make(chan error, 4), stopComputer: func() error { return nil },
		},
		t: t, ctx: ctx, calls: make(chan bootCall), send: make(chan contract.BoxMessageBody, 8), ended: make(chan error, 1),
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(b.Home, "gitconfig"))
	socket := filepath.Join(b.RunDir, "engine/engine.sock")
	if err := os.MkdirAll(filepath.Dir(socket), 0700); err != nil {
		t.Fatal(err)
	}
	unix, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var connected atomic.Bool
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/git/test":
			w.WriteHeader(http.StatusAccepted)
		case "/v1/files":
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "from compute" || r.URL.Query().Get("name") != "new.txt" {
				t.Errorf("unexpected workspace upload: %q, %v", data, err)
			}
			_ = json.NewEncoder(w).Encode(contract.Attachment{Name: "new.txt"})
		case "/v1/box/channel":
			if connected.Swap(true) {
				http.Error(w, "closed", http.StatusForbidden)
				return
			}
			w.(http.Flusher).Flush()
			for {
				select {
				case <-r.Context().Done():
					return
				case msg, ok := <-b.send:
					if !ok {
						return
					}
					if err := json.NewEncoder(w).Encode(contract.BoxMessage{Body: msg}); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			}
		default:
			call := bootCall{method: contract.Method(strings.TrimPrefix(r.URL.Path, "/v1/")), answer: make(chan any, 1)}
			if err := json.NewDecoder(r.Body).Decode(&call.body); err != nil {
				t.Error(err)
				return
			}
			select {
			case b.calls <- call:
			case <-r.Context().Done():
				return
			}
			select {
			case answer := <-call.answer:
				_ = json.NewEncoder(w).Encode(answer)
			case <-r.Context().Done():
			}
		}
	})}
	go s.Serve(unix)
	t.Cleanup(func() { cancel(); s.Close() })
	client := NewClient(socket)
	go client.Run(ctx)
	go func() { b.ended <- b.serve(ctx, client) }()
	return b
}

func (b *bootFixture) take(method contract.Method, req any) chan any {
	b.t.Helper()
	select {
	case call := <-b.calls:
		if call.method != method {
			b.t.Fatalf("got %s: %s, want %s", call.method, call.body, method)
		}
		if req != nil {
			if err := json.Unmarshal(call.body, req); err != nil {
				b.t.Fatal(err)
			}
		}
		return call.answer
	case err := <-b.ended:
		b.t.Fatalf("box stopped before %s: %v", method, err)
	case <-b.ctx.Done():
		b.t.Fatalf("waiting for %s: %v", method, b.ctx.Err())
	}
	return nil
}

func (b *bootFixture) disconnect() {
	b.t.Helper()
	// A broken channel reconnects. A refused reconnect ends the box without an in-box Pi to signal exit.
	close(b.send)
	select {
	case err := <-b.ended:
		var rejected apiError
		if !errors.As(err, &rejected) || !strings.Contains(err.Error(), "403") {
			b.t.Fatalf("exit: %v", err)
		}
	case <-b.ctx.Done():
		b.t.Fatal("refused channel did not stop box")
	}
}

func TestComputeOnlyBoot(t *testing.T) {
	root, _, repo, _ := diffTestRepo(t)
	b := boot(t)
	if err := os.Symlink(root, filepath.Join(b.Home, "work")); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupState(filepath.Join(b.Home, "state/setup/repo"), setupDone); err != nil {
		t.Fatal(err)
	}
	var req contract.BoxHelloRequest
	reply := b.take(contract.MethodBoxHello, &req)
	if !req.ComputeOnly || !req.Conversations || req.Workspace == "" || !req.WaitForChannel || !req.CanHandoff {
		t.Fatalf("hello %+v", req)
	}
	wf := contract.BoxWorkflow2{Run: "wf", Name: "test", Version: 1, Script: `export const meta = {name:'test',profiles:['test']}
return await agent('do work')`, Profiles: []contract.WorkflowProfile{{Name: "test"}}}
	reply <- contract.BoxHelloResponse{ComputeOnly: true, Room: "room", Session: "ses", GitHub: true, Repos: []contract.BoxRepo{repo}, Workflows2: []contract.BoxWorkflow2{wf}, Transcripts: []contract.TranscriptFile{{Path: "old.jsonl", Bytes: 1}}}
	// Only once the channel is open can a restored workflow start a hosted agent.
	b.take(contract.MethodWorkflow2NodeStart, nil) <- contract.Workflow2NodeStartResponse{Agent: "a"}
	if info, err := os.Stat(filepath.Join(b.Home, "scratch")); err != nil || !info.IsDir() {
		t.Fatalf("no scratch folder: %v", err)
	}
	var dispatch contract.AgentDispatchRequest
	result := b.take(contract.MethodAgentDispatch, &dispatch)
	if dispatch.Workspace != req.Workspace || dispatch.Turn.ID != "a" || dispatch.Turn.Prompt != "do work" {
		t.Fatalf("agent dispatch %+v", dispatch)
	}
	for _, path := range []string{"/git/test", "/v1/messages", "/model/v1/responses", "/shell/run", "/dyna/", agySandboxPath, contract.GitHubAgyPath, contract.AgyExitPath} {
		want := http.StatusNotFound
		if path == "/git/test" {
			want = http.StatusAccepted
		}
		r, err := http.NewRequestWithContext(b.ctx, http.MethodPost, "http://"+b.listener.Addr().String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, res.StatusCode, want)
		}
	}
	b.send <- contract.ComputeCall{Workspace: req.Workspace, Turn: "main", ID: "context", Context: true}
	var prompt contract.ComputeAnswerRequest
	b.take(contract.MethodComputeAnswer, &prompt) <- contract.ComputeAnswerResponse{}
	if prompt.Error != nil || len(prompt.Context) != 3 || prompt.Context[1].Key != contract.ContextSkills || prompt.Context[1].Text == "" {
		t.Fatalf("missing skills: %d context sections, error %v", len(prompt.Context), prompt.Error)
	}
	b.send <- contract.AgentReady{ID: "a"}
	b.send <- contract.Workflow2Steer{Run: "wf", Text: "update"}
	var control contract.AgentControlRequest
	b.take(contract.MethodAgentControl, &control) <- contract.AgentControlResponse{}
	if control.ID != "a" || control.Text != "update" {
		t.Fatalf("steer %+v", control)
	}
	writer := contract.ToolScope{Worker: true, Agent: "a", Tools: contract.AgentTools}
	b.send <- contract.ComputeCall{Workspace: req.Workspace, Turn: "a", ID: "write", Scope: writer, Tool: &contract.ToolRequest{
		Turn: "a", Call: "write", Tool: "write", Args: json.RawMessage(`{"path":"new.txt","content":"from compute"}`),
	}}
	var answer contract.ComputeAnswerRequest
	b.take(contract.MethodComputeAnswer, &answer) <- contract.ComputeAnswerResponse{}
	if answer.Workspace != req.Workspace || answer.Tool == nil || answer.Tool.IsError || answer.Tool.Error != "" {
		t.Fatalf("answer %+v, tool %+v", answer, answer.Tool)
	}
	// The agent's command gets its own socket and the build lock's shims, not the session's job server.
	args, _ := json.Marshal(map[string]string{"command": `test -S "$DYNA_SOCKET" && echo "${PATH%%:*}"`})
	b.send <- contract.ComputeCall{Workspace: req.Workspace, Turn: "a", ID: "scoped", Scope: writer, Tool: &contract.ToolRequest{
		Turn: "a", Call: "scoped", Tool: "bash", Args: args,
	}}
	var scoped contract.ComputeAnswerRequest
	b.take(contract.MethodComputeAnswer, &scoped) <- contract.ComputeAnswerResponse{}
	if scoped.Tool == nil || len(scoped.Tool.Content) == 0 || strings.TrimSpace(scoped.Tool.Content[0].Text) != filepath.Join(b.Home, "pi/build-lock") {
		t.Fatalf("agent bash: %v, tool %+v", scoped.Error, scoped.Tool)
	}
	// A session command uses the same checkout, without a shell HTTP endpoint.
	b.send <- contract.ComputeCall{Workspace: req.Workspace, Turn: "main", ID: "bash", Tool: &contract.ToolRequest{
		Turn: "main", Call: "bash", Tool: "bash", Args: json.RawMessage(`{"command":"cat new.txt"}`),
	}}
	var command contract.ComputeAnswerRequest
	b.take(contract.MethodComputeAnswer, &command) <- contract.ComputeAnswerResponse{}
	if command.Tool == nil || !strings.Contains(string(command.Tool.Structured), "from compute") {
		t.Fatalf("session bash: %v, tool %+v", command.Error, command.Tool)
	}
	result <- contract.AgentDispatchResponse{Result: &contract.AgentEndedRequest{ID: "a", Outcome: contract.TurnCompleted, Final: "done"}}
	b.take(contract.MethodWorkflow2NodeEnd, nil) <- contract.Workflow2NodeEndResponse{}
	var end contract.Workflow2EndedRequest
	b.take(contract.MethodWorkflow2Ended, &end) <- contract.Workflow2EndedResponse{}
	if end.State != contract.Workflow2Done || !strings.Contains(end.Result, "done") {
		t.Fatalf("workflow %+v", end)
	}
	// An out-of-place legacy message cannot start a harness or stop the workspace.
	b.send <- contract.Compact{Turn: "old"}
	b.send <- contract.SaveDiff{Name: "test"}
	var saved contract.DiffSavedRequest
	b.take(contract.MethodDiffSaved, &saved) <- contract.DiffSavedResponse{}
	if saved.Files != 1 || !strings.Contains(read(t, saved.File), "+from compute") {
		t.Fatalf("diff %+v", saved)
	}
	for _, name := range []string{"sessions", "models.json", "mcp.json", "workflow-mcp", "workflow-mcp-read"} {
		if _, err := os.Stat(filepath.Join(b.Home, "pi", name)); !os.IsNotExist(err) {
			t.Errorf("unexpected native file %s: %v", name, err)
		}
	}
	b.disconnect()
}

// The run ended after hello, before this box could rejoin it. Keep the result available to the job tool
// without waking the session a second time.
func TestComputeBootRestoresHostJob(t *testing.T) {
	b := boot(t)
	var hello contract.BoxHelloRequest
	reply := b.take(contract.MethodBoxHello, &hello)
	if !hello.HostJobs {
		t.Fatal("hello did not request host jobs")
	}
	h := contract.BoxHostJob{Job: "job_1f3a9c0b7d42", Host: "h", Command: "make", Description: "Build", ClientID: "original", Cwd: "repo", Timeout: 900, Started: time.Now().Add(-time.Minute)}
	reply <- contract.BoxHelloResponse{ComputeOnly: true, Room: "room", Session: "ses", HostJobs: []contract.BoxHostJob{h}}
	var req contract.HostexecRunRequest
	finish := b.take(contract.MethodHostexecRun, &req)
	want := contract.HostexecRunRequest{Host: h.Host, Job: h.Job, ClientID: h.ClientID, Command: h.Command, Description: h.Description, Cwd: h.Cwd, Timeout: 900000}
	if req != want {
		t.Fatalf("rejoin %+v, want %+v", req, want)
	}
	finish <- contract.HostexecRunResponse{Notified: true, Operation: contract.Operation{
		ID: "op_1", Kind: "hostexec.run", State: contract.OpDone,
		Args:   contract.HostexecRunArgs{Host: h.Host, Room: "room", Argv: []string{h.Command}, Grant: "grant", Timeout: req.Timeout},
		Result: &contract.OpResult{ExitCode: 3, Output: "build failed\n"},
	}}
	var end contract.ShellJobEndedRequest
	b.take(contract.MethodShellJobEnded, &end) <- contract.ShellJobEndedResponse{}
	if end.Job != h.Job || !end.Silent || end.ExitCode != 3 || end.Tail != "build failed\n" {
		t.Fatalf("end %+v", end)
	}
	b.send <- contract.ComputeCall{Workspace: hello.Workspace, Turn: "main", ID: "output", Tool: &contract.ToolRequest{
		Turn: "main", Call: "output", Tool: "job", Args: json.RawMessage(`{"action":"output","job":"job_1f3a9c0b7d42"}`),
	}}
	var answer contract.ComputeAnswerRequest
	b.take(contract.MethodComputeAnswer, &answer) <- contract.ComputeAnswerResponse{}
	if answer.Tool == nil || !strings.Contains(string(answer.Tool.Structured), "build failed") {
		t.Fatalf("job output: %v, tool %+v", answer.Error, answer.Tool)
	}
	b.disconnect()
}

func TestComputeSetupFailure(t *testing.T) {
	b := boot(t)
	b.take(contract.MethodBoxHello, nil) <- contract.BoxHelloResponse{ComputeOnly: true, Repos: []contract.BoxRepo{{Name: "repo", Cache: filepath.Join(t.TempDir(), "missing")}}}
	var notice contract.BoxNoticeRequest
	b.take(contract.MethodBoxNotice, &notice) <- contract.BoxNoticeResponse{}
	if err := <-b.ended; err == nil || !strings.Contains(err.Error(), "repository setup") || !strings.Contains(notice.Text, err.Error()) {
		t.Fatalf("setup: %v, notice %q", err, notice.Text)
	}
}

func TestComputeAgentRefusesLocalDispatch(t *testing.T) {
	agents := NewAgents(t.Context(), AgentsConfig{Engine: newAgentRecorder()})
	ended := agents.Do(t.Context(), contract.AgentTurn{ID: "a"}, nil)
	if ended.Outcome != contract.TurnFailed || !ended.Abandoned || !strings.Contains(ended.Error, "compute-only") {
		t.Fatalf("agent %+v", ended)
	}
}

func TestBoxRejectsLegacyAgyHello(t *testing.T) {
	for _, hello := range []contract.BoxHelloResponse{{Harness: contract.HarnessAgy}, {ComputeOnly: true, Agy: &contract.BoxAgy{}}} {
		b := boot(t)
		b.take(contract.MethodBoxHello, nil) <- hello
		select {
		case err := <-b.ended:
			if err == nil || !strings.Contains(err.Error(), "legacy agy") {
				t.Fatalf("exit: %v", err)
			}
		case <-b.ctx.Done():
			t.Fatal("box accepted a legacy hello")
		}
	}
}
