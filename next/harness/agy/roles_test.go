package agy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// Each CLI gets its own worker MCP endpoint and scope. Exercise both at once
// with the same tool names and turn ID, including a call neither role grants.
func TestConcurrentWorkerScopes(t *testing.T) {
	t.Setenv("FAKE_AGY_UNIQUE_SESSIONS", "1")
	t.Setenv(SearchWebEnv, "1") // a worker cannot inherit an ambient grant
	type report struct {
		Session                               string
		Read, Write, Bash, Post, Agent, Addon bool
	}
	var sessions []string
	var workers []*Harness
	var logs []*rig
	for _, role := range []string{"reader", "writer"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Dyna-Conversation") != role {
				t.Errorf("wrong scope for %s", role)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			var req struct {
				ID     int
				Params struct {
					Name      string
					Arguments struct{ Result struct{ Answer string } }
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			allowed := false
			switch r.URL.Path + "/" + req.Params.Name {
			case "/sandbox/read":
				allowed = true
			case "/sandbox/write", "/sandbox/bash", "/sandbox/post", "/fixture/ping":
				allowed = role == "writer"
			case "/sandbox/StructuredOutput":
				allowed = role == "writer" && req.Params.Arguments.Result.Answer == "ok"
			case "/sandbox/agent", "/sandbox/github_read":
			default:
				t.Errorf("unexpected role request %s %s", r.URL.Path, req.Params.Name)
			}
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"isError": !allowed}})
		}))
		t.Cleanup(server.Close)
		h, r, c := open(t, nil, func(c *Config) {
			c.ToolInstructions = "Use only your scoped " + role + " tools."
			c.LegacyBox = false
			c.MCPServers = nil
			names := []string{"sandbox"}
			if role == "writer" {
				names = append(names, "fixture")
			}
			for _, name := range names {
				c.MCPServers = append(c.MCPServers, MCPServer{Name: name, URL: server.URL + "/" + name, Headers: map[string]string{"X-Dyna-Conversation": role}})
			}
		})
		if err := h.Bind(t.Context(), contract.ConversationStart{Generation: role}); err != nil {
			t.Fatal(err)
		}
		meta, err := readMeta(c.SessionDir)
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, meta.SessionID)
		workers = append(workers, h)
		logs = append(logs, r)
	}
	if sessions[0] == sessions[1] {
		t.Fatal("fixture reused a native session")
	}
	for i, h := range workers {
		t.Run(sessions[i], func(t *testing.T) {
			t.Parallel()
			writer := i == 1
			allow := h.handler().Allow
			if allow("search_web", nil) || allow("mcp_fixture_ping", nil) != writer || allow("mcp_other_ping", nil) {
				t.Fatal("role permission mismatch")
			}
			res := start(t, h, "same-turn", input(1, "task: role-check"))
			gotPrompt := lastPrompt(t, logs[i])
			if !strings.Contains(gotPrompt, h.cfg.ToolInstructions) || strings.Contains(gotPrompt, transportNote) || strings.Contains(gotPrompt, "# Web search") || strings.Contains(gotPrompt, "search_web") || strings.Contains(string(logs[i].calls(t, "session/new")[0].Params), "systemPrompt") {
				t.Fatal(gotPrompt)
			}
			var got report
			if err := json.Unmarshal([]byte(res.Final), &got); err != nil || got != (report{Session: sessions[i], Read: true, Write: writer, Bash: writer, Post: writer, Addon: writer}) {
				t.Fatalf("role report %q: %v", res.Final, err)
			}
			if writer {
				if got := start(t, h, "ping", input(2, "addon-check")); got.Final != "addon OK" {
					t.Fatal(got)
				}
				start(t, h, "result", input(3, "task: role-result"))
			}
		})
	}
}
