package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/harness/agy"
)

func TestAgyHookCommand(t *testing.T) {
	t.Setenv(agy.AllowedMCPServersEnv, "dyna,github")

	run := func(input string) agy.HookDecision {
		t.Helper()
		root := newRootCmd()
		var out bytes.Buffer
		root.SetIn(strings.NewReader(input))
		root.SetOut(&out)
		root.SetArgs([]string{"agy-hook"})
		if err := root.Execute(); err != nil {
			t.Fatalf("execute agy-hook: %v", err)
		}
		var dec agy.HookDecision
		if err := json.Unmarshal(out.Bytes(), &dec); err != nil {
			t.Fatalf("unmarshal %q: %v", out.String(), err)
		}
		return dec
	}

	if dec := run(`{"toolCall":{"name":"mcp_dyna_post"}}`); dec.Decision != "allow" {
		t.Fatalf("mcp_dyna_post = %+v, want allow", dec)
	}
	if dec := run(`{"toolCall":{"name":"search_web"}}`); dec.Decision != "deny" {
		t.Fatalf("runtime search_web = %+v", dec)
	}
	t.Setenv(agy.LegacySearchWebEnv, "1")
	if dec := run(`{"toolCall":{"name":"search_web"}}`); dec.Decision != "allow" {
		t.Fatalf("search_web = %+v, want allow", dec)
	}
	if dec := run(`{"toolCall":{"name":"invoke_subagent"}}`); dec.Decision != "deny" || dec.Reason == "" {
		t.Fatalf("invoke_subagent = %+v, want deny", dec)
	}
}
