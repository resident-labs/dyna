package agy

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestParseAllowedServersEnv(t *testing.T) {
	if got := ParseAllowedServersEnv(""); len(got) != 0 {
		t.Fatalf("empty env = %v, want empty", got)
	}
	got := ParseAllowedServersEnv(" dyna , github , , dyna , sandbox ")
	want := []string{"dyna", "github", "sandbox"}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseAllowedServersEnv = %v, want %v", got, want)
	}
}

func TestRoomMCPHook(t *testing.T) {
	raw := []byte(`{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"my_fixture","ToolName":"ping"}}}`)
	for names, want := range map[string]string{"dyna": "deny", "dyna,my_fixture": "allow", "dyna,my_fixture,untrusted/*": "deny"} {
		if got := EvaluateHookInput(raw, ParseAllowedServersEnv(names)); got.Decision != want {
			t.Fatal(names, got)
		}
	}
}

func TestEvaluateHookInput(t *testing.T) {
	allowed := []string{"dyna", "sandbox", "github"}

	allowCases := []struct {
		name  string
		input string
	}{
		{"mcp dyna", `{"toolCall":{"name":"mcp_dyna_post","args":{"text":"hi"}}}`},
		{"mcp sandbox", `{"toolCall":{"name":"mcp_sandbox_bash","args":{"command":"ls"}}}`},
		{"mcp github", `{"toolCall":{"name":"mcp_github_issue_read","args":{}}}`},
		{"mcp slash form", `{"toolCall":{"name":"dyna/post"}}`},
		{"top-level tool", `{"name":"mcp_dyna_goal"}`},
		{"call_mcp_tool ServerName", `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"dyna","ToolName":"post"}}}`},
		{"call_mcp_tool serverName rawInput", `{"toolCall":{"name":"call_mcp_tool","rawInput":{"serverName":"github"}}}`},
		{"call_mcp_tool server", `{"toolCall":{"name":"call_mcp_tool","rawInput":{"server":"sandbox"}}}`},
	}
	for _, tc := range allowCases {
		got := EvaluateHookInput([]byte(tc.input), allowed)
		if got.Decision != "allow" || got.Reason != "" {
			t.Errorf("%s: got %+v, want allow", tc.name, got)
		}
	}

	denyCases := []struct {
		name  string
		input string
	}{
		{"invalid json", `{not json`},
		{"empty", ``},
		{"null", `null`},
		{"missing name", `{"toolCall":{}}`},
		{"non-string name", `{"toolCall":{"name":123}}`},
		{"bad toolCall type", `{"toolCall":"nope"}`},
		{"unlisted mcp server", `{"toolCall":{"name":"mcp_other_foo"}}`},
		{"mcp prefix without underscore", `{"toolCall":{"name":"mcp_dynas"}}`},
		{"call_mcp_tool unlisted server", `{"toolCall":{"name":"call_mcp_tool","args":{"ServerName":"other"}}}`},
		{"call_mcp_tool missing server", `{"toolCall":{"name":"call_mcp_tool","args":{}}}`},
		{"call_mcp_tool non-object args", `{"toolCall":{"name":"call_mcp_tool","args":"dyna"}}`},
		{"write_file", `{"toolCall":{"name":"write_file"}}`},
		{"edit_file", `{"toolCall":{"name":"edit_file"}}`},
		{"run_command", `{"toolCall":{"name":"run_command"}}`},
		{"manage_task", `{"toolCall":{"name":"manage_task"}}`},
		{"update_steps", `{"toolCall":{"name":"update_steps"}}`},
		{"send_message", `{"toolCall":{"name":"send_message"}}`},
		{"schedule", `{"toolCall":{"name":"schedule"}}`},
		{"invoke_subagent", `{"toolCall":{"name":"invoke_subagent"}}`},
		{"define_subagent", `{"toolCall":{"name":"define_subagent"}}`},
		{"manage_subagents", `{"toolCall":{"name":"manage_subagents"}}`},
		{"run_workflow", `{"toolCall":{"name":"run_workflow"}}`},
		{"swarm", `{"toolCall":{"name":"swarm"}}`},
		{"ask_question", `{"toolCall":{"name":"ask_question"}}`},
		{"list_resources", `{"toolCall":{"name":"list_resources"}}`},
		{"read_resource", `{"toolCall":{"name":"read_resource"}}`},
		{"read_url_content", `{"toolCall":{"name":"read_url_content"}}`},
		{"search_web", `{"toolCall":{"name":"search_web"}}`},
		{"unknown tool", `{"toolCall":{"name":"mystery_tool"}}`},
	}
	for _, tc := range denyCases {
		got := EvaluateHookInput([]byte(tc.input), allowed)
		if got.Decision != "deny" || got.Reason != hookDenyReason {
			t.Errorf("%s: got %+v, want deny with reason %q", tc.name, got, hookDenyReason)
		}
	}

	// A missing server list denies every call, even in an old box.
	if got := EvaluateHookInput([]byte(`{"toolCall":{"name":"mcp_dyna_post"}}`), nil); got.Decision != "deny" {
		t.Fatalf("mcp_dyna_post with no allowed servers = %+v, want deny", got)
	}
}

