package sandboxmcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
)

func postRPC(t *testing.T, h http.Handler, body map[string]any) mcphttp.Response {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/sandbox-agy/", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp mcphttp.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	return resp
}

func callTool(t *testing.T, h http.Handler, name string, args map[string]any) Result {
	t.Helper()
	resp := postRPC(t, h, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	})
	if resp.Error != nil {
		t.Fatalf("rpc error: %+v", resp.Error)
	}
	var out Result
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode result: %v (%s)", err, resp.Result)
	}
	return out
}

func newTestServer(t *testing.T) (string, *shell.Server, *Server) {
	t.Helper()
	dir := t.TempDir()
	jobs := shell.New(shell.Config{
		After:   time.After,
		Report:  func(contract.ShellJobEndedRequest) error { return nil },
		Running: func(contract.ShellJobRunningRequest) error { return nil },
	})
	t.Cleanup(jobs.Close)
	return dir, jobs, New(compute.Tools(compute.New(jobs).Bind(contract.ToolScope{Dir: dir}), false, nil), func() contract.TurnID { return "turn_a" })
}

func TestInitializeAndToolsListWithinAgyLimit(t *testing.T) {
	_, _, srv := newTestServer(t)

	initResp := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}

	listResp := postRPC(t, srv, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
	})
	if listResp.Error != nil {
		t.Fatalf("tools/list error: %+v", listResp.Error)
	}
	var list struct {
		Tools []Tool `json:"tools"`
	}
	if err := json.Unmarshal(listResp.Result, &list); err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(list.Tools))
	for i, tool := range list.Tools {
		names[i] = tool.Name
		encoded, err := json.Marshal(tool)
		if err != nil {
			t.Fatal(err)
		}
		// agy silently drops MCP tool declarations over ~1.8 KB.
		if len(encoded) >= 1800 {
			t.Errorf("tool %s declaration is %d bytes (>= 1800)", tool.Name, len(encoded))
		}
	}
	want := []string{"read", "write", "edit", "bash", "job"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestFileToolsWriteReadEdit(t *testing.T) {
	dir, _, srv := newTestServer(t)

	out := callTool(t, srv, "write", map[string]any{
		"path":    "sub/hello.txt",
		"content": "line one\nline two\nline three\n",
	})
	if out.IsError {
		t.Fatalf("write failed: %+v", out)
	}

	out = callTool(t, srv, "read", map[string]any{
		"path":   "sub/hello.txt",
		"offset": 2,
		"limit":  1,
	})
	if out.IsError || len(out.Content) == 0 || !strings.Contains(out.Content[0].Text, "line two") || len(out.StructuredContent) != 0 {
		t.Fatalf("read failed: %+v", out)
	}

	out = callTool(t, srv, "edit", map[string]any{
		"path": "sub/hello.txt",
		"edits": []map[string]any{
			{"oldText": "line two", "newText": "line TWO"},
		},
	})
	if out.IsError {
		t.Fatalf("edit failed: %+v", out)
	}

	got, err := os.ReadFile(filepath.Join(dir, "sub/hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "line one\nline TWO\nline three\n" {
		t.Fatalf("file content = %q", got)
	}
}

// Exercise compute's real PiG tool.Execute. PiG intentionally returns the
// first text block again as a JSON string for its own codemode scripts.
// Vibe's MCP client requires an object or no structuredContent at all.
func TestReadTextMCPContract(t *testing.T) {
	dir, _, srv := newTestServer(t)
	for _, tc := range []struct{ name, body string }{
		{"notes.txt", "hello <world>\nsecond line"}, {"empty.txt", ""},
	} {
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.body), 0600); err != nil {
			t.Fatal(err)
		}
		args, _ := json.Marshal(map[string]string{"path": tc.name})
		native := srv.tools[0].Run(t.Context(), contract.ToolRequest{Turn: "turn_a", Call: "native", Tool: "read", Args: args})
		var text string
		if err := json.Unmarshal(native.Structured, &text); err != nil || text != tc.body {
			t.Fatal("expected native PiG string", err, text)
		}
		out := callTool(t, srv, "read", map[string]any{"path": tc.name})
		if out.IsError || len(out.Content) != 1 || out.Content[0].Type != "text" || out.Content[0].Text != tc.body || len(out.StructuredContent) != 0 {
			t.Fatalf("invalid MCP read result: %+v", out)
		}
	}
}

