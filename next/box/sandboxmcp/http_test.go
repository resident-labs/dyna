package sandboxmcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/mcphttp"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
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
	return dir, jobs, New(dir, jobs)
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
	if out.IsError || len(out.Content) == 0 || !strings.Contains(out.Content[0].Text, "line two") {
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

func TestBashStepsAsideAndOutputReaderResetsPerTurn(t *testing.T) {
	dir := t.TempDir()
	jobs := shell.New(shell.Config{
		After:   time.After,
		Report:  func(contract.ShellJobEndedRequest) error { return nil },
		Running: func(contract.ShellJobRunningRequest) error { return nil },
	})
	defer jobs.Close()
	srv := New(dir, jobs)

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
	srv.ResetTurn()
}