func TestNativeReadRefersToScopedDiscovery(t *testing.T) {
	input := []byte(`{"toolCall":{"name":"read_file","args":{"Path":"/runtime/mcp/dyna/session.json"}}}`)
	got := EvaluateHookInput(input, []string{"sandbox"})
	if got.Decision != "deny" || !strings.Contains(got.Reason, `"ToolName":"tool_search"`) || strings.Contains(got.Reason, "/runtime") {
		t.Fatal(got)
	}
	if got := EvaluateHookInput(input, nil); got.Decision != "deny" || got.Reason != hookDenyReason {
		t.Fatal(got)
	}
}

func TestRunHook(t *testing.T) {
	var out bytes.Buffer
	RunHook(strings.NewReader(`{"toolCall":{"name":"mcp_dyna_post"}}`), &out, "dyna,github")
	var dec HookDecision
	if err := json.Unmarshal(out.Bytes(), &dec); err != nil {
		t.Fatalf("unmarshal %q: %v", out.String(), err)
	}
	if dec.Decision != "allow" {
		t.Fatalf("got %+v, want allow", dec)
	}

	out.Reset()
	RunHook(strings.NewReader(`{"toolCall":{"name":"swarm"}}`), &out, "dyna")
	dec = HookDecision{}
	if err := json.Unmarshal(out.Bytes(), &dec); err != nil {
		t.Fatalf("unmarshal %q: %v", out.String(), err)
	}
	if dec.Decision != "deny" || dec.Reason == "" {
		t.Fatalf("got %+v, want deny", dec)
	}
}

func TestHookCommandFailsClosed(t *testing.T) {
	for _, env := range []string{"", "dyna"} {
		cmd := exec.Command("sh", "-c", hookCommand("/missing dyna's binary"))
		cmd.Env = []string{AllowedMCPServersEnv + "=" + env}
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != `{"decision":"deny"}` {
			t.Fatalf("missing config or binary: %q %v", out, err)
		}
	}
}