func TestReadImageSendsPixelsOnce(t *testing.T) {
	dir, _, srv := newTestServer(t)
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.png"), data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	out := callTool(t, srv, "read", map[string]any{"path": "sample.png"})
	encoded := base64.StdEncoding.EncodeToString(data.Bytes())
	want := Content{Type: "image", MimeType: "image/png", Data: encoded}
	if out.IsError || len(out.Content) != 2 || out.Content[1] != want ||
		out.Content[0].Type != "text" || !strings.Contains(out.Content[0].Text, "image/png") {
		t.Fatalf("unexpected image read: %+v", out)
	}
	if bytes.Contains(out.StructuredContent, []byte(encoded)) {
		t.Fatal("structuredContent repeats the native image data")
	}
	capture := func() acp.Sandbox { return acp.Sandbox{Vision: func() bool { return false }} }
	srv.capture.Store(&capture)
	if denied := callTool(t, srv, "read", map[string]any{"path": "sample.png"}); !denied.IsError || len(denied.Content) != 1 || denied.Content[0].Type != "text" || len(denied.StructuredContent) != 0 {
		t.Fatal("image reached an unsupported model")
	}
}

func TestBashAndJobTools(t *testing.T) {
	dir, _, srv := newTestServer(t)

	// Bash runs in workdir by default and formats with shell.FormatResult.
	out := callTool(t, srv, "bash", map[string]any{"command": "pwd"})
	if out.IsError || len(out.Content) == 0 {
		t.Fatalf("bash failed: %+v", out)
	}
	if !strings.Contains(out.Content[0].Text, dir) || !strings.Contains(out.Content[0].Text, "exit 0") {
		t.Fatalf("bash output = %q", out.Content[0].Text)
	}

	// Job list returns the finished job.
	listOut := callTool(t, srv, "job", map[string]any{"action": "list"})
	if listOut.IsError || len(listOut.Content) == 0 || !strings.Contains(listOut.Content[0].Text, "pwd") {
		t.Fatalf("job list = %+v", listOut)
	}

	// Sleep-only command is refused by box/shell.
	sleepOut := callTool(t, srv, "bash", map[string]any{"command": "sleep 5"})
	if !sleepOut.IsError {
		t.Fatalf("sleep-only command was not refused: %+v", sleepOut)
	}

	// Unknown tool returns an error result.
	unk := callTool(t, srv, "nope", map[string]any{})
	if !unk.IsError || !strings.Contains(unk.Content[0].Text, "Unknown tool") {
		t.Fatalf("unknown tool = %+v", unk)
	}
}

func TestBashStepsAside(t *testing.T) {
	_, jobs, srv := newTestServer(t)

	// Start a long command and step aside on an owner interrupt.
	done := make(chan Result, 1)
	go func() {
		done <- callTool(t, srv, "bash", map[string]any{"command": "echo start; sleep 30"})
	}()
	time.Sleep(150 * time.Millisecond)
	jobs.StepAside(contract.Interrupt{Kind: contract.InterruptOwner})

	res := <-done
	if res.IsError || len(res.Content) == 0 {
		t.Fatalf("bash step-aside failed: %+v", res)
	}
	if !strings.Contains(res.Content[0].Text, shell.SteppedNote) {
		t.Fatalf("expected stepped note, got %q", res.Content[0].Text)
	}
	var parsed shell.Result
	if err := json.Unmarshal(res.StructuredContent, &parsed); err != nil {
		t.Fatal(err)
	}
	if !parsed.Running || parsed.Job == "" {
		t.Fatalf("expected running job, got %+v", parsed)
	}

	// Stop the background job cleanly.
	stopOut := callTool(t, srv, "job", map[string]any{"action": "stop", "job": string(parsed.Job)})
	if stopOut.IsError {
		t.Fatalf("job stop failed: %+v", stopOut)
	}
}

