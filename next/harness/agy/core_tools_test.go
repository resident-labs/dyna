package agy

import (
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
	for _, forbidden := range []string{"tool_search", "github_help", `{"action":"help"}`, "SERVER/TOOL.json", "mcp/SERVER"} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("core preamble leaked legacy guidance %q:\n%s", forbidden, got)
		}
	}
	for _, want := range []string{`ServerName: "sandbox"`, "dyna question ask", "search_web", "/box/mcp"} {
		if !strings.Contains(got, want) {
			t.Fatalf("core preamble missing %q:\n%s", want, got)
		}
	}

	// Hook denial in core mode (allowedServers == ["sandbox"]) must not mention tool_search.
	decision := EvaluateHookInput([]byte(`{"name":"read_file","args":{"Path":"/box/work/a.go"}}`), []string{"sandbox"})
	if decision.Decision != "deny" {
		t.Fatalf("decision = %+v, want deny", decision)
	}
	if strings.Contains(decision.Reason, "tool_search") {
		t.Fatalf("core hook denial leaked tool_search: %q", decision.Reason)
	}
	if !strings.Contains(decision.Reason, `"ToolName":"read"`) {
		t.Fatalf("core hook denial missing sandbox read hint: %q", decision.Reason)
	}
}