func TestWriteAccountConfig(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "antigravity-acp", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenPath, []byte("OPAQUE-TOKEN"), 0o600); err != nil {
		t.Fatal(err)
	}

	binary, _ := os.Executable()
	if _, err := writeAccountConfig(dir, []string{"dyna", "github"}, false); err != nil {
		t.Fatal(err)
	}

	// hooks.json
	var hooks map[string]struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	hooksBytes, err := os.ReadFile(filepath.Join(dir, "config", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(hooksBytes, &hooks); err != nil {
		t.Fatalf("hooks.json: %v", err)
	}
	group := hooks["dyna-deny-builtins"]
	if len(group.PreToolUse) != 1 || group.PreToolUse[0].Matcher != "*" || len(group.PreToolUse[0].Hooks) != 1 ||
		group.PreToolUse[0].Hooks[0].Type != "command" || group.PreToolUse[0].Hooks[0].Command != hookCommand(binary) {
		t.Fatalf("unexpected hooks.json: %s", hooksBytes)
	}

	// skills.json
	var skills struct {
		Exclude []string `json:"exclude"`
	}
	skillsBytes, err := os.ReadFile(filepath.Join(dir, "config", "skills.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(skillsBytes, &skills); err != nil {
		t.Fatalf("skills.json: %v", err)
	}
	if !slices.Equal(skills.Exclude, bundledSkillExcludes) {
		t.Fatalf("skills.json exclude = %v, want %v", skills.Exclude, bundledSkillExcludes)
	}

	// settings.json
	var settings struct {
		AgentMode               string `json:"agentMode"`
		ToolPermission          string `json:"toolPermission"`
		AllowNonWorkspaceAccess bool   `json:"allowNonWorkspaceAccess"`
		DisableSlashCommands    bool   `json:"disableSlashCommands"`
		Permissions             struct {
			Deny  []string `json:"deny"`
			Allow []string `json:"allow"`
		} `json:"permissions"`
	}
	settingsBytes, err := os.ReadFile(filepath.Join(dir, "antigravity-acp", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(settingsBytes, &settings); err != nil {
		t.Fatalf("settings.json: %v", err)
	}
	if settings.AgentMode != "" || settings.ToolPermission != "strict" || settings.AllowNonWorkspaceAccess || !settings.DisableSlashCommands {
		t.Fatalf("unexpected settings flags: %+v", settings)
	}
	wantDeny := []string{"read_url(*)", "execute_url(*)", "download_url(*)"}
	if !slices.Equal(settings.Permissions.Deny, wantDeny) {
		t.Fatalf("deny = %v, want %v", settings.Permissions.Deny, wantDeny)
	}
	wantAllow := []string{"mcp(dyna/*)", "mcp(github/*)"}
	if !slices.Equal(settings.Permissions.Allow, wantAllow) {
		t.Fatalf("allow = %v, want %v", settings.Permissions.Allow, wantAllow)
	}

	// OAuth token untouched, no temp files left behind.
	if got, err := os.ReadFile(tokenPath); err != nil || string(got) != "OPAQUE-TOKEN" {
		t.Fatalf("token file changed: %q %v", got, err)
	}
	for _, sub := range []string{"config", "antigravity-acp"} {
		if left, _ := filepath.Glob(filepath.Join(dir, sub, ".dyna-config-*")); len(left) != 0 {
			t.Fatalf("leftover temp files in %s: %v", sub, left)
		}
	}
}

func TestWriteAccountConfigConcurrent(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			servers := []string{"dyna"}
			if n%2 == 0 {
				servers = append(servers, "github")
			}
			if _, err := writeAccountConfig(dir, servers, false); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for _, rel := range []string{"config/hooks.json", "config/skills.json", "antigravity-acp/settings.json"} {
		data, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if err := json.Unmarshal(data, &v); err != nil {
			t.Fatalf("%s invalid json after concurrent writes: %v", rel, err)
		}
	}
}

func TestAcpArgsAndEnvironmentDropAllowedEnv(t *testing.T) {
	got := AcpArgs("/opt/agy/account")
	want := []string{
		"acp",
		"--gemini-dir", "/opt/agy/account",
		"--app-data-dir", "antigravity-acp",
		"--include-default-customizations=false",
		"--disable-telemetry",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("AcpArgs = %v, want %v", got, want)
	}
	login := AcpArgs("/tmp/login", "--login")
	wantLogin := []string{
		"acp", "--login",
		"--gemini-dir", "/tmp/login",
		"--app-data-dir", "antigravity-acp",
		"--include-default-customizations=false",
		"--disable-telemetry",
	}
	if !slices.Equal(login, wantLogin) {
		t.Fatalf("AcpArgs(--login) = %v, want %v", login, wantLogin)
	}

	env := Environment([]string{"DYNA_ALLOWED_MCP_SERVERS=evil", "dyna_allowed_mcp_servers=evil2", "KEEP=1"}, "/gd", "/tmp", "")
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), AllowedMCPServersEnv+"=") {
			t.Fatalf("ambient %s was not dropped: %v", AllowedMCPServersEnv, env)
		}
	}
}

func TestRequestPermissionAllowlist(t *testing.T) {
	h := &Harness{
		cfg: Config{
			MCPServers: []MCPServer{{Name: "dyna"}, {Name: "sandbox"}, {Name: "github"}},
		},
		sessionID: "s1",
		turn:      &turn{open: 1},
	}

	callPerm := func(toolCall map[string]any, options []map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"sessionId": "s1",
			"toolCall":  toolCall,
			"options":   options,
		})
		if err != nil {
			t.Fatal(err)
		}
		ans, err := h.handler().Request("session/request_permission", raw)
		if err != nil {
			t.Fatalf("request returned error: %v", err)
		}
		b, _ := json.Marshal(ans)
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return out
	}

	opts := []map[string]any{
		{"optionId": "allow-1", "kind": "allow_once"},
		{"optionId": "deny-1", "kind": "reject_once"},
	}

	// Allowed tools select allow_once.
	for _, tc := range []map[string]any{
		{"toolCallId": "c1", "name": "mcp_dyna_post"},
		{"toolCallId": "c2", "name": "mcp_sandbox_bash"},
		{"toolCallId": "c3", "name": "mcp_github_issue_read"},
		{"toolCallId": "c4", "name": "dyna/post"},
		{"toolCallId": "c5", "name": "call_mcp_tool", "rawInput": map[string]any{"ServerName": "sandbox"}},
	} {
		out := callPerm(tc, opts)
		outcome := out["outcome"].(map[string]any)
		if outcome["outcome"] != "selected" || outcome["optionId"] != "allow-1" {
			t.Errorf("tool %v: got %v, want selected allow-1", tc["name"], out)
		}
	}

	// Denied tools select reject_once.
	for _, tc := range []map[string]any{
		{"toolCallId": "d0a", "name": "read_file"},
		{"toolCallId": "d0b", "name": "write_file"},
		{"toolCallId": "d0c", "name": "edit_file"},
		{"toolCallId": "d0d", "name": "run_command"},
		{"toolCallId": "d0e", "name": "manage_task"},
		{"toolCallId": "d1", "name": "invoke_subagent"},
		{"toolCallId": "d2", "name": "swarm"},
		{"toolCallId": "d3", "name": "schedule"},
		{"toolCallId": "d4", "name": "run_workflow"},
		{"toolCallId": "d5", "name": "send_message"},
		{"toolCallId": "d6", "name": "update_steps"},
		{"toolCallId": "d7", "name": "ask_question"},
		{"toolCallId": "d8", "name": "list_resources"},
		{"toolCallId": "d9", "name": "read_resource"},
		{"toolCallId": "d10", "name": "read_url_content"},
		{"toolCallId": "d11", "name": "mcp_other_tool"},
		{"toolCallId": "d12", "name": "call_mcp_tool", "rawInput": map[string]any{"ServerName": "other"}},
		{"toolCallId": "d13", "name": "call_mcp_tool", "rawInput": "not-an-object"},
		{"toolCallId": "d13a", "name": "search_web"},
		{"toolCallId": "d14"},
	} {
		out := callPerm(tc, opts)
		outcome := out["outcome"].(map[string]any)
		if outcome["outcome"] != "selected" || outcome["optionId"] != "deny-1" {
			t.Errorf("denied tool %v: got %v, want selected deny-1", tc, out)
		}
	}

	// Denied tool with only allow_once offered falls back to cancelled.
	onlyAllow := []map[string]any{{"optionId": "allow-1", "kind": "allow_once"}}
	out := callPerm(map[string]any{"toolCallId": "d15", "name": "swarm"}, onlyAllow)
	if out["outcome"].(map[string]any)["outcome"] != "cancelled" {
		t.Fatalf("denied tool without reject option: got %v, want cancelled", out)
	}

	// interaction_ prompt stays cancelled even when reject_once is offered.
	out = callPerm(map[string]any{"toolCallId": "interaction_1", "name": "ask_question"}, opts)
	if out["outcome"].(map[string]any)["outcome"] != "cancelled" {
		t.Fatalf("interaction prompt: got %v, want cancelled", out)
	}
}

