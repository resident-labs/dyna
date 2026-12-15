package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestOpenProviderAgentCoreModeRemovesStaleMCPAndKeepsNarrowerTools(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		tools     []string
		wantTools []string
	}{
		{"read_only", contract.AgentReadOnlyTools, []string{"find", "grep", "ls", "read"}},
		{"writable", contract.AgentTools, []string{"bash", "edit", "find", "grep", "ls", "read", "write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentDir := t.TempDir()
			staleMCP := filepath.Join(agentDir, "mcp.json")
			if err := os.WriteFile(staleMCP, []byte(`{"mcpServers":{"github":{"url":"http://127.0.0.1:1/mcp"}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			model := pigtest.NewModel([]pigtest.Block{{Text: "ok"}})
			ts := httptest.NewServer(model)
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
			if _, err := os.Stat(staleMCP); !os.IsNotExist(err) {
				t.Fatalf("stale mcp.json was not removed in core mode: %v", err)
			}
			res, err := sess.Start(ctx, "ag_1", []contract.TurnInput{{Text: "hello"}}, func() {})
			if err != nil || res.Final != "ok" {
				t.Fatalf("Start: res=%+v err=%v", res, err)
			}
			reqs := model.Requests()
			if len(reqs) != 1 {
				t.Fatalf("expected 1 model request, got %d", len(reqs))
			}
			got := slices.DeleteFunc(requestTools(t, reqs[0]), func(name string) bool { return name == "__pi_deferred_placeholder__" })
			if !slices.Equal(got, tc.wantTools) {
				t.Fatalf("tools = %v, want %v (no tool_search)", got, tc.wantTools)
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
		hello, err := client.runtimeHello(t.Context())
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
}
