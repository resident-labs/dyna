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

	"github.com/resident-labs/dyna/box/mcpfs"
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
			servers := []mcpfs.Server{
				{
					Binding: "b1",
					Name:    "secret",
					Tools:   []mcpfs.Tool{{Name: "rotate", Description: "Rotate root secret", InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}}}`)}},
					Resources: []mcpfs.Resource{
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

	// 11. mcp search via explicit --index (emitted by mounted /box/mcp/search; local, no engine roundtrip).
	script := filepath.Join(dir, "search")
	content := "#!/bin/bash\nexec dyna mcp search --index \"$0\" \"$@\"\n#[\"tools/lookup\",\"lookup\\u0000lookup\\u0000look up docs\"]\n#[\"resources/docs/guide.md\",\"guide.md\\u0000guide\\u0000manual\"]\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	out, stderr, err = runCLI(scopeBox, "mcp", "search", "--index", script, "--tools", "lookup")
	if err != nil || strings.TrimSpace(out) != "tools/lookup" {
		t.Fatalf("mcp search --index: out=%q stderr=%q err=%v", out, stderr, err)
	}

	// 12. Direct `dyna mcp search` queries /v1/mcp.catalog even when query matches an existing local file name!
	ordinaryFile := filepath.Join(dir, "root")
	if err := os.WriteFile(ordinaryFile, []byte("not an index"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	out, stderr, err = runCLI(scopeBox, "mcp", "search", "root")
	if err != nil || !strings.Contains(out, "tools/rotate") || !strings.Contains(out, "skills/root-ops/SKILL.md") {
		t.Fatalf("mcp search catalog with colliding filename: out=%q stderr=%q err=%v", out, stderr, err)
	}

	// 13. Built-in dyna/web_search dispatches through scoped web.search without touching /v1/mcp.invoke.
	beforeCalls := webSearchCalls
	out, stderr, err = runCLI(scopeBox, "mcp", "invoke", "--server", "dyna", "--tool", "web_search", "--fields", "query", "string", "go 1.24", "limit", "integer", "3")
	if err != nil || stderr != "" || webSearchCalls != beforeCalls+1 {
		t.Fatalf("builtin web_search invoke: err=%v stderr=%q calls=%d out=%q", err, stderr, webSearchCalls-beforeCalls, out)
	}
	if gotWebSearch.Query != "go 1.24" || gotWebSearch.Limit != 3 {
		t.Fatalf("unexpected web.search request: %+v", gotWebSearch)
	}
	var wsResp contract.WebSearchResponse
	if err := json.Unmarshal([]byte(out), &wsResp); err != nil || wsResp.Provider != contract.WebSearchBrave || len(wsResp.Results) != 1 || wsResp.Results[0].URL != "https://go.dev/doc/" {
		t.Fatalf("unexpected web_search output: %q err=%v", out, err)
	}
	// Pretty-printed JSON and raw JSON input.
	out, stderr, err = runCLI(scopeAgent, "mcp", "invoke", "--server", "dyna", "--tool", "web_search", "--pretty", `{"query":"pretty"}`)
	if err != nil || stderr != "" || !strings.Contains(out, "\n  \"provider\": \"brave\"") {
		t.Fatalf("builtin web_search pretty output: %q stderr=%q err=%v", out, stderr, err)
	}
	// Unknown JSON field is rejected before calling the socket.
	beforeCalls = webSearchCalls
	if _, _, err := runCLI(scopeBox, "mcp", "invoke", "--server", "dyna", "--tool", "web_search", `{"query":"ok","extra":1}`); err == nil || webSearchCalls != beforeCalls {
		t.Fatalf("unknown field should fail locally without calling web.search: err=%v calls=%d", err, webSearchCalls-beforeCalls)
	}
	// Non-builtin tool on dyna or unexpected --binding does NOT dispatch to web.search.
	beforeCalls = webSearchCalls
	if _, _, err := runCLI(scopeBox, "mcp", "invoke", "--server", "dyna", "--tool", "other", `{}`); err != nil || webSearchCalls != beforeCalls || got.Server != "dyna" || got.Tool != "other" {
		t.Fatalf("non-builtin dyna tool should fall through to normal MCP invoke: err=%v calls=%d got=%+v", err, webSearchCalls-beforeCalls, got)
	}
	beforeCalls = webSearchCalls
	if _, _, err := runCLI(scopeBox, "mcp", "invoke", "--server", "dyna", "--tool", "web_search", "--binding", "unexpected", `{"query":"ok"}`); err != nil || webSearchCalls != beforeCalls || got.Binding != "unexpected" {
		t.Fatalf("unexpected binding should not use builtin web.search shortcut: err=%v calls=%d got=%+v", err, webSearchCalls-beforeCalls, got)
	}
	// Room server with colliding tool name `web_search` still routes through normal MCP invoke.
	beforeCalls = webSearchCalls
	if _, _, err := runCLI(scopeBox, "mcp", "invoke", "--server", "brave", "--tool", "web_search", `{"query":"room"}`); err != nil || webSearchCalls != beforeCalls || got.Server != "brave" || got.Tool != "web_search" {
		t.Fatalf("room server web_search should route to MCP invoke: err=%v calls=%d got=%+v", err, webSearchCalls-beforeCalls, got)
	}

	// 14. Box and agent help both expose mcp invoke, read, show, and search.
	for _, sc := range []cliScope{scopeBox, scopeAgent} {
		help, _, err := runCLI(sc, "mcp", "--help")
		if err != nil {
			t.Fatalf("mcp --help (%s): %v", sc, err)
		}
		for _, sub := range []string{"invoke", "read", "show", "search"} {
			if !strings.Contains(help, sub) {
				t.Fatalf("scope %s mcp --help missing %s:\n%s", sc, sub, help)
			}
		}
	}
}