func TestSearchWebIsExplicitAndFailsClosedWithoutPolicy(t *testing.T) {
	t.Setenv(SearchWebEnv, "1")
	if slices.Contains(Environment(os.Environ(), "/gd", "/tmp/x", ""), SearchWebEnv+"=1") {
		t.Fatal("ambient env reached child hook")
	}
	for names, want := range map[string]string{"": "deny", "  ": "deny", "*": "deny", "dyna,bad__name": "deny", "dyna": "allow", "dyna,fixture": "allow"} {
		var out bytes.Buffer
		RunHook(strings.NewReader(`{"toolCall":{"name":"search_web"}}`), &out, names)
		var got HookDecision
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != want {
			t.Fatal(names, out.String(), err)
		}
	}
	h := &Harness{cfg: Config{MCPServers: []MCPServer{{Name: "dyna"}}}}
	if h.handler().Allow("search_web", nil) {
		t.Fatal("ambient env enabled runtime search")
	}
	h.cfg.SearchWeb = true
	if !h.handler().Allow("search_web", nil) {
		t.Fatal("explicit search grant was ignored")
	}
	if h.handler().Allow("new_builtin", nil) {
		t.Fatal("future builtin allowed")
	}
}

func TestPromptCannotOutlivePolicy(t *testing.T) {
	for _, rel := range []string{"config/hooks.json", "config/skills.json", "antigravity-acp/settings.json"} {
		t.Run(rel, func(t *testing.T) {
			h, r, c := open(t, nil, func(c *Config) { c.LegacyBox = false })
			if err := h.Bind(t.Context(), contract.ConversationStart{Generation: "generation-1"}); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(c.GeminiDir, rel)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Start(t.Context(), "t", []contract.TurnInput{input(1, "say hi")}, func() { t.Error("started") }); err == nil || len(r.prompts(t)) != 0 {
				t.Fatal(err, r.prompts(t))
			}
		})
	}
}

