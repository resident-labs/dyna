// Package vibe drives the official Mistral Vibe CLI in a provider worker.
// A generation owns one CLI session; the local mirror is never fed back to it.
package vibe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
)

type Config struct {
	Binary, Proxy, Home, EnvFile, AuthFile, Dir, SessionDir string
	Generation, Resume                                      string
	Model                                                   contract.ModelChoice
	Instructions, ModelInstructions, ToolInstructions       string
	CoreTools                                               bool
	MCPServers                                              []acp.MCPServer
	ReadFiles                                               harness.ReadFiles
	RestoreSkills                                           acp.RestoreSkills
	RestoreToolHelp                                         acp.RestoreToolHelp
	Activity                                                func(contract.TurnID, contract.ActivityKind, string)
	Finished                                                func(contract.TurnID, contract.ToolFinished)
	CancelTimeout                                           time.Duration
}

var (
	ErrStateLost = errors.New("Vibe conversation is missing")
	ErrSetup     = errors.New("Vibe could not confirm the requested session, model or tool policy")
)

// In 3.2.0 a nonempty enabled_tools is an allowlist. The unified runtime
// denies builtins without an enabled source tool, even in auto-approve mode.
// Never derive a glob from a room name (e.g. read_* enables read_file).
const tools = `enabled_tools = ["sandbox_*", "dyna_*", "github_*", "addon_*"]
`
const policy = tools + `default_agent = "dyna"
enabled_agents = ["dyna", "auto-approve"]
default_approval_policy = "auto-approve"
bypass_tool_permissions = true
outside_workdir = "deny"
enable_connectors = false
experimental_enable_document_library_connector = false
experimental_enable_mistral_mcp_connector = false
enable_subagents = false
enable_background_processes = false
include_project_context = false
enable_file_autocomplete = false
enable_pr_monitoring = false
auto_worktree = false
disabled_skills = ["*"]
experimental_enable_registry_skills = false
disabled_plugins = ["*"]
experimental_enable_remote_plugins = false
enable_telemetry = false
enable_otel = false
enable_update_checks = false
enable_auto_update = false
enable_notifications = false
`
const agent = tools + `instructions = "Use only the configured MCP tools. No native tools, files, shell, skills or subagents. The workspace is on a different machine."
`

func explicit(level contract.ThinkingLevel) bool { return level != "" && level != "native" }

