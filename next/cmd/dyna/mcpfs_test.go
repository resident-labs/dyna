package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestMCPInvokeAndSearchCLI(t *testing.T) {
	dir, err := os.MkdirTemp("", "dyna-mcp-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sockPath := filepath.Join(dir, "call.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	var got contract.MCPInvokeRequest
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != contract.MCPInvokePath {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if got.Tool == "boom" {
			_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
				Result:  json.RawMessage(`{"content":[{"type":"text","text":"failed"}],"isError":true}`),
				IsError: true,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
			Result: json.RawMessage(`{"content":[{"type":"text","text":"ok"}],"structuredContent":{"n":7}}`),
		})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("DYNA_SOCKET", sockPath)

	// 1. Compact invoke via --fields.
	cmd := newRootCmdForScope(scopeBox)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"mcp", "invoke", "--server", "docs", "--tool", "lookup", "--fields", "count", "integer", "7"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp invoke failed: %v stderr=%s", err, stderr.String())
	}
	if got.Server != "docs" || got.Tool != "lookup" || string(got.Arguments) != `{"count":7}` {
		t.Fatalf("unexpected invoke request: %+v", got)
	}
	if strings.TrimSpace(stdout.String()) != `{"content":[{"type":"text","text":"ok"}],"structuredContent":{"n":7}}` {
		t.Fatalf("unexpected compact output: %q", stdout.String())
	}

	// 2. Pretty invoke via --pretty.
	cmd = newRootCmdForScope(scopeBox)
	stdout.Reset()
	stderr.Reset()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"mcp", "invoke", "--server", "docs", "--tool", "lookup", "--pretty", `{}`})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp invoke --pretty failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "\n  \"content\": [") {
		t.Fatalf("expected indented JSON output, got %q", stdout.String())
	}

	// 3. Tool IsError prints JSON result and exits 1.
	cmd = newRootCmdForScope(scopeBox)
	stdout.Reset()
	stderr.Reset()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"mcp", "invoke", "--server", "docs", "--tool", "boom", `{}`})
	err = cmd.Execute()
	var exit commandExit
	if !errors.As(err, &exit) || exit != 1 {
		t.Fatalf("IsError exit = %v, want commandExit(1)", err)
	}
	if !strings.Contains(stdout.String(), `"isError":true`) {
		t.Fatalf("IsError stdout missing JSON payload: %q", stdout.String())
	}

	// 4. Usage error exits 2.
	cmd = newRootCmdForScope(scopeBox)
	stdout.Reset()
	stderr.Reset()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"mcp", "invoke", "--server", "docs"})
	err = cmd.Execute()
	if !errors.As(err, &exit) || exit != 2 {
		t.Fatalf("usage error exit = %v, want commandExit(2)", err)
	}

	// 5. mcp search executes against a mounted search script.
	script := filepath.Join(dir, "search")
	content := "#!/bin/bash\nexec dyna mcp search \"$0\" \"$@\"\n#[\"tools/lookup\",\"lookup\\u0000lookup\\u0000look up docs\"]\n#[\"resources/docs/guide.md\",\"guide.md\\u0000guide\\u0000manual\"]\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd = newRootCmdForScope(scopeBox)
	stdout.Reset()
	stderr.Reset()
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"mcp", "search", script, "--tools", "lookup"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp search failed: %v stderr=%s", err, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "tools/lookup" {
		t.Fatalf("unexpected search output: %q", stdout.String())
	}

	// 6. Box and agent help both expose mcp invoke and mcp search.
	for _, sc := range []cliScope{scopeBox, scopeAgent} {
		cmd = newRootCmdForScope(sc)
		stdout.Reset()
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{"mcp", "--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("mcp --help (%s): %v", sc, err)
		}
		help := stdout.String()
		if !strings.Contains(help, "invoke") || !strings.Contains(help, "search") {
			t.Fatalf("scope %s mcp --help missing invoke/search:\n%s", sc, help)
		}
	}
}
