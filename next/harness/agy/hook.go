package agy

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// AllowedMCPServersEnv carries the comma-separated MCP server names this agy session may call
// through the PreToolUse hook.
const AllowedMCPServersEnv = "DYNA_ALLOWED_MCP_SERVERS"

// DefaultHookCommand is written to <GeminiDir>/config/hooks.json. Because /opt/agy/account is
// shared across boxes on a host, it only execs this box's dyna binary when DYNA_ALLOWED_MCP_SERVERS
// is set; older boxes without the env var fall through and allow tool calls during rollout.
const DefaultHookCommand = `sh -c '[ -n "$DYNA_ALLOWED_MCP_SERVERS" ] && exec /opt/dyna/bin/current/dyna agy-hook; echo "{\"decision\":\"allow\"}"'`

const hookDenyReason = "Built-in local tools are disabled; use Dyna's sandbox and configured MCP tools (or search_web)."

// allowedBuiltinTools are the agy built-ins kept enabled: search_web stays enabled per owner choice;
// file and shell operations go through Dyna's sandbox MCP server.
var allowedBuiltinTools = map[string]bool{
	"search_web": true,
}

var bundledSkillExcludes = []string{
	"agy-customizations",
	"antigravity_guide",
	"antigravity-guide",
	"conversations",
	"run-workflow",
	"swarm_monitor",
	"swarm_pane",
}

// HookDecision is the JSON object written to stdout by a PreToolUse command hook.
type HookDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// ParseAllowedServersEnv splits a comma-separated server list into deduplicated names.
func ParseAllowedServersEnv(raw string) []string {
	var names []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" && !slices.Contains(names, trimmed) {
			names = append(names, trimmed)
		}
	}
	return names
}

func allowedMCPServers(servers []MCPServer) []string {
	var names []string
	for _, s := range servers {
		trimmed := strings.TrimSpace(s.Name)
		if trimmed != "" && !slices.Contains(names, trimmed) {
			names = append(names, trimmed)
		}
	}
	return names
}

// EvaluateHookInput evaluates one PreToolUse hook stdin payload against the allowlist.
// Invalid JSON or missing tool names fail closed.
func EvaluateHookInput(raw []byte, allowedServers []string) HookDecision {
	deny := HookDecision{Decision: "deny", Reason: hookDenyReason}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return deny
	}
	tool := top
	if nested, ok := top["toolCall"]; ok && len(nested) > 0 && string(nested) != "null" {
		var tc map[string]json.RawMessage
		if err := json.Unmarshal(nested, &tc); err != nil || tc == nil {
			return deny
		}
		tool = tc
	}
	var name string
	if rawName, ok := tool["name"]; !ok || json.Unmarshal(rawName, &name) != nil || name == "" {
		return deny
	}
	args := tool["args"]
	if len(args) == 0 || string(args) == "null" {
		args = tool["rawInput"]
	}
	if isAllowedTool(name, args, allowedServers) {
		return HookDecision{Decision: "allow"}
	}
	return deny
}

// isAllowedTool reports whether a tool call is permitted by both the PreToolUse hook and
// ACP session/request_permission gating.
func isAllowedTool(name string, rawArgs json.RawMessage, allowedServers []string) bool {
	if name == "" {
		return false
	}
	if allowedBuiltinTools[name] {
		return true
	}
	server, _, _, ok := unwrapMCPTool(name, rawArgs, allowedServers)
	return ok && slices.Contains(allowedServers, server)
}

