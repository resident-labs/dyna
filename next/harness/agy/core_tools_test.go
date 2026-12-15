package agy

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestCoreToolsPreambleAndHookOmitToolSearchAndLegacyMCP(t *testing.T) {
	h := &Harness{cfg: Config{
		Instructions: "base instructions",
		CoreTools:    true,
		SearchWeb:    true,
	}}
	got := h.preamble()
	for _, forbidden := range []string{"tool_search", "github_help", `{"action":"help"}`, "SERVER/TOOL.json", "mcp/SERVER", "call_mcp_tool"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("core preamble leaked legacy guidance %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{"mcp_sandbox_read", "mcp_sandbox_write", "mcp_sandbox_edit", "mcp_sandbox_bash", "mcp_sandbox_job", "dyna question ask", "search_web", "/box/mcp/search"} {
		if !strings.Contains(got, want) {
			t.Fatalf("core preamble missing %q:\n%s", want, got)
		}
	}

	// Environment strips ambient CoreToolsEnv so workers cannot inherit it accidentally.
	t.Setenv(CoreToolsEnv, "1")
	if slices.Contains(Environment(os.Environ(), "/gd", "/tmp/x", ""), CoreToolsEnv+"=1") {
		t.Fatalf("Environment did not drop ambient %s", CoreToolsEnv)
	}

	// Core hook denial must not mention tool_search or call_mcp_tool, even when a workflow
	// agent also has a dyna server (len(allowedServers) == 2).
	for _, allowed := range [][]string{{"sandbox"}, {"sandbox", "dyna"}} {
		decision := EvaluateHookInput([]byte(`{"name":"read_file","args":{"Path":"/box/work/a.go"}}`), allowed)
		if decision.Decision != "deny" {
			t.Fatalf("allowed=%v decision = %+v, want deny", allowed, decision)
		}
		if strings.Contains(decision.Reason, "tool_search") || strings.Contains(decision.Reason, "call_mcp_tool") {
			t.Fatalf("allowed=%v core hook denial leaked legacy guidance: %q", allowed, decision.Reason)
		}
		if !strings.Contains(decision.Reason, "mcp_sandbox_read") {
			t.Fatalf("allowed=%v core hook denial missing eager mcp_sandbox_read hint: %q", allowed, decision.Reason)
		}
	}
}
