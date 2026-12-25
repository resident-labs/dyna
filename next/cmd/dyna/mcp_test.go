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

	"github.com/resident-labs/dyna/box/mcpcatalog"
	"github.com/resident-labs/dyna/contract"
)

func TestMCPInvokeReadShowAndSearchCLI(t *testing.T) {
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
	var gotWebSearch contract.WebSearchRequest
	webSearchCalls := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/" + string(contract.MethodWebSearch):
			webSearchCalls++
			if err := json.NewDecoder(r.Body).Decode(&gotWebSearch); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if gotWebSearch.Query == "" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrInvalid, Message: "query is required and limit must be between 1 and 10"})
				return
			}
			_ = json.NewEncoder(w).Encode(contract.WebSearchResponse{
				Provider: contract.WebSearchBrave,
				Results: []contract.WebSearchResult{{
					Title:    "Go Docs",
					URL:      "https://go.dev/doc/",
					Snippet:  "Documentation for " + gotWebSearch.Query,
					Provider: contract.WebSearchBrave,
				}},
				Attempts: []contract.WebSearchAttempt{},
			})
		case contract.MCPInvokePath:
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			switch got.Tool {
			case "boom":
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result:  json.RawMessage(`{"content":[{"type":"text","text":"boom diagnostic"}],"isError":true}`),
					IsError: true,
				})
			case "structured_null":
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result: json.RawMessage(`{"content":[{"type":"text","text":"fallback"}],"structuredContent":null}`),
				})
			case "plain_text":
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result: json.RawMessage(`{"content":[{"type":"text","text":"verbatim-no-newline"}]}`),
				})
			case "annotated_text":
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result: json.RawMessage(`{"content":[{"type":"text","text":"annotated","annotations":{"audience":["user"]}}]}`),
				})
			case "multi_content":
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result: json.RawMessage(`{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`),
				})
			default:
				_ = json.NewEncoder(w).Encode(contract.MCPInvokeResponse{
					Result: json.RawMessage(`{"content":[{"type":"text","text":"ok"}],"structuredContent":{"n":7}}`),
				})
			}
		case contract.MCPReadPath:
			var req contract.MCPReadRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(contract.MCPReadResponse{Data: []byte("raw:" + req.Server + ":" + req.URI)})
		case contract.MCPCatalogPath:
			servers := []mcpcatalog.Server{
				{
					Binding: "b1",
					Name:    "secret",
					Tools:   []mcpcatalog.Tool{{Name: "rotate", Description: "Rotate root secret", InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}}}`)}},
					Resources: []mcpcatalog.Resource{
						{URI: "secret://vault.txt", Name: "vault", Description: "Root vault"},
						{URI: "skill://root-ops/SKILL.md", Skill: true, SkillName: "root-ops", SkillDescription: "Root operations"},
					},
				},
			}
			raw, _ := json.Marshal(servers)
			_ = json.NewEncoder(w).Encode(contract.MCPCatalogResponse{Servers: raw})
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	t.Setenv("DYNA_SOCKET", sockPath)

	runCLI := func(scope cliScope, args ...string) (string, string, error) {
		cmd := newRootCmdForScope(scope)
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return stdout.String(), stderr.String(), err
	}

	// 1. Prefer structuredContent (compact via --fields) and forward optional --binding.
	out, stderr, err := runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "lookup", "--binding", "bind-1", "--fields", "count", "integer", "7")
	if err != nil {
		t.Fatalf("mcp invoke failed: %v stderr=%s", err, stderr)
	}
	if got.Server != "docs" || got.Tool != "lookup" || got.Binding != "bind-1" || string(got.Arguments) != `{"count":7}` {
		t.Fatalf("unexpected invoke request: %+v", got)
	}
	if out != "{\"n\":7}\n" {
		t.Fatalf("structuredContent compact output = %q, want {\"n\":7}\\n", out)
	}

	// 2. Pretty structuredContent.
	out, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "lookup", "--pretty", `{}`)
	if err != nil || out != "{\n  \"n\": 7\n}\n" {
		t.Fatalf("structuredContent pretty output = %q err=%v", out, err)
	}

	// 3. Explicit structuredContent: null wins over fallback text block.
	out, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "structured_null", `{}`)
	if err != nil || out != "null\n" {
		t.Fatalf("structuredContent null output = %q err=%v, want null\\n", out, err)
	}

	// 4. Single unannotated text block prints verbatim with NO added newline.
	out, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "plain_text", `{}`)
	if err != nil || out != "verbatim-no-newline" {
		t.Fatalf("plain_text output = %q err=%v, want verbatim-no-newline", out, err)
	}

	// 5. Annotated text block prints JSON content array.
	out, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "annotated_text", `{}`)
	if err != nil || !strings.HasPrefix(out, "[{") || !strings.Contains(out, `"annotations":{"audience":["user"]}`) || !strings.HasSuffix(out, "]\n") {
		t.Fatalf("annotated_text output = %q err=%v", out, err)
	}

	// 6. Multiple content blocks print JSON content array.
	out, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "multi_content", `{}`)
	if err != nil || out != "[{\"type\":\"text\",\"text\":\"a\"},{\"type\":\"text\",\"text\":\"b\"}]\n" {
		t.Fatalf("multi_content output = %q err=%v", out, err)
	}

	// 7. Tool IsError writes diagnostic to stderr and exits 1.
	out, stderr, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs", "--tool", "boom", `{}`)
	var exit commandExit
	if !errors.As(err, &exit) || exit != 1 {
		t.Fatalf("IsError exit = %v, want commandExit(1)", err)
	}
	if out != "" || stderr != "boom diagnostic" {
		t.Fatalf("IsError stdout=%q stderr=%q, want empty stdout and diagnostic on stderr", out, stderr)
	}

	// 8. Usage error exits 2.
	_, _, err = runCLI(scopeBox, "mcp", "invoke", "--server", "docs")
	if !errors.As(err, &exit) || exit != 2 {
		t.Fatalf("usage error exit = %v, want commandExit(2)", err)
	}

	// 9. mcp read returns raw bytes verbatim.
	out, _, err = runCLI(scopeBox, "mcp", "read", "secret", "secret://vault.txt")
	if err != nil || out != "raw:secret:secret://vault.txt" {
		t.Fatalf("mcp read output = %q err=%v", out, err)
	}

	// 10. mcp show lists root-only server, tools, schemas, resources, skills.
	out, _, err = runCLI(scopeBox, "mcp", "show", "secret")
	if err != nil || !strings.Contains(out, "rotate") || !strings.Contains(out, "secret://vault.txt") || !strings.Contains(out, "skill://root-ops/SKILL.md") {
		t.Fatalf("mcp show secret output = %q err=%v", out, err)
	}
	out, _, err = runCLI(scopeBox, "mcp", "show", "secret", "rotate")
	if err != nil || !strings.Contains(out, `"key"`) {
		t.Fatalf("mcp show secret rotate output = %q err=%v", out, err)
	}

	// 12. Direct `dyna mcp search` queries /v1/mcp.catalog even when query matches an existing local file name!
	ordinaryFile := filepath.Join(dir, "root")
	if err := os.WriteFile(ordinaryFile, []byte("not an index"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, stderr, err = runCLI(scopeBox, "mcp", "search", "root")
	if err != nil || !strings.Contains(out, "tool\tsecret\trotate") || !strings.Contains(out, "skill\tsecret\tskill://root-ops/SKILL.md") {
		t.Fatalf("mcp search catalog with colliding filename: out=%q stderr=%q err=%v", out, stderr, err)
	}

	// Web search is a command on both shell sockets.
	for _, scope := range []cliScope{scopeBox, scopeAgent} {
		before := webSearchCalls
		out, stderr, err = runCLI(scope, "web", "go 1.24", "--limit", "3")
		if err != nil || stderr != "" || webSearchCalls != before+1 || gotWebSearch.Query != "go 1.24" || gotWebSearch.Limit != 3 || !strings.Contains(out, "https://go.dev/doc/") {
			t.Fatalf("web in %s: %s %s %v %+v", scope, out, stderr, err, gotWebSearch)
		}
	}
	// Room server with colliding tool name `web_search` still routes through normal MCP invoke.
	beforeCalls := webSearchCalls
	if _, _, err := runCLI(scopeBox, "mcp", "invoke", "--server", "brave", "--tool", "web_search", `{"query":"room"}`); err != nil || webSearchCalls != beforeCalls || got.Server != "brave" || got.Tool != "web_search" {
		t.Fatalf("room server web_search should route to MCP invoke: err=%v calls=%d got=%+v", err, webSearchCalls-beforeCalls, got)
	}

	// 14. Box and agent help both expose mcp invoke, read, show, and search.
	for _, sc := range []cliScope{scopeBox, scopeAgent} {
		help, _, err := runCLI(sc, "mcp", "--help")
		if err != nil {
			t.Fatalf("mcp --help (%s): %v", sc, err)
		}
		for _, sub := range []string{"list", "invoke", "read", "show", "search"} {
			if !strings.Contains(help, sub) {
				t.Fatalf("scope %s mcp --help missing %s:\n%s", sc, sub, help)
			}
		}
	}
}
