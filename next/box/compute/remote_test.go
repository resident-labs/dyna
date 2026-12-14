package compute

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

type serveLink struct{ http.Handler }

func (l serveLink) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	l.ServeHTTP(w, r)
	return w.Result(), nil
}

// A remote harness's Dyna call is a tool call of the turn under the harness's own IDs, its answer the tool's result, and a
// refusal an error result.
func TestARemoteDynaCallIsAToolCallOfTheTurn(t *testing.T) {
	var got []contract.ToolRequest
	remote := NewRemote(&http.Client{Transport: serveLink{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req contract.ToolRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/tool.call" || r.Header.Get(contract.TurnHeader) != string(req.Turn) {
			t.Errorf("%s %+v: %v", r.URL.Path, req, err)
		}
		got = append(got, req)
		if len(got) == 2 {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrForbidden, Message: "not yours"})
			return
		}
		json.NewEncoder(w).Encode(contract.ToolResult{Content: []contract.ToolContent{{Type: "text", Text: `{"event":"ev_1"}`}}, Structured: json.RawMessage(`{"event":"ev_1"}`)})
	})}})
	dyna, err := remote.Dyna(false, func() contract.TurnID { return "turn_a" })
	if err != nil {
		t.Fatal(err)
	}
	args := map[string]json.RawMessage{"text": json.RawMessage(`"hi"`), contract.ToolCallIDArgument: json.RawMessage(`"toolu_1"`), contract.ToolInvocationArgument: json.RawMessage(`"toolu_1"`)}
	if out := dyna.Call(context.Background(), "post", args); out.IsError || string(out.StructuredContent) != `{"event":"ev_1"}` || out.Content[0].Text != `{"event":"ev_1"}` {
		t.Fatalf("%+v", out)
	}
	if out := dyna.Call(context.Background(), "goal", map[string]json.RawMessage{"action": json.RawMessage(`"list"`)}); !out.IsError || out.Content[0].Text != "not yours" {
		t.Fatalf("%+v", out)
	}
	if g := got[0]; g.Turn != "turn_a" || g.Call != "toolu_1" || g.Root != "toolu_1" || g.Tool != "mcp__dyna__post" || string(g.Args) != `{"action":"send","text":"hi"}` {
		t.Fatalf("%+v %s", g, g.Args)
	}
	if g := got[1]; g.Tool != "mcp__dyna__goal" || !strings.HasPrefix(g.Call, "mcp_") || g.Root != "" {
		t.Fatalf("%+v", g)
	}
}
