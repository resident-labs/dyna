package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/dynaext"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func runAgentConversation(ctx context.Context, client *Client, hello contract.RuntimeHello, home, cwd string) error {
	remote := compute.NewRemote(client.http)
	agentDir := filepath.Join(home, "pi")
	if err := os.MkdirAll(agentDir, 0700); err != nil {
		return err
	}
	return serveAgentTurns(ctx, client, hello, home, func(ctx context.Context, turn contract.AgentTurn, dir, resume string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
		server, err := serveConversation(ctx, client.http, func() (contract.TurnID, string) { return contract.TurnID(turn.ID), "" }, http.NewServeMux())
		if err != nil {
			return nil, err
		}
		session, err := openProviderAgent(ctx, server, hello, remote, turn, dir, resume, agentDir, cwd, schema, toolCall)
		if err != nil {
			server.Close()
			return nil, err
		}
		return &providerAgentSession{session, server}, nil
	})
}

type providerAgentSession struct {
	agentSession
	server *conversationServer
}

func (s *providerAgentSession) Close() error { defer s.server.Close(); return s.agentSession.Close() }

func openProviderAgent(ctx context.Context, server *conversationServer, hello contract.RuntimeHello, remote compute.Dispatcher, turn contract.AgentTurn, dir, resume, agentDir, cwd string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
	data, err := json.Marshal(server.Models(hello.TextOnlyModels...))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(agentDir, "models.json"), data, 0600); err != nil {
		return nil, err
	}
	coreMode := hello.ToolMode == contract.ToolModeCore
	c := pig.Config{
		AgentDir: agentDir, Dir: cwd, SessionDir: dir, New: resume == "", Resume: resume, Bare: true, SkipBuiltinTools: true, CoreTools: coreMode,
		Model: turn.Profile.Model, CompactTokens: turn.Profile.CompactTokens, ModelInstructions: turn.Profile.ModelInstructions,
		Instructions: hello.Instructions + "\n\n" + turn.Instructions, Tools: slices.Clone(turn.Tools),
		Extensions: []extension.InlineExtension{dynaext.Workspace(dynaext.Config{
			Tools: remote, ToolNames: turn.Tools, Turn: func() contract.TurnID { return contract.TurnID(turn.ID) }, Worker: true,
		})},
	}
	mcpConfigPath := filepath.Join(agentDir, "mcp.json")
	if coreMode {
		_ = os.Remove(mcpConfigPath)
	} else {
		servers := server.roomMCP(hello.MCP)
		if _, taken := servers["github"]; hello.GitHub && !taken {
			github := pig.GitHubServer()
			github.URL, github.Headers = server.URL+contract.GitHubReadPath, server.Headers
			servers["github"] = github
		}
		if len(servers) > 0 {
			if err := pig.WriteMCPConfig(mcpConfigPath, servers); err != nil {
				return nil, err
			}
			c.MCPDir = agentDir
		}
	}
	if turn.Dir == "" {
		turn.Dir = hello.Workdir
	}
	return openAgentSession(ctx, c, turn, schema, toolCall, remoteAgentPost(remote, turn.ID))
}
