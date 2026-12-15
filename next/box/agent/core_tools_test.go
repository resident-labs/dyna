package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestOpenProviderAgentCoreModeRemovesStaleMCPAndKeepsNarrowerTools(t *testing.T) {
	ctx := t.Context()
	ghServer := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "1"}, nil)
	mcp.AddTool(ghServer, &mcp.Tool{Name: "get_issue", Description: "Read issue"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "issue-1"}}}, nil, nil
	})
	ghHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return ghServer }, &mcp.StreamableHTTPOptions{Stateless: true})
	for _, tc := range []struct {
		name      string
		tools     []string
		wantTools []string
		wantMCP   bool
	}{
		// Pre-cutover read-only GitHub MCP is preserved for bash-less read_only workflow agents
		// until PR 6 replaces it with github_read.
		{"read_only", contract.AgentReadOnlyTools, []string{"find", "grep", "ls", "read", "tool_search"}, true},
		{"writable", contract.AgentTools, []string{"bash", "edit", "find", "grep", "ls", "read", "write"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentDir := t.TempDir()
			staleMCP := filepath.Join(agentDir, "mcp.json")
			if err := os.WriteFile(staleMCP, []byte(`{"mcpServers":{"github":{"url":"http://127.0.0.1:1/mcp"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			model := pigtest.NewModel([]pigtest.Block{{Text: "ok"}})
			mux := http.NewServeMux()
			mux.Handle(contract.GitHubReadPath, ghHandler)
			mux.Handle("/", model)
			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)
			srv := &conversationServer{URL: ts.URL, Headers: map[string]string{}}
			hello := contract.RuntimeHello{
				Agent:          true,
				Session:        "ses_1",
				Generation:     "gen_1",
				Harness:        contract.HarnessPig,
				Model:          contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
				TextOnlyModels: []contract.TextOnlyModel{{Provider: contract.ModelProviderAnthropic, Model: "test-model"}},
				Instructions:   "core",
				Workdir:        t.TempDir(),
				GitHub:         true,
				MCP:            []string{"docs"},
				ToolMode:       contract.ToolModeCore,
			}
			turn := contract.AgentTurn{
				ID:           "ag_1",
				Run:          "wf_1",
				Name:         tc.name,
				Tools:        tc.tools,
				Instructions: "do work",
				Prompt:       "hello",
				Profile:      contract.WorkflowProfile{Model: hello.Model},
			}
			sess, err := openProviderAgent(ctx, srv, hello, compute.New(nil).Bind(contract.ToolScope{Dir: hello.Workdir, Tools: tc.tools, Agent: "ag_1"}), turn, t.TempDir(), "", agentDir, t.TempDir(), nil, func() {})
			if err != nil {
				t.Fatalf("openProviderAgent: %v", err)
			}
			defer sess.Close()
			_, statErr := os.Stat(staleMCP)
			if !tc.wantMCP && !os.IsNotExist(statErr) {
				t.Fatalf("stale mcp.json was not removed in core mode: %v", statErr)
			}
			if tc.wantMCP && statErr != nil {
				t.Fatalf("expected read-only github mcp.json to remain until PR 6: %v", statErr)
			}
			res, err := sess.Start(ctx, "ag_1", []contract.TurnInput{{Text: "hello"}}, func() {})
			if err != nil || res.Final != "ok" {
				t.Fatalf("Start: res=%+v err=%v", res, err)
			}
			reqs := model.Requests()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 model request, got %d", len(reqs))
			}
			got := requestTools(t, reqs[0])
			if tc.wantMCP {
				got = slices.DeleteFunc(got, func(name string) bool { return name == "__pi_deferred_placeholder__" })
			}
			if !slices.Equal(got, tc.wantTools) {
				t.Fatalf("tools = %v, want %v", got, tc.wantTools)
			}
		})
	}
}

func TestSandboxMCPCoreToolsHasNoToolSearchByDefault(t *testing.T) {
	srv := sandboxmcp.New(compute.New(nil).Bind(contract.ToolScope{Dir: t.TempDir()}), func() contract.TurnID { return "t1" }, nil)
	var names []string
	for _, tool := range srv.Tools() {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := []string{"bash", "edit", "job", "read", "write"}
	if !slices.Equal(names, want) {
		t.Fatalf("sandboxmcp core tools = %v, want %v", names, want)
	}
	// Verify runtimeHello sends ToolModesHeader and parses ToolModeHeader cleanly (absent -> legacy).
	for _, tc := range []struct {
		respHeader string
		wantMode   contract.ToolMode
	}{
		{"", contract.ToolModeLegacy},
		{"legacy", contract.ToolModeLegacy},
		{"core", contract.ToolModeCore},
	} {
		var sawModes string
		client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
			sawModes = r.Header.Get(contract.ToolModesHeader)
			if tc.respHeader != "" {
				w.Header().Set(contract.ToolModeHeader, tc.respHeader)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(contract.RuntimeHello{
				Session: "ses_1", Generation: "gen_1", Harness: contract.HarnessPig,
				Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "m"},
			})
		})
		hello, err := client.runtimeHello(t.Context(), "")
		if err != nil {
			t.Fatalf("runtimeHello (%q): %v", tc.respHeader, err)
		}
		if !contract.SupportsCoreTools(sawModes) {
			t.Fatalf("worker did not advertise core mode in %q", sawModes)
		}
		if hello.ToolMode != tc.wantMode {
			t.Fatalf("respHeader=%q got mode %q, want %q", tc.respHeader, hello.ToolMode, tc.wantMode)
		}
	}

	// Established HOME tool-mode persistence: absent defaults to legacy, saved mode is preserved on reopen.
	home := t.TempDir()
	if got := establishedToolMode(home); got != contract.ToolModeLegacy {
		t.Fatalf("absent tool-mode = %q, want legacy", got)
	}
	if err := saveEstablishedToolMode(home, contract.ToolModeCore); err != nil {
		t.Fatalf("saveEstablishedToolMode: %v", err)
	}
	if got := establishedToolMode(home); got != contract.ToolModeCore {
		t.Fatalf("saved tool-mode = %q, want core", got)
	}
}

func TestProbeComputeCoreReadyChecksSymlinkSocketSearchAndReadOnlyFUSE(t *testing.T) {
	// Stub scripts that merely exit 0 must NOT pass verifyComputeCoreCLIs.
	stubDir := t.TempDir()
	for _, name := range []string{"dyna", "gh"} {
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", stubDir)
	if verifyComputeCoreCLIs(t.Context()) {
		t.Fatal("verifyComputeCoreCLIs accepted empty exit-0 stubs")
	}

	// Real-shaped CLI responses pass verifyComputeCoreCLIs.
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "dyna"), []byte("#!/bin/sh\necho 'Usage: dyna mcp invoke'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "gh"), []byte("#!/bin/sh\necho 'gh version 2.107.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	if !verifyComputeCoreCLIs(t.Context()) {
		t.Fatal("verifyComputeCoreCLIs rejected valid dyna+gh binaries")
	}

	boxRoot := t.TempDir()
	runDir := filepath.Join(t.TempDir(), "run")
	mcpfsDir := filepath.Join(runDir, "mcpfs")
	treeDir := filepath.Join(mcpfsDir, "tree")
	if err := os.MkdirAll(treeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(mcpfsDir, "mcpfs.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	searchPath := filepath.Join(treeDir, "search")
	if err := os.WriteFile(searchPath, []byte("#!/bin/bash\nexec /usr/local/bin/dyna mcpfs search --index \"$0\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mcpLink := filepath.Join(boxRoot, "mcp")
	if err := os.Symlink(treeDir, mcpLink); err != nil {
		t.Fatal(err)
	}

	// Real statfs FUSE check rejects ordinary non-FUSE directories even if chmod 0555 (and writes no probe file).
	if err := os.Chmod(treeDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(treeDir, 0o755) })
	if probeComputeCoreReady(boxRoot, runDir, true) {
		t.Fatal("probeComputeCoreReady accepted non-FUSE directory")
	}

	// With positive read-only FUSE mount evidence, all other gates are enforced accurately.
	prev := checkReadOnlyFUSE
	checkReadOnlyFUSE = func(parent, tree string) bool { return parent == mcpfsDir && tree == treeDir }
	t.Cleanup(func() { checkReadOnlyFUSE = prev })

	if probeComputeCoreReady(boxRoot, runDir, false) {
		t.Fatal("probeComputeCoreReady accepted mcpLinkOK=false")
	}
	if !probeComputeCoreReady(boxRoot, runDir, true) {
		t.Fatal("probeComputeCoreReady rejected valid read-only FUSE mount + symlink + socket + search")
	}
}