func TestInvalidToolInputHints(t *testing.T) {
	_, _, srv := newTestServer(t)

	out := callTool(t, srv, "write", map[string]any{
		"path":    "file.txt",
		"content": "hello world\n",
	})
	if out.IsError {
		t.Fatalf("write failed: %+v", out)
	}

	wantEditHint := `Expected: {"path": "...", "edits": [{"oldText": "...", "newText": "..."}]}`

	for _, tc := range []struct {
		name       string
		tool       string
		args       map[string]any
		wantPrefix string
		wantHint   string
	}{
		{
			name:       "edit flat old_string/new_string",
			tool:       "edit",
			args:       map[string]any{"path": "file.txt", "old_string": "hello", "new_string": "hi"},
			wantPrefix: "edits: missing",
			wantHint:   wantEditHint,
		},
		{
			name:       "edit snake_case old_text/new_text",
			tool:       "edit",
			args:       map[string]any{"path": "file.txt", "edits": []map[string]any{{"old_text": "hello", "new_text": "hi"}}},
			wantPrefix: "edits.0.oldText: missing",
			wantHint:   wantEditHint,
		},
		{
			name:       "edit wrong edits element type",
			tool:       "edit",
			args:       map[string]any{"path": "file.txt", "edits": []any{false}},
			wantPrefix: "edits.0: expected object, got boolean",
			wantHint:   wantEditHint,
		},
		{
			name:       "bash wrong field name",
			tool:       "bash",
			args:       map[string]any{"cmd": "echo hi"},
			wantPrefix: "command: missing",
		},
		{
			name:       "job invalid action",
			tool:       "job",
			args:       map[string]any{"action": "kill", "id": "job_1"},
			wantPrefix: "action: expected one of [\"output\",\"stop\",\"list\"]",
		},
		{
			name:       "job missing job field",
			tool:       "job",
			args:       map[string]any{"action": "output", "id": "job_1"},
			wantPrefix: "job is required for output and stop (fields: action, job)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, srv, tc.tool, tc.args)
			if !res.IsError || len(res.Content) == 0 {
				t.Fatalf("got %+v, want error result", res)
			}
			text := res.Content[0].Text
			if !strings.Contains(text, tc.wantPrefix) {
				t.Fatalf("error %q missing %q", text, tc.wantPrefix)
			}
			if tc.wantHint != "" && !strings.HasSuffix(text, "\n"+tc.wantHint) {
				t.Fatalf("error %q missing trailing hint %q", text, tc.wantHint)
			}
		})
	}

	// Non-shape edit errors (not found, ENOENT) keep their original message without the shape hint.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{
			name: "edit oldText not found",
			args: map[string]any{"path": "file.txt", "edits": []map[string]any{{"oldText": "missing", "newText": "x"}}},
		},
		{
			name: "edit missing file",
			args: map[string]any{"path": "nope.txt", "edits": []map[string]any{{"oldText": "hello", "newText": "x"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callTool(t, srv, "edit", tc.args)
			if !res.IsError || len(res.Content) == 0 {
				t.Fatalf("got %+v, want error result", res)
			}
			if strings.Contains(res.Content[0].Text, wantEditHint) {
				t.Fatalf("non-shape error unexpectedly got shape hint: %q", res.Content[0].Text)
			}
		})
	}
}