// Prepare installs the policy only into a brand new private tree. A resumed
// worker must still have that policy and those exact opaque sign-in bytes.
func Prepare(c Config) (*Harness, error) {
	proxy, err := netip.ParseAddrPort(c.Proxy)
	if err != nil || !proxy.Addr().IsLoopback() || proxy.Port() == 0 || c.Generation == "" || c.Model.Provider != contract.ModelProviderMistral || c.Model.ID == "" {
		return nil, ErrSetup
	}
	if c.CancelTimeout == 0 {
		c.CancelTimeout = 10 * time.Second
	}
	h := &Harness{cfg: c, done: make(chan struct{}), mirror: filepath.Join(c.SessionDir, "vibe.jsonl")}
	home := filepath.Join(c.Home, "vibe")
	config := policy + "active_model = " + strconv.Quote(c.Model.ID) + "\n"
	if explicit(c.Model.Thinking) {
		config += fmt.Sprintf("[models.%q]\nthinking = %q\n", c.Model.ID, c.Model.Thinking)
	}
	h.adapter = acp.Adapter{Agent: "@mistralai/mistral-vibe", Version: "3.2.0", Protocol: 1,
		Policy:  map[string][]byte{filepath.Join(home, "config.toml"): []byte(config), filepath.Join(home, "agents", "dyna.toml"): []byte(agent)},
		Servers: slices.Clone(c.MCPServers),
		Command: func(tmp string) *exec.Cmd {
			cmd := exec.Command(c.Binary)
			cmd.Dir = c.Dir
			cmd.Env = []string{
				"HOME=" + c.Home, "VIBE_HOME=" + home, "TMPDIR=" + tmp,
				"VIBE_TEST_DISABLE_KEYRING=1", "PATH=/usr/bin:/bin", "LANG=C.UTF-8",
				"HTTPS_PROXY=http://" + c.Proxy, "HTTP_PROXY=http://" + c.Proxy, "NO_PROXY=127.0.0.1,localhost,::1",
			}
			return cmd
		}}
	for i, s := range h.adapter.Servers {
		switch s.Name {
		case "sandbox", "dyna", "github":
		default:
			h.adapter.Servers[i].Name = "addon_" + strconv.Itoa(i)
		}
	}
	// A scoped agent may retry after a fully joined first setup refusal.
	// In that case reuse the existing bytes under the same checks as a load.
	install := false
	if c.Resume == "" {
		err := os.Mkdir(home, 0700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		install = err == nil
	}
	if install {
		if err := os.Mkdir(filepath.Join(home, "agents"), 0700); err != nil {
			return nil, err
		}
		for path, content := range h.adapter.Policy {
			if err := os.WriteFile(path, content, 0600); err != nil {
				return nil, err
			}
		}
	} else if c.Resume != "" {
		if c.Resume != h.mirror {
			return nil, ErrStateLost
		}
		data, err := os.ReadFile(filepath.Join(c.SessionDir, "vibe-session.json"))
		var meta metadata
		if err != nil || json.Unmarshal(data, &meta) != nil || meta.Generation != c.Generation || meta.ID == "" {
			return nil, ErrStateLost
		}
		h.sent = true
		h.session = meta.ID
		h.baseline = meta.Baseline
		h.lastCompaction = meta.LastCompaction
		h.tools = meta.Tools
		h.bound = true
		savedMode := meta.ToolMode
		if savedMode == "" {
			savedMode = contract.ToolModeLegacy
		}
		h.toolMode = savedMode
		if savedMode != h.currentToolMode() && h.baseline != nil {
			h.baseline = maps.Clone(h.baseline)
			delete(h.baseline, string(contract.ContextPreamble))
		}
	}
	for name, source := range map[string]string{".env": c.EnvFile, "auth_mechanism.json": c.AuthFile} {
		data, err := os.ReadFile(source)
		if err != nil {
			return nil, ErrSetup
		}
		path := filepath.Join(home, name)
		if install {
			if err := os.WriteFile(path, data, 0600); err != nil {
				return nil, ErrSetup
			}
		} else if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, data) {
			return nil, ErrSetup
		}
	}
	return h, nil
}

type metadata struct {
	ID             string            `json:"id"`
	Generation     string            `json:"generation"`
	Baseline       map[string]string `json:"baseline,omitempty"`
	LastCompaction string            `json:"lastCompaction,omitempty"`
	Tools          acp.LoadedTools   `json:"loadedTools,omitempty"`
	ToolMode       contract.ToolMode `json:"toolMode,omitempty"`
}
type option struct {
	ID, CurrentValue string
	Options          []struct{ Value, Description string }
}

// Vibe admits only ask if enabled_agents names no approval policy. Naming
// one keeps the default agent in the picker too, so require that dyna won.
// Never edit config during negotiation: a requested level must be active
// and advertised, not just echoed as currentValue by the CLI.
func matches(options []option, model contract.ModelChoice) bool {
	need := map[string]string{"model": model.ID, "mode": "auto-approve", "agent": "dyna"}
	if explicit(model.Thinking) {
		need["thinking"] = string(model.Thinking)
	}
	for _, o := range options {
		if want, ok := need[o.ID]; ok {
			// Vibe 3.2.0 puts the alias in value and the actual API model
			// name in description. A built-in alias can name a different model.
			if o.CurrentValue != want || !slices.ContainsFunc(o.Options, func(v struct{ Value, Description string }) bool {
				return v.Value == want && (o.ID != "model" || v.Description == want)
			}) {
				return false
			}
			delete(need, o.ID)
		}
	}
	return len(need) == 0
}

