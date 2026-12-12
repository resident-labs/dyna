package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/pig"
)

// agentPost sends an agent's post, with the files at paths, to the session whose box it runs in.
type agentPost func(ctx context.Context, id contract.AgentID, text string, paths []string) error

// agentBox is what an in-box agent's session opens with, from its box.
type agentBox struct {
	AgentDir string // PiG's agent folder
	Workdir  string // the box's working tree
	Core     string // the prompt every agent shares, ahead of its own instructions
	Notice   func(string)
	Post     agentPost
	// Shell is what runs ahead of each of the agent's commands: its environment. Empty sets none.
	Shell string
	// MCP and ReadMCP are the folders of a workflow agent's MCP servers, from writeWorkflowMCP: a read-only agent's are in ReadMCP.
	// Empty gives none.
	MCP, ReadMCP string
}

// writeWorkflowMCP writes the MCP servers of the box's workflow agents under dir and returns their folders, for agentBox's MCP and
// ReadMCP. An agent gets the room's servers and GitHub's reads, never the dyna server, whose actions are the session's, nor
// GitHub's writes; a read-only agent gets GitHub's reads only. A folder with no server is empty.
func writeWorkflowMCP(dir string, added map[string]pig.MCPServer) (all, read string, err error) {
	servers, reads := map[string]pig.MCPServer{}, map[string]pig.MCPServer{}
	for name, server := range added {
		if server.URL == pig.GitHubMCPURL {
			server.URL = pig.GitHubReadMCPURL
			reads[name] = server
		}
		servers[name] = server
	}
	write := func(name string, servers map[string]pig.MCPServer) (string, error) {
		if len(servers) == 0 {
			return "", nil
		}
		folder := filepath.Join(dir, name)
		if err := os.MkdirAll(folder, 0700); err != nil {
			return "", err
		}
		return folder, pig.WriteMCPConfig(filepath.Join(folder, "mcp.json"), servers)
	}
	if all, err = write("workflow-mcp", servers); err != nil {
		return "", "", err
	}
	read, err = write("workflow-mcp-read", reads)
	return all, read, err
}

// openAgent opens an in-box agent's PiG session in dir, with the tools of its turn and nothing else: no codemode or package, and
// no MCP server but a workflow agent's, which tool_search finds. It works in the turn's Dir, or in the box's working tree. Its models.json is its own, in
// agentDir/agents/<name>. A turn with a schema adds StructuredOutput, and one with Post adds post, which sends through box.Post.
func openAgent(ctx context.Context, box agentBox, models ModelsConfig, turn contract.AgentTurn, dir string, toolCall func()) (agentSession, error) {
	agentDir, workdir, core, notice, post := box.AgentDir, box.Workdir, box.Core, box.Notice, box.Post
	folder := filepath.Join(agentDir, "agents", agentKey(turn))
	if err := os.MkdirAll(folder, 0700); err != nil {
		return nil, err
	}
	data, err := json.Marshal(models)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(folder, "models.json"), data, 0600); err != nil {
		return nil, err
	}
	if turn.Dir != "" {
		workdir = turn.Dir
	}
	c := workerConfig(pig.Config{AgentDir: agentDir, SessionDir: dir, Notice: notice}, turn.Profile, folder, workdir)
	c.New, c.Instructions, c.Tools, c.Bare, c.ShellPrefix = !turn.Persist, core+"\n\n"+turn.Instructions, slices.Clone(turn.Tools), true, box.Shell
	if turn.Run != "" {
		c.MCPDir = box.MCP
		if slices.Equal(turn.Tools, contract.AgentReadOnlyTools) {
			c.MCPDir = box.ReadMCP
		}
		if c.MCPDir != "" {
			c.Tools = append(c.Tools, "tool_search")
		}
	}
	if len(turn.Schema) > 0 {
		schema, err := compileSchema(turn.Schema)
		if err != nil {
			return nil, err
		}
		c.ResultTool = structuredOutput(schema)
		c.Tools = append(c.Tools, c.ResultTool.Name)
		c.Instructions += "\n\n" + schemaInstructions(turn.Schema)
	}
	if turn.Post {
		c.Extensions = append(c.Extensions, extension.NamedInlineExtension{Name: "agent-post", Factory: func(api extension.API) error {
			api.RegisterTool(postTool(func(ctx context.Context, text string, paths []string) error { return post(ctx, turn.ID, text, paths) }))
			return nil
		}})
		c.Tools = append(c.Tools, "post")
	}
	session, err := pig.Open(ctx, c)
	if err != nil {
		return nil, err
	}
	session.Activity = func(_ contract.TurnID, kind contract.ActivityKind, _ string) {
		if kind == contract.ActivityTool {
			toolCall()
		}
	}
	return session, nil
}

// postTool is an agent's post tool: text and files, to its parent only, so it has no recipient.
func postTool(send func(ctx context.Context, text string, paths []string) error) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "post",
		Label:         "post",
		Description:   "Post to your parent, the session whose box you run in: it reads the text as an input that wakes it. paths attaches individual files from the box, not folders or patterns. Use it for what your parent needs before you finish; your final answer reaches it anyway.",
		PromptSnippet: "Post to your parent",
		Parameters:    json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}}},"required":["text"],"additionalProperties":false}`),
		Execute: func(ctx context.Context, _ string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Text  string   `json:"text"`
				Paths []string `json:"paths"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, err
			}
			if input.Text == "" && len(input.Paths) == 0 {
				return extension.AgentToolResult{}, errors.New("give text or paths")
			}
			if err := send(ctx, input.Text, input.Paths); err != nil {
				return extension.AgentToolResult{}, err
			}
			return extension.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: "Posted."}}}, nil
		},
	}
}

// workerConfig is what a crew worker opens with, on the box-wide config: its own tree, its profile's model and compaction trigger, its own models.json
// in folder, and a session file of its own, so that workers sharing the session folder never resume one another's.
func workerConfig(box pig.Config, profile contract.WorkflowProfile, folder, dir string) pig.Config {
	box.Dir, box.Model, box.CompactTokens, box.New = dir, profile.Model, profile.CompactTokens, true
	box.ModelInstructions = profile.ModelInstructions
	box.ModelsFile = filepath.Join(folder, "models.json")
	return box
}
