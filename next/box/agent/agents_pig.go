package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/santhosh-tekuri/jsonschema/v6"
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
	// Workspace runs the turn's exec calls.
	Workspace compute.Dispatcher
	// GitHub is the private engine client when built-in reads are granted.
	GitHub *http.Client
}

// Agent grants never fall back to normal session defaults or native tools.
func validAgentTools(tools []string) bool {
	return len(tools) > 0 && !slices.ContainsFunc(tools, func(name string) bool { return !slices.Contains(contract.AgentTools, name) })
}

// openAgent opens the role's local PiG session with exactly its workspace grants.
func openAgent(ctx context.Context, box agentBox, models ModelsConfig, turn contract.AgentTurn, dir string, schema *jsonschema.Schema, toolCall func()) (agentSession, error) {
	if !validAgentTools(turn.Tools) {
		return nil, errors.New("workflow needs explicit workspace tool grants")
	}
	agentDir, workdir, core, notice, post := box.AgentDir, box.Workdir, box.Core, box.Notice, box.Post
	folder := filepath.Join(agentDir, "agents", turn.Key())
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
	c.New, c.Instructions, c.Bare, c.ShellPrefix = !turn.Persist, agentInstructions(core, turn), true, box.Shell
	// PiG's own tools serve the grant, all but exec.
	c.Tools = slices.Clone(turn.Tools)
	var workspace []compute.Tool
	if turn.Exec() {
		c.Tools = slices.DeleteFunc(c.Tools, func(name string) bool { return name == "bash" })
		workspace = []compute.Tool{execTool(box.Workspace, agentExecDescription)}
	}
	return openAgentSession(ctx, c, turn, workspace, box.GitHub, schema, toolCall, func(ctx context.Context, _ string, text string, paths []string) error {
		return post(ctx, turn.ID, text, paths)
	})
}

// openAgentSession opens PiG with the agent's tool list: workspace and what its turn adds, beside the built-in ones c names.
func openAgentSession(ctx context.Context, c pig.Config, turn contract.AgentTurn, workspace []compute.Tool, github *http.Client, schema *jsonschema.Schema, toolCall func(), post sendAgentPost) (agentSession, error) {
	tools, posting := workflowTools(ctx, workspace, turn, github, schema, post)
	c.Workflow = true
	c.ReadBatch = retryMissingReads(tools)
	server, err := servePigTools(ctx, tools, func() contract.TurnID { return contract.TurnID(turn.ID) })
	if err != nil {
		return nil, err
	}
	c.Servers = []acp.MCPServer{sandboxServer(server)}
	c.Tools = append(c.Tools, compute.Names(tools)...)
	if schema != nil {
		c.ResultTool = resultTool
		c.Instructions += "\n\n" + schemaInstructions(turn.Schema)
	}
	session, err := pig.Open(ctx, c)
	if err != nil {
		server.Close()
		return nil, err
	}
	if c.SkipBuiltinTools {
		if err := session.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextCwd, Text: turn.Dir}}); err != nil {
			return nil, errors.Join(err, session.Close(), server.Close())
		}
	}
	session.Activity = func(_ contract.TurnID, kind contract.ActivityKind, _ string) {
		if kind == contract.ActivityTool {
			toolCall()
		}
	}
	return posting.wrap(&providerAgentSession{session, server}), nil
}

// workerConfig is what an in-box agent opens with, on the box-wide config: its own tree, its profile's model and compaction trigger, its own models.json
// in folder, and a session file of its own, so that agents never resume one another's.
func workerConfig(box pig.Config, profile contract.WorkflowProfile, folder, dir string) pig.Config {
	box.Dir, box.Model, box.CompactTokens, box.New = dir, profile.Model, profile.CompactTokens, true
	box.ModelInstructions = profile.ModelInstructions
	box.ModelsFile = filepath.Join(folder, "models.json")
	return box
}