// A cold 3.2.0 session/new returns the built-in picker before the account
// catalog arrives. Let a separate, tool-free CLI populate its private cache.
// It writes by atomic rename before updating its in-memory view, so join it
// and let a fresh CLI resolve the pin. The file is only a readiness signal.
func (h *Harness) warmCatalog(ctx context.Context) (err error) {
	path := filepath.Join(h.cfg.Home, "vibe", "model_catalog_cache.json")
	ready := func() (bool, error) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return false, ErrSetup
		}
		return true, nil
	}
	if ok, err := ready(); ok || err != nil {
		return err
	}
	// The CLI bounds a catalog fetch at 15s. Allow for its own startup.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	p, err := h.adapter.Launch(ctx, acp.Handler{})
	if err != nil {
		return err
	}
	defer func() {
		if stopErr := p.Close(); stopErr != nil {
			err = stopErr
		}
	}()
	var result struct{ SessionID string }
	params := map[string]any{"cwd": h.cfg.Dir, "mcpServers": []any{}}
	if p.Call(ctx, "session/new", params, &result) != nil || result.SessionID == "" || result.SessionID == h.session {
		return ErrSetup
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if ok, err := ready(); ok || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ErrSetup
		case <-p.Done():
			return ErrSetup
		case <-tick.C:
		}
	}
}

// Connect may be retried only before a prompt. Never turn a failed load
// into a new session. An unconfirmed join is not a clean setup refusal.
func (h *Harness) Connect(ctx context.Context) (err error) {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.closed || h.stopErr != nil || h.p != nil {
		return ErrSetup
	}
	defer func() {
		if err == ErrStateLost {
			h.lost.Store(true)
		}
		if err == acp.ErrStopUnconfirmed {
			close(h.done)
		}
	}()
	var p *acp.Process
	if err = h.warmCatalog(ctx); err == nil {
		p, err = h.adapter.Launch(ctx, acp.Handler{Notify: h.notify})
	}
	if err != nil {
		if errors.Is(err, acp.ErrStopUnconfirmed) {
			h.stopErr = acp.ErrStopUnconfirmed
			return h.stopErr
		}
		return ErrSetup
	}
	defer func() {
		if err != nil {
			if h.stopErr = p.Kill(); h.stopErr != nil {
				err = h.stopErr
			}
		}
	}()
	if !p.Capabilities.MCP.HTTP || !p.Capabilities.LoadSession || !p.Capabilities.Prompt.Image {
		return ErrSetup
	}
	method := "session/new"
	params := map[string]any{"cwd": h.cfg.Dir, "mcpServers": p.Servers}
	if h.session != "" {
		method = "session/load"
		params["sessionId"] = h.session
	}
	var result struct {
		SessionID     string
		ConfigOptions []option
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	callErr := p.Client.Call(ctx, method, params, &result)
	if !stop() {
		return ErrSetup
	}
	if callErr != nil {
		var rpc *acp.Error
		var data struct {
			ID string `json:"session_id"`
		}
		if h.session != "" && errors.As(callErr, &rpc) && rpc.Code == -32602 && rpc.Message == "Session not found: "+h.session && json.Unmarshal(rpc.Data, &data) == nil && data.ID == h.session {
			return ErrStateLost
		}
		return ErrSetup
	}
	if !matches(result.ConfigOptions, h.cfg.Model) {
		return ErrSetup
	}
	if h.session == "" {
		if result.SessionID == "" {
			return ErrSetup
		}
		h.session = result.SessionID
	} else if result.SessionID != "" && result.SessionID != h.session {
		return ErrSetup
	}
	h.p = p
	return nil
}

// Only acknowledged context is a baseline. A generation with no settled
// prompt cannot be parked; the mirror is never used to recreate a session.
func (h *Harness) save() error {
	h.mu.Lock()
	snap := metadata{
		ID:             h.session,
		Generation:     h.cfg.Generation,
		Baseline:       maps.Clone(h.baseline),
		LastCompaction: h.lastCompaction,
		Tools:          slices.Clone(h.tools),
		ToolMode:       h.toolMode,
	}
	h.mu.Unlock()
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(h.cfg.SessionDir, "vibe-session.json"), data, 0600)
}
