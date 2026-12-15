package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func TestConversationServersCannotUseEachOthersToolsOrModelRoutes(t *testing.T) {
	const turn = "turn_one"
	const handoff = "handoff_two"
	start := func(id contract.TurnID, request string) *conversationServer {
		client := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want := id
			if request != "" {
				want = ""
			}
			if r.URL.Path != "/model/v1/messages" || r.Header.Get(conversationHeader) != "" || r.Header.Get(contract.TurnHeader) != string(want) || r.Header.Get(contract.HandoffHeader) != request {
				t.Errorf("wrong model path or pin: %s turn=%s handoff=%s", r.URL.Path, r.Header.Get(contract.TurnHeader), r.Header.Get(contract.HandoffHeader))
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		mux := http.NewServeMux()
		mux.HandleFunc("/sandbox/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		server, err := serveConversation(t.Context(), client, func() (contract.TurnID, string) { return id, request }, mux)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { server.Close() })
		return server
	}
	a, b := start(turn, ""), start("turn_waiting", handoff)
	for path, status := range map[string]int{"/sandbox/": 204, "/v1/messages": 204, "/dyna/": 404, "/github/": 404, "/github-read/": 404, "/github-agy/": 404} {
		for _, test := range []struct {
			origin, caller *conversationServer
			status         int
		}{
			{a, a, status}, {b, b, status}, {a, b, 403}, {b, a, 403},
		} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, test.origin.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(conversationHeader, test.caller.Headers[conversationHeader])
			req.Header.Set(contract.TurnHeader, "not-current")
			req.Header.Set(contract.HandoffHeader, "not-current")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != test.status {
				t.Errorf("%s: got %d, want %d", path, resp.StatusCode, test.status)
			}
		}
	}
}

// The real provider adapter must include the private listener header from
// models.json. The engine receives only its own per-request turn pin.
func TestConversationModelUsesPrivateEngineLink(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "done"}})
	client := conversationClient(t, model)
	server, err := serveConversation(t.Context(), client, func() (contract.TurnID, string) { return "turn_one", "" }, http.NewServeMux())
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	cfg := pig.Config{Dir: t.TempDir(), AgentDir: t.TempDir(), SessionDir: t.TempDir(), Bare: true, Tools: []string{"read"}, Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow}}
	data, err := json.Marshal(server.Models(contract.TextOnlyModel{Provider: cfg.Model.Provider, Model: cfg.Model.ID}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.AgentDir, "models.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h, err := pig.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	got, err := h.Start(ctx, "turn_one", []contract.TurnInput{{Delivery: 1, Text: "hello"}}, func() {})
	if err != nil || got.Final != "done" {
		t.Fatalf("model: %+v, %v", got, err)
	}
	requests := model.Requests()
	if len(requests) != 1 || requests[0].Header.Get(contract.TurnHeader) != "turn_one" || requests[0].Header.Get(conversationHeader) != "" {
		t.Fatal("model request was not scoped to the current turn")
	}
}
