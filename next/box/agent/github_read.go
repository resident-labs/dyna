package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/outside"
)

// Use the private engine link, not loopback: a loopback request could wait
// behind a pending park while its own caller holds the admission lock.
type githubReadTransport struct {
	http.RoundTripper
	turn contract.TurnID
}

func (t githubReadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	// The MCP handler accepts a loopback Host.
	r.Host = "127.0.0.1"
	r.Header.Set(contract.TurnHeader, string(t.turn))
	return t.RoundTripper.RoundTrip(r)
}

// A read-only agent has no shell for gh. Call only the engine's read-only
// GitHub handler, with the same turn pin as the agent's workspace calls.
func githubRead(client *http.Client, turn contract.AgentTurn) *extension.ToolDefinition {
	if client == nil || !slices.Equal(turn.Tools, contract.AgentReadOnlyTools) {
		return nil
	}
	return &extension.ToolDefinition{
		Name: "github_read", Label: "GitHub read",
		Description: `Read GitHub. Omit tool to list available read names. Pass tool alone for its argument schema. Pass tool and arguments to run it ({} for no arguments), e.g. {"tool":"list_branches","arguments":{"owner":"org","repo":"project"}}.`,
		Parameters:  json.RawMessage(`{"type":"object","properties":{"tool":{"type":"string"},"arguments":{"type":"object"}},"additionalProperties":false}`),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var out extension.AgentToolResult
			var input struct {
				Tool      string                     `json:"tool"`
				Arguments map[string]json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return out, err
			}
			transport := &mcp.StreamableClientTransport{
				Endpoint: "http://dyna" + contract.GitHubReadPath, DisableStandaloneSSE: true, MaxRetries: -1,
				HTTPClient: &http.Client{Transport: githubReadTransport{client.Transport, contract.TurnID(turn.ID)}},
			}
			session, err := mcp.NewClient(&mcp.Implementation{Name: "dyna"}, nil).Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
			if err != nil {
				return out, err
			}
			defer session.Close()
			if input.Tool == "" || input.Arguments == nil {
				var names []string
				for tool, err := range session.Tools(ctx, nil) {
					if err != nil {
						return out, err
					}
					if input.Tool == "" {
						names = append(names, tool.Name)
						continue
					}
					if tool.Name == input.Tool {
						schema, err := json.Marshal(tool.InputSchema)
						if err != nil {
							return out, err
						}
						out.Content = []ai.ToolResultMessageContent{ai.TextContent{Text: string(schema)}}
						return out, nil
					}
				}
				if input.Tool != "" {
					return out, fmt.Errorf("unknown GitHub read %q", input.Tool)
				}
				slices.Sort(names)
				out.Content = []ai.ToolResultMessageContent{ai.TextContent{Text: strings.Join(names, "\n")}}
				return out, nil
			}
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: input.Tool, Arguments: input.Arguments})
			if err != nil {
				return out, err
			}
			var parts []string
			for _, block := range result.Content {
				if text, ok := block.(*mcp.TextContent); ok {
					parts = append(parts, text.Text)
				} else {
					data, err := json.Marshal(block)
					if err != nil {
						return out, err
					}
					parts = append(parts, string(data))
				}
			}
			text := outside.Wrap(outside.GitHub(""), strings.Join(parts, "\n"))
			if result.IsError {
				return out, errors.New(text)
			}
			out.Content = []ai.ToolResultMessageContent{ai.TextContent{Text: text}}
			return out, nil
		},
	}
}
