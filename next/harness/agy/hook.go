package agy

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/resident-labs/dyna/contract"
)

// AllowedMCPServersEnv carries the comma-separated MCP server names this agy session may call
// through the PreToolUse hook.
const AllowedMCPServersEnv = "DYNA_ALLOWED_MCP_SERVERS"

// SearchWebEnv passes an ordinary session's explicit agy search grant to its hook.
const SearchWebEnv = "DYNA_AGY_SEARCH_WEB"

// CoreToolsEnv marks core-tools-only agy sessions so the hook never suggests legacy tool_search or call_mcp_tool.
const CoreToolsEnv = "DYNA_AGY_CORE_TOOLS"

const hookDenyReason = "This tool is disabled; use call_mcp_tool with a configured MCP server."
const coreHookDenyReason = "This tool is disabled; use the configured sandbox MCP tools (mcp_sandbox_read, mcp_sandbox_write, mcp_sandbox_edit, mcp_sandbox_bash, mcp_sandbox_job)."

// Resolve this deployment's binary rather than assuming a box mount inside
// the runtime container. Missing allowlist or unavailable hook means deny.
func hookCommand(binary string) string {
	quoted := "'" + strings.ReplaceAll(binary, "'", `'\''`) + "'"
	return `sh -c '[ -n "$DYNA_ALLOWED_MCP_SERVERS" ] && "$1" agy-hook || echo "{\"decision\":\"deny\"}"' dyna ` + quoted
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
		if trimmed != "" && contract.ValidateMCPName(trimmed) != nil {
			return nil
		}
		if trimmed != "" && !slices.Contains(names, trimmed) {
			names = append(names, trimmed)
		}
	}
	return names
}

func allowedMCPServers(servers []MCPServer) []string {
	var names []string
	for _, s := range servers {
		names = append(names, s.Name)
	}
	return names
}

// EvaluateHookInput evaluates one PreToolUse hook stdin payload against the allowlist.
// Invalid JSON or missing tool names fail closed.
func EvaluateHookInput(raw []byte, allowedServers []string) HookDecision {
	coreTools := os.Getenv(CoreToolsEnv) == "1"
	deny := HookDecision{Decision: "deny", Reason: hookDenyReason}
	if coreTools {
		deny.Reason = coreHookDenyReason
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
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
	if isAllowedTool(name, args, allowedServers, os.Getenv(SearchWebEnv) == "1") {
		return HookDecision{Decision: "allow"}
	}
	if name == "read_file" && slices.Contains(allowedServers, "sandbox") {
		if coreTools {
			deny.Reason = `Native reads are disabled. For workspace files use mcp_sandbox_read with {"path":"..."}.`
		} else if len(allowedServers) == 1 {
			deny.Reason = `Native reads are disabled. For workspace files use call_mcp_tool {"ServerName":"sandbox","ToolName":"read","Arguments":{"path":"..."}}.`
		} else {
			// Legacy mode: the CLI points at runtime-local schema files even when the session
			// has no filesystem access there. Give the equivalent scoped lookup.
			deny.Reason = `Native reads are disabled. For .../mcp/SERVER/TOOL.json use call_mcp_tool {"ServerName":"sandbox","ToolName":"tool_search","Arguments":{"server":"SERVER","tool":"TOOL"}}. For workspace files use sandbox read with {"path":"..."}.`
		}
	}
	return deny
}

// isAllowedTool reports whether a tool call is permitted by both the PreToolUse hook and
// ACP session/request_permission gating.
func isAllowedTool(name string, rawArgs json.RawMessage, allowedServers []string, searchWeb bool) bool {
	if name == "" || len(allowedServers) == 0 {
		return false
	}
	if searchWeb && name == "search_web" {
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
	raw, err := io.ReadAll(io.LimitReader(in, 4<<20+1))
	if err != nil || len(raw) > 4<<20 {
		raw = nil
	}
	decision := EvaluateHookInput(raw, ParseAllowedServersEnv(allowedServersEnv))
	data, err := json.Marshal(decision)
	if err != nil {
		return
	}
	_, _ = out.Write(append(data, '\n'))
}

// writeAccountConfig returns the exact policy bytes that the ACP launcher
// checks before launch. The token is never part of this set.
func writeAccountConfig(geminiDir string, allowedServers []string, legacyBox bool) (map[string][]byte, error) {
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	configDir := filepath.Join(geminiDir, "config")
	appDir := filepath.Join(geminiDir, "antigravity-acp")
	for _, dir := range []string{geminiDir, configDir, appDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create agy private state: %w", err)
		}
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("invalid agy private directory: %s", filepath.Base(dir))
		}
	}
	hooks := map[string]any{
		"dyna-deny-builtins": map[string]any{
			"PreToolUse": []map[string]any{
				{
					"matcher": "*",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": hookCommand(binary),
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
		allow = append(allow, "mcp("+server+"/*)")
	}
	settings := map[string]any{
		"agentMode":               "",
		"toolPermission":          "strict",
		"allowNonWorkspaceAccess": legacyBox,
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
	policy := map[string][]byte{}
	for path, value := range map[string]any{
		filepath.Join(configDir, "hooks.json"):  hooks,
		filepath.Join(configDir, "skills.json"): skills,
		filepath.Join(appDir, "settings.json"):  settings,
	} {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return nil, err
		}
		data = append(data, '\n')
		if err := writePolicyFile(path, data); err != nil {
			return nil, fmt.Errorf("write agy %s: %w", filepath.Base(path), err)
		}
		policy[path] = data
	}
	return policy, nil
}

func writePolicyFile(path string, data []byte) error {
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