func TestWriteAccountConfigAllowsAgyOwnFiles(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(filepath.Join(configDir, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".migrated", "config.json", "mcp_config.json"} {
		if err := os.WriteFile(filepath.Join(configDir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	policy, err := writeAccountConfig(dir, []string{"dyna"}, false)
	if err != nil {
		t.Fatalf("writeAccountConfig failed with agy's own config files: %v", err)
	}
	for _, path := range []string{
		filepath.Join(configDir, "hooks.json"),
		filepath.Join(configDir, "skills.json"),
		filepath.Join(dir, "antigravity-acp", "settings.json"),
	} {
		if len(policy[path]) == 0 {
			t.Errorf("missing policy bytes for %s", path)
		}
	}
}

func TestLegacyBoxStillAcceptsItsInstalledCLIAndWritableSettings(t *testing.T) {
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "config", "existing.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	h, _, _ := open(t, map[string]string{"FAKE_AGY_VERSION": "agy_acp_server_1.5.18"}, func(c *Config) { c.GeminiDir = state; c.LegacyBox = true })
	path := filepath.Join(state, "antigravity-acp", "settings.json")
	settings, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(settings, []byte(`"allowNonWorkspaceAccess": true`)) {
		t.Fatal(string(settings), err)
	}
	// An older CLI can persist its own model/auth settings after launch.
	if err := os.WriteFile(path, []byte(`{"auth":{"type":"oauth-personal"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if res := start(t, h, "t", input(1, "say hi")); res.Final != "hi" {
		t.Fatal(res)
	}
}