// Each MCP call reaches the executor as the model's own call with an ID of its own, which a command it runs carries.
func TestEachCallHasItsOwnID(t *testing.T) {
	var calls []contract.ToolRequest
	srv := New(compute.Tools(recordCalls(func(req contract.ToolRequest) { calls = append(calls, req) }), false, nil), func() contract.TurnID { return "turn_a" })
	callTool(t, srv, "read", map[string]any{"path": "a.txt"})
	callTool(t, srv, "read", map[string]any{"path": "a.txt"})
	if len(calls) != 2 || calls[0].Call == "" || calls[0].Root != calls[0].Call || calls[1].Call == calls[0].Call || calls[0].Turn != "turn_a" {
		t.Fatalf("calls %+v", calls)
	}
}

type recordCalls func(contract.ToolRequest)

func (r recordCalls) Call(_ context.Context, req contract.ToolRequest) contract.ToolResult {
	r(req)
	return contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: "ok"}}}
}

// An agent's server declares only the tools its grant names, says so, and runs no other: a call of another never reaches
// its dispatcher.
func TestAnAgentsServerDeclaresItsGrant(t *testing.T) {
	var calls []contract.ToolRequest
	srv := New(compute.Tools(recordCalls(func(req contract.ToolRequest) { calls = append(calls, req) }), false, contract.AgentReadOnlyTools), func() contract.TurnID { return "turn_a" })
	for _, tool := range []string{"write", "bash", "post"} {
		if out := callTool(t, srv, tool, map[string]any{}); !out.IsError || out.Content[0].Text != "Unknown tool. Valid tools: read, grep, find, ls" {
			t.Fatalf("%s: %+v", tool, out)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("ungranted calls reached the dispatcher: %+v", calls)
	}
	var names []string
	for _, tool := range srv.Tools() {
		names = append(names, tool.Name)
	}
	if !slices.Equal(names, contract.AgentReadOnlyTools) {
		t.Fatalf("declared %v", names)
	}
}

// The transcript shows a call the server refused for its arguments, as a failed one.
func TestARefusedCallIsInTheTranscript(t *testing.T) {
	_, _, srv := newTestServer(t)
	var started, finished []string
	capture := func() acp.Sandbox {
		return acp.Sandbox{
			Start: func(req contract.ToolRequest) bool { started = append(started, string(req.Args)); return true },
			Finish: func(_ contract.ToolRequest, result contract.ToolResult) {
				if result.IsError && len(result.Content) == 1 {
					finished = append(finished, result.Content[0].Text)
				}
			},
		}
	}
	srv.capture.Store(&capture)
	out := callTool(t, srv, "bash", map[string]any{"cmd": "ls"})
	if !out.IsError || !slices.Equal(started, []string{`{"cmd":"ls"}`}) || len(finished) != 1 || finished[0] != out.Content[0].Text {
		t.Fatalf("answer %+v, started %q, finished %q", out, started, finished)
	}
}

func TestFailedScriptKeepsImagesAndDetailsInMirror(t *testing.T) {
	var tool compute.Tool
	tool.Name = "exec"
	tool.Parameters = json.RawMessage("{\"type\":\"object\"}")
	tool.Run = func(context.Context, contract.ToolRequest) contract.ToolResult {
		return contract.ToolResult{IsError: true, Details: json.RawMessage("{}"), Content: []contract.ToolContent{{Type: "text", Text: "failed"}, {Type: "image", MimeType: "image/png", Data: "pixels"}}}
	}
	var got contract.ToolResult
	wire, _ := new(Server).call(t.Context(), tool, contract.ToolRequest{Turn: "turn", Tool: "exec"}, acp.Sandbox{
		SendImage: func(context.Context, string, string) (string, error) { return "sent", nil },
		Finish:    func(_ contract.ToolRequest, r contract.ToolResult) { got = r },
	})
	if !wire.IsError || len(wire.Content) != 2 || wire.Content[1].Text != "sent" || !got.IsError || len(got.Content) != 2 || got.Content[1].Data != "pixels" || len(got.Details) == 0 {
		t.Fatalf("wire=%+v mirror=%+v", wire, got)
	}
}
