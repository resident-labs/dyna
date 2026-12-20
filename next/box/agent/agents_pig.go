package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"
	"github.com/resident-labs/dyna/contract"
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
	c.New, c.Instructions, c.Tools, c.Bare, c.ShellPrefix = !turn.Persist, core+"\n\n"+turn.Instructions, slices.Clone(turn.Tools), true, box.Shell
	return openAgentSession(ctx, c, turn, box.GitHub, schema, toolCall, func(ctx context.Context, _ string, text string, paths []string) error {
		return post(ctx, turn.ID, text, paths)
	})
}

type sendAgentPost func(context.Context, string, string, []string) error

func openAgentSession(ctx context.Context, c pig.Config, turn contract.AgentTurn, github *http.Client, schema *jsonschema.Schema, toolCall func(), post sendAgentPost) (agentSession, error) {
	c.Workflow = true
	if read := githubRead(github, turn); read != nil {
		c.Extensions = append(c.Extensions, extension.NamedInlineExtension{Name: read.Name, Factory: func(api extension.API) error {
			api.RegisterTool(*read)
			return nil
		}})
		c.Tools = append(c.Tools, read.Name)
	}
	if schema != nil {
		c.ResultTool = structuredOutput(schema)
		c.Tools = append(c.Tools, c.ResultTool.Name)
		c.Instructions += "\n\n" + schemaInstructions(turn.Schema)
	}
	var worker *postingAgent
	if turn.Post {
		worker = &postingAgent{next: make(chan struct{})}
		c.Extensions = append(c.Extensions, extension.NamedInlineExtension{Name: "agent-post", Factory: func(api extension.API) error {
			api.RegisterTool(worker.postTool(ctx, post))
			return nil
		}})
		c.Tools = append(c.Tools, "post")
	}
	session, err := pig.Open(ctx, c)
	if err != nil {
		return nil, err
	}
	if c.SkipBuiltinTools {
		if err := session.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextCwd, Text: turn.Dir}}); err != nil {
			return nil, errors.Join(err, session.Close())
		}
	}
	session.Activity = func(_ contract.TurnID, kind contract.ActivityKind, _ string) {
		if kind == contract.ActivityTool {
			toolCall()
		}
	}
	if worker != nil {
		worker.agentSession = session
		return worker, nil
	}
	return session, nil
}

// A blocked worker can keep its turn open for a steer. PiG still delivers the text, once, as ordinary input.
type postingAgent struct {
	agentSession
	mu   sync.Mutex
	next chan struct{}
}

func (a *postingAgent) Steer(ctx context.Context, input contract.TurnInput) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.agentSession.Steer(ctx, input); err != nil {
		return err
	}
	close(a.next)
	a.next = make(chan struct{})
	return nil
}

// postTool is an agent's post tool: text and files, to its parent only, so it has no recipient.
func (a *postingAgent) postTool(turn context.Context, send sendAgentPost) extension.ToolDefinition {
	return extension.ToolDefinition{
		Name:          "post",
		Label:         "post",
		Description:   "Wake your parent with text and optional individual file paths. Your final answer goes to the script. If blocked on a decision, call post alone with waitForSteer: true to wait up to two minutes for the next steer, including a broadcast. Otherwise post returns immediately.",
		PromptSnippet: "Post to your parent",
		Parameters:    json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"paths":{"type":"array","items":{"type":"string"}},"waitForSteer":{"type":"boolean"}},"required":["text"],"additionalProperties":false}`),
		Execute: func(ctx context.Context, call string, args json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
			var input struct {
				Text         string   `json:"text"`
				Paths        []string `json:"paths"`
				WaitForSteer bool     `json:"waitForSteer"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.AgentToolResult{}, err
			}
			if input.Text == "" && len(input.Paths) == 0 {
				return extension.AgentToolResult{}, errors.New("give text or paths")
			}
			var next <-chan struct{}
			if input.WaitForSteer {
				// A fast reply can arrive before the post call returns.
				a.mu.Lock()
				next = a.next
				a.mu.Unlock()
				input.Text = "Waiting up to two minutes for a steer.\n\n" + input.Text
			}
			if err := send(ctx, call, input.Text, input.Paths); err != nil {
				return extension.AgentToolResult{}, err
			}
			result := "Posted."
			if next != nil {
				select {
				case <-next:
					result = "Posted. A steer is queued; read it before continuing."
				case <-time.After(2 * time.Minute):
					result = "Posted. No steer in two minutes. This is not approval; report the blocker if you cannot proceed."
				case <-turn.Done():
					return extension.AgentToolResult{}, turn.Err()
				case <-ctx.Done():
					return extension.AgentToolResult{}, ctx.Err()
				}
			}
			return extension.AgentToolResult{Content: []ai.ToolResultMessageContent{ai.TextContent{Text: result}}}, nil
		},
	}
}

// workerConfig is what an in-box agent opens with, on the box-wide config: its own tree, its profile's model and compaction trigger, its own models.json
// in folder, and a session file of its own, so that agents never resume one another's.
func workerConfig(box pig.Config, profile contract.WorkflowProfile, folder, dir string) pig.Config {
	box.Dir, box.Model, box.CompactTokens, box.New = dir, profile.Model, profile.CompactTokens, true
	box.ModelInstructions = profile.ModelInstructions
	box.ModelsFile = filepath.Join(folder, "models.json")
	return box
}
