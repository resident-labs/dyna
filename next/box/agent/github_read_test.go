package agent

import (
	"context"
	"encoding/json"
	"github.com/MichaelKinsy/PiG/ai"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/contract"
)

// This is the engine link, not a server advertised to the model.
func fixtureGitHubRead(t *testing.T, turn contract.TurnID) http.Handler {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "github", Version: "fixture"}, nil)
	type input struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "list_branches"}, func(_ context.Context, _ *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		if in.Owner != "o" || in.Repo != "r" {
			t.Errorf("bad GitHub read: %+v", in)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "fixture-branch"}}}, nil, nil
	})
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if r.URL.Path != contract.GitHubReadPath || r.Header.Get(contract.TurnHeader) != string(turn) {
			t.Errorf("wrong GitHub read scope: %s, %q", r.URL.Path, r.Header.Get(contract.TurnHeader))
		}
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true})
}

func TestGitHubReadDiscoversAndUsesItsPrivateSchema(t *testing.T) {
	client := conversationClient(t, fixtureGitHubRead(t, "attempt"))
	read := githubRead(client, contract.AgentTurn{ID: "attempt", Tools: contract.AgentReadOnlyTools})
	call := func(args string) string {
		t.Helper()
		result, err := read.Execute(t.Context(), "id", json.RawMessage(args), nil)
		if err != nil || len(result.Content) != 1 {
			t.Fatalf("%s: %+v %v", args, result, err)
		}
		return result.Content[0].(ai.TextContent).Text
	}
	name := call(`{}`)
	if name != "list_branches" {
		t.Fatalf("available reads: %q", name)
	}
	var schema struct {
		Required []string `json:"required"`
	}
	raw := call(`{"tool":"` + name + `"}`)
	if err := json.Unmarshal([]byte(raw), &schema); err != nil || len(schema.Required) != 2 {
		t.Fatalf("schema: %q %v", raw, err)
	}
	args := map[string]string{}
	for _, key := range schema.Required {
		args[key] = key[:1]
	}
	input, err := json.Marshal(map[string]any{"tool": name, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	if got := call(string(input)); !strings.Contains(got, "fixture-branch") {
		t.Errorf("read: %s", got)
	}
	for _, args := range []string{`{"tool":"create_branch"}`, `{"tool":"create_branch","arguments":{}}`} {
		if _, err := read.Execute(t.Context(), "id", json.RawMessage(args), nil); err == nil {
			t.Fatalf("accepted write: %s", args)
		}
	}
}