// unwrapMCPTool extracts the MCP server name, inner tool name, and inner arguments from either
// agy's lazy call_mcp_tool wrapper or a direct mcp_<server>_<tool> / <server>/<tool> call.
// ok is true when name is a recognized MCP call with a non-empty server name; tool may be empty
// for call_mcp_tool payloads that only name a server.
func unwrapMCPTool(name string, rawArgs json.RawMessage, knownServers []string) (server, tool string, inner any, ok bool) {
	if name == "" {
		return "", "", nil, false
	}
	if name == "call_mcp_tool" {
		if len(rawArgs) == 0 || string(rawArgs) == "null" {
			return "", "", nil, false
		}
		var args map[string]any
		if json.Unmarshal(rawArgs, &args) != nil || args == nil {
			return "", "", nil, false
		}
		for _, key := range []string{"ServerName", "serverName", "server"} {
			if s, found := args[key].(string); found && s != "" {
				server = s
				break
			}
		}
		if server == "" {
			return "", "", nil, false
		}
		for _, key := range []string{"ToolName", "toolName", "tool"} {
			if t, found := args[key].(string); found && t != "" {
				tool = t
				break
			}
		}
		for _, key := range []string{"Arguments", "arguments", "args"} {
			if v, exists := args[key]; exists && v != nil {
				inner = v
				break
			}
		}
		if inner == nil {
			inner = map[string]any{}
		}
		return server, tool, inner, true
	}
	for _, s := range knownServers {
		if s == "" {
			continue
		}
		if rest, found := strings.CutPrefix(name, "mcp_"+s+"_"); found && rest != "" {
			return s, rest, decodeToolArgs(rawArgs), true
		}
		if rest, found := strings.CutPrefix(name, s+"/"); found && rest != "" {
			return s, rest, decodeToolArgs(rawArgs), true
		}
	}
	// Fallback for mcp_<server>_<tool> when knownServers does not list the server (never match
	// already-formatted mcp__<server>__<tool> names).
	if rest, found := strings.CutPrefix(name, "mcp_"); found && !strings.HasPrefix(rest, "_") {
		if s, t, hasSep := strings.Cut(rest, "_"); hasSep && s != "" && t != "" {
			return s, t, decodeToolArgs(rawArgs), true
		}
	}
	return "", "", nil, false
}

func decodeToolArgs(raw json.RawMessage) any {
	var args any = map[string]any{}
	if len(raw) == 0 || string(raw) == "null" {
		return args
	}
	if json.Unmarshal(raw, &args) != nil || args == nil {
		return map[string]any{}
	}
	return args
}

// canonicalMCPToolName formats an unwrapped MCP tool name in PiG's transcript format:
// sandbox tools use plain names (read, write, edit, bash, job) and all other MCP servers
// use mcp__<server>__<tool>.
func canonicalMCPToolName(server, tool string) string {
	if server == "sandbox" {
		return tool
	}
	return "mcp__" + server + "__" + tool
}

// RunHook reads a PreToolUse payload from in and writes the JSON decision to out.
// It always produces a valid decision (failing closed on read or parse errors).
func RunHook(in io.Reader, out io.Writer, allowedServersEnv string) {
	raw, err := io.ReadAll(io.LimitReader(in, 4<<20))
	if err != nil {
		raw = nil
	}
	decision := EvaluateHookInput(raw, ParseAllowedServersEnv(allowedServersEnv))
	data, err := json.Marshal(decision)
	if err != nil {
		return
	}
	_, _ = out.Write(append(data, '\n'))
}

// WriteAccountConfig atomically writes agy's hooks, skill exclusions, and strict permission
// settings under geminiDir without touching antigravity-oauth-token.
func WriteAccountConfig(geminiDir, hookCommand string, allowedServers []string) error {
	if hookCommand == "" {
		hookCommand = DefaultHookCommand
	}
	configDir := filepath.Join(geminiDir, "config")
	appDir := filepath.Join(geminiDir, "antigravity-acp")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create agy config dir: %w", err)
	}
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		return fmt.Errorf("create agy app dir: %w", err)
	}
	hooks := map[string]any{
		"dyna-deny-builtins": map[string]any{
			"PreToolUse": []map[string]any{
				{
					"matcher": "*",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": hookCommand,
						},
					},
				},
			},
		},
	}
	skills := map[string]any{
		"exclude": bundledSkillExcludes,
	}
	allow := make([]string, 0, len(allowedServers))
	for _, server := range allowedServers {
		if trimmed := strings.TrimSpace(server); trimmed != "" {
			if entry := "mcp(" + trimmed + "/*)"; !slices.Contains(allow, entry) {
				allow = append(allow, entry)
			}
		}
	}
	settings := map[string]any{
		"agentMode":               "",
		"toolPermission":          "strict",
		"allowNonWorkspaceAccess": true,
		"disableSlashCommands":    true,
		"permissions": map[string]any{
			"deny": []string{
				"read_url(*)",
				"execute_url(*)",
				"download_url(*)",
			},
			"allow": allow,
		},
	}
	if err := writeJSONAtomic(filepath.Join(configDir, "hooks.json"), hooks); err != nil {
		return fmt.Errorf("write agy hooks.json: %w", err)
	}
	if err := writeJSONAtomic(filepath.Join(configDir, "skills.json"), skills); err != nil {
		return fmt.Errorf("write agy skills.json: %w", err)
	}
	if err := writeJSONAtomic(filepath.Join(appDir, "settings.json"), settings); err != nil {
		return fmt.Errorf("write agy settings.json: %w", err)
	}
	return nil
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(filepath.Dir(path), ".dyna-config-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
