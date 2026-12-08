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

const hookDenyReason = "Built-in harness tools are disabled; use Dyna's MCP tools or the allowed local tools."

// allowedBuiltinTools are the local agy built-ins kept enabled in PR 1 until Dyna's MCP
// file/shell tools replace them in PR 2, plus search_web which stays enabled.
var allowedBuiltinTools = map[string]bool{
	"read_file":   true,
	"write_file":  true,
	"edit_file":   true,
	"run_command": true,
	"manage_task": true,
	"search_web":  true,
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
	for _, server := range allowedServers {
		if server == "" {
			continue
		}
		if strings.HasPrefix(name, "mcp_"+server+"_") || strings.HasPrefix(name, server+"/") {
			return true
		}
	}
	if name != "call_mcp_tool" {
		return false
	}
	if len(rawArgs) == 0 || string(rawArgs) == "null" {
		return false
	}
	var args map[string]any
	if json.Unmarshal(rawArgs, &args) != nil {
		return false
	}
	for _, key := range []string{"ServerName", "serverName", "server"} {
		if server, ok := args[key].(string); ok && server != "" {
			return slices.Contains(allowedServers, server)
		}
	}
	return false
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

// HookCommandForBinary formats the shell command line that invokes `dyna agy-hook`.
func HookCommandForBinary(binary string) string {
	if binary == "" {
		return ""
	}
	safe := true
	for i := 0; i < len(binary); i++ {
		c := binary[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '/' || c == '_' || c == '.' || c == '-') {
			safe = false
			break
		}
	}
	if safe {
		return binary + " agy-hook"
	}
	return "'" + strings.ReplaceAll(binary, "'", `'\''`) + "' agy-hook"
}

// WriteAccountConfig atomically writes agy's hooks, skill exclusions, and strict permission
// settings under geminiDir without touching antigravity-oauth-token.
func WriteAccountConfig(geminiDir, hookCommand string, allowedServers []string) error {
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
		"allowNonWorkspaceAccess": false,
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
