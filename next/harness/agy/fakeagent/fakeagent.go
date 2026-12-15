// Package fakeagent is a scripted stand-in for `agy acp`, for tests. A test binary runs it when re-executed as the agent
// (see Run). Message shapes are the ones the spike recorded from agy 1.5.18 in /box/shared/agy-spike.
//
// The first text block of a prompt picks the behaviour:
//
//	say <text>     reply with the text, in two chunks
//	think          a thought chunk, then "thought"
//	tool           a tool call that asks permission, completes, then "tool done"
//	sandbox-image  read sample.jpg from the sandbox without reading stdin until MCP answers
//	addon-check    ping only the scoped fixture MCP server
//	dyna-check     read compact action help, then call the same Dyna tool twice
//	role-check     report scoped MCP calls and native session ID
//	role-tools     list sandbox tools after an unlisted job call is refused
//	role-result    submit a structured workflow result through MCP
//	role-wait-result  correct a rejected submission, then wait for session/cancel
//	role-closing, role-several, role-retry  structured workflow results in closing replies
//	role-limit-after, role-limit-only  a truncated reply with or without an earlier answer
//	hold           run until cancelled, or until another prompt steers it
//	stubborn       run forever and ignore session/cancel
//	quota          an upstream 429 as the chat text, then end_turn
//	forbidden      an upstream 403 as the chat text
//	validation     Google's VALIDATION_REQUIRED error body
//	fivexx         an upstream 503
//	tos            a TOS_VIOLATION as the chat text
//	rpcerror       a JSON-RPC error answer
//	refusal        stopReason refusal
//	maxtokens      stopReason max_tokens
//	crash          exit at once
//	/compact       reply "compacted"
//
// Environment: FAKE_AGY_LOG (file every received line is appended to, the answers to its permission requests included),
// FAKE_AGY_UNIQUE_SESSIONS (distinct native ids across concurrent agents),
// FAKE_AGY_VERSION, FAKE_AGY_NO_APPEND, FAKE_AGY_AUTH_FAIL (FAKE_AGY_AUTH_SUBSCRIPTION: the error is SUBSCRIPTION_REQUIRED), FAKE_AGY_MISSING (a session id resume refuses),
// FAKE_AGY_STARTUP_PERMISSION (ask permission once the session exists, with no prompt open), FAKE_AGY_NO_COMPACT, FAKE_AGY_REAUTH (session setup answers -32000 until authenticate has run twice),
// FAKE_AGY_NEW_FAIL (the session/new that would open this process's Nth session is refused once, with -32603).
package fakeagent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resident-labs/dyna/harness/agy/sessiondb"
)

// EnvVar is what a test sets in the re-executed process so its TestMain calls Run.
const EnvVar = "AGY_FAKE_AGENT"

type agent struct {
	out    io.Writer
	writeM sync.Mutex
	logM   sync.Mutex
	log    *os.File

	mu         sync.Mutex
	servers    map[string]mcpServer // transports offered in session/new or session/resume
	sid        string               // the session the updates are for
	gemini     string               // --gemini-dir
	sessions   int
	authCount  int
	newFailed  bool
	compaction bool // client opted in at initialize
	model      string
	thought    string
	held       chan string // the running "hold" prompt waits on this: "cancel" or "steer"
}

// Run serves the agent protocol on in and out until in ends.
func Run(in io.Reader, out io.Writer) {
	a := &agent{out: out, model: "gemini-4-neon", thought: "high"}
	for i, arg := range os.Args {
		if arg == "--gemini-dir" && i+1 < len(os.Args) {
			a.gemini = os.Args[i+1]
		}
	}
	if path := os.Getenv("FAKE_AGY_LOG"); path != "" {
		a.log, _ = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	}
	reader := bufio.NewReader(in)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		a.record(strings.TrimSpace(string(line)))
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &m) != nil || m.Method == "" {
			continue
		}
		a.handle(m.ID, m.Method, m.Params)
	}
}

func (a *agent) record(line string) {
	if a.log == nil {
		return
	}
	a.logM.Lock()
	defer a.logM.Unlock()
	fmt.Fprintln(a.log, line)
}

func (a *agent) send(v map[string]any) {
	v["jsonrpc"] = "2.0"
	data, _ := json.Marshal(v)
	a.writeM.Lock()
	defer a.writeM.Unlock()
	a.out.Write(append(data, '\n'))
}

func (a *agent) reply(id json.RawMessage, result any) {
	a.send(map[string]any{"id": id, "result": result})
}

func (a *agent) fail(id json.RawMessage, code int, message string) {
	a.send(map[string]any{"id": id, "error": map[string]any{"code": code, "message": message}})
}

func (a *agent) session() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sid
}

func (a *agent) update(update map[string]any) {
	a.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": a.session(), "update": update}})
}

// step writes a step into the session's log the way agy does, before the prompt's response.
func (a *agent) step(stepType int, payload string) {
	if err := sessiondb.AppendStep(a.gemini, a.session(), stepType, payload); err != nil {
		panic(err)
	}
}

func (a *agent) options() []map[string]any {
	choices := func(values ...string) []map[string]any {
		var out []map[string]any
		for _, v := range values {
			out = append(out, map[string]any{"value": v, "name": v})
		}
		return out
	}
	return []map[string]any{
		{"id": "model", "category": "model", "type": "select", "currentValue": a.model, "options": choices("gemini-4-neon", "gemini-3.8-flash", "claude-sonnet-5-5")},
		{"id": "thought_level", "category": "thought_level", "type": "select", "currentValue": a.thought, "options": choices("low", "medium", "high", "xhigh")},
	}
}

func (a *agent) handle(id json.RawMessage, method string, raw json.RawMessage) {
	switch method {
	case "initialize":
		// The client asks for protocol 2 as T3 does; the real agy answers 1 whatever it is asked.
		var ask struct {
			ProtocolVersion    int `json:"protocolVersion"`
			ClientCapabilities struct {
				Session struct{ Compaction json.RawMessage }
			}
		}
		json.Unmarshal(raw, &ask)
		a.compaction = string(ask.ClientCapabilities.Session.Compaction) == "{}"
		if ask.ProtocolVersion != 2 {
			a.fail(id, -32602, "unsupported protocol version")
			return
		}
		version := os.Getenv("FAKE_AGY_VERSION")
		if version == "" {
			version = "1.5.26"
		}
		meta := map[string]any{"antigravity": map[string]any{"tier": true, "systemPrompt": map[string]any{"append": true}}}
		if os.Getenv("FAKE_AGY_NO_APPEND") != "" {
			meta = nil
		}
		resume := map[string]any{"resume": map[string]any{}}
		if os.Getenv("FAKE_AGY_NO_RESUME") != "" {
			resume = map[string]any{}
		}
		a.reply(id, map[string]any{
			"protocolVersion":   1,
			"agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]any{"image": os.Getenv("FAKE_AGY_NO_IMAGE") == "", "audio": false, "embeddedContext": true}, "sessionCapabilities": resume, "_meta": meta},
			"agentInfo":         map[string]any{"name": "Antigravity ACP Server", "version": version},
			"authMethods":       []map[string]any{{"id": "oauth-personal", "name": "Log in with Google"}},
		})
	case "authenticate":
		a.authCount++
		if os.Getenv("FAKE_AGY_STALL_AUTH") != "" {
			return // keep reading stdin but never answer this request
		}
		if os.Getenv("FAKE_AGY_AUTH_SUBSCRIPTION") != "" {
			a.fail(id, -32603, "SUBSCRIPTION_REQUIRED")
			return
		}
		if os.Getenv("FAKE_AGY_AUTH_FAIL") != "" {
			a.fail(id, -32603, "No browser is available here to sign in")
			return
		}
		a.reply(id, map[string]any{"_meta": map[string]any{"antigravity": map[string]any{"tier": map[string]any{"name": "fake"}}}})
	case "session/new", "session/resume":
		if method == "session/resume" && os.Getenv("FAKE_AGY_RESUME_UNKNOWN") != "" {
			a.fail(id, -32602, "unexpected options")
			return
		}
		if method == "session/resume" && os.Getenv("FAKE_AGY_RESUME_RESTRICTION") != "" {
			a.fail(id, -32603, "Error 403, Message: Your account is restricted (TOS_VIOLATION), Status: PERMISSION_DENIED")
			return
		}
		if os.Getenv("FAKE_AGY_REAUTH") != "" && a.authCount < 2 {
			a.fail(id, -32000, "authentication required")
			return
		}
		var p struct {
			SessionID  string `json:"sessionId"`
			MCPServers []struct {
				Name, URL string
				Headers   []struct{ Name, Value string }
			}
		}
		json.Unmarshal(raw, &p)
		a.servers = map[string]mcpServer{}
		for _, server := range p.MCPServers {
			headers := make(http.Header)
			for _, h := range server.Headers {
				headers.Add(h.Name, h.Value)
			}
			a.servers[server.Name] = mcpServer{server.URL, headers}
		}
		if method == "session/resume" && p.SessionID != "" && p.SessionID == os.Getenv("FAKE_AGY_MISSING") {
			a.fail(id, -32602, "session not found")
			return
		}
		a.mu.Lock()
		if n, _ := strconv.Atoi(os.Getenv("FAKE_AGY_NEW_FAIL")); method == "session/new" && a.sessions+1 == n && !a.newFailed {
			a.newFailed = true
			a.mu.Unlock()
			a.fail(id, -32603, "could not create the conversation")
			return
		}
		a.sessions++
		sid := fmt.Sprintf("fake-session-%d", a.sessions)
		if os.Getenv("FAKE_AGY_UNIQUE_SESSIONS") != "" {
			sid = fmt.Sprintf("%s-%d", sid, os.Getpid())
		}
		if method == "session/resume" {
			sid = p.SessionID
		}
		a.sid = sid
		a.mu.Unlock()
		// agy has created its conversations directory by now.
		os.MkdirAll(filepath.Join(a.gemini, "antigravity-acp", "conversations"), 0o700)
		mode := "default"
		if m := os.Getenv("FAKE_AGY_MODE"); m != "" {
			mode = m
		}
		result := map[string]any{"configOptions": a.options(), "modes": map[string]any{"currentModeId": mode, "availableModes": []map[string]any{{"id": "default"}, {"id": "plan"}}}}
		if method == "session/new" {
			result["sessionId"] = sid
		}
		a.reply(id, result)
		cmds := []map[string]any{{"name": "goal"}}
		if os.Getenv("FAKE_AGY_NO_COMPACT") == "" {
			cmds = append(cmds, map[string]any{"name": "compact"})
		}
		a.update(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": cmds})
		if os.Getenv("FAKE_AGY_STARTUP_PERMISSION") != "" {
			go a.permission("startup")
		}
	case "session/set_mode":
		a.reply(id, map[string]any{})
	case "session/set_config_option":
		var p struct{ ConfigID, Value string }
		json.Unmarshal(raw, &p)
		if p.ConfigID == "thought_level" && os.Getenv("FAKE_AGY_FAIL_THOUGHT") != "" {
			a.fail(id, -32602, "invalid thought level")
			return
		}
		a.mu.Lock()
		if p.ConfigID == "model" {
			a.model = p.Value
		} else {
			a.thought = p.Value
		}
		a.mu.Unlock()
		a.reply(id, map[string]any{"configOptions": a.options()})
	case "session/cancel":
		a.mu.Lock()
		held := a.held
		a.mu.Unlock()
		if held != nil {
			select {
			case held <- "cancel":
			default:
			}
		}
	case "session/prompt":
		// Whether this prompt steers a running one is decided here, in the order the prompts arrive.
		var p struct {
			Prompt []struct{ Type, Text string } `json:"prompt"`
		}
		json.Unmarshal(raw, &p)
		// The user text is the last block that is not the runtime info, inside <user_request> the first time.
		text := ""
		for _, b := range p.Prompt {
			if !strings.HasPrefix(b.Text, "<runtime_info>") && !strings.HasPrefix(b.Text, "<external_") {
				text = b.Text
			}
		}
		if _, rest, ok := strings.Cut(text, "<user_request>\n"); ok {
			text = strings.TrimSuffix(rest, "\n</user_request>")
		}
		// A handoff puts the history ahead of the user's text (handoff.Prompt).
		if _, rest, ok := strings.Cut(text, "\n\nUser message:\n"); ok {
			text = rest
		}
		if text == "auto-summary" && a.compaction {
			a.update(map[string]any{"sessionUpdate": "compaction_update", "status": "completed", "compactionId": "auto"})
		}
		if text == "sandbox-image-help" {
			result, err := a.servers["sandbox"].call("tool_search", map[string]any{"server": "sandbox", "tool": "read"})
			if err != nil || result.IsError || !a.directHelp() {
				a.fail(id, -32603, "help refused")
				return
			}
			if a.compaction {
				a.update(map[string]any{"sessionUpdate": "compaction_update", "status": "completed", "compactionId": "after-help"})
			}
			text = "sandbox-image"
		}
		if text == "sandbox-image-silent" {
			// Forget earlier messages mid-prompt without notifying the client.
			// The sandbox declaration alone has to explain how to recover.
			result, err := a.servers["sandbox"].request("tools/list", map[string]any{})
			var tools []struct{ Name, Description string }
			if err != nil || json.Unmarshal(result.Tools, &tools) != nil {
				a.fail(id, -32603, "sandbox tool list unavailable")
				return
			}
			var bash string
			for _, tool := range tools {
				if tool.Name == "bash" {
					bash = tool.Description
				}
			}
			if !strings.Contains(bash, "dyna context show preamble") || !strings.Contains(bash, "dyna context show skills") {
				a.fail(id, -32603, "no recovery instructions on sandbox bash")
				return
			}
			text = "sandbox-image"
		}
		if text == "sandbox-image" {
			a.readImage(id) // Deliberately block the stdin reader, even for an image larger than its pipe.
			return
		}
		if a.servers["sandbox"].url != "" && len(p.Prompt) == 2 && strings.HasPrefix(p.Prompt[0].Text, "Sandbox read image ") && p.Prompt[1].Type == "image" {
			if os.Getenv("FAKE_AGY_IMAGE_ERROR") != "" {
				a.fail(id, -32602, "image refused")
				return
			}
			a.text("image seen")
			a.end(id, "end_turn")
			return
		}
		verb, _, _ := strings.Cut(text, " ")
		a.mu.Lock()
		steered := a.held
		if steered != nil && text == "stubborn" {
			steered = nil
		}
		var held chan string
		if steered == nil && (verb == "hold" || verb == "stubborn" || verb == "holdperm" || verb == "midsteer" || verb == "holdthink") {
			held = make(chan string, 4)
			a.held = held
		}
		a.mu.Unlock()
		go a.prompt(id, text, steered, held)
	default:
		if len(id) > 0 {
			a.fail(id, -32601, "method not found")
		}
	}
}

type mcpServer struct {
	url     string
	headers http.Header
}

type mcpResult struct {
	Tools             json.RawMessage
	Content           []struct{ Type, Text, Data, MimeType string }
	StructuredContent json.RawMessage
	IsError           bool
}

var mcpID atomic.Int64

func (s mcpServer) call(name string, args map[string]any) (*mcpResult, error) {
	return s.request("tools/call", map[string]any{"name": name, "arguments": args})
}

func (s mcpServer) request(method string, params map[string]any) (*mcpResult, error) {
	if s.url == "" {
		return nil, fmt.Errorf("no MCP server for %s", method)
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": mcpID.Add(1), "method": method, "params": params})
	req, err := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = s.headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var rpc struct{ Result *mcpResult }
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&rpc) != nil || rpc.Result == nil {
		return nil, fmt.Errorf("MCP rejected %s", method)
	}
	return rpc.Result, nil
}

func (a *agent) readImage(id json.RawMessage) {
	call := map[string]any{"toolCallId": "read1", "name": "mcp_sandbox_read", "rawInput": map[string]string{"path": "sample.jpg"}}
	a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
	result, err := a.servers["sandbox"].call("read", map[string]any{"path": "sample.jpg"})
	if err != nil || result.StructuredContent != nil {
		a.fail(id, -32603, "expected only an MCP receipt")
		return
	}
	var receipt []string
	for _, block := range result.Content {
		if block.Type != "text" {
			a.fail(id, -32603, "MCP image would be offloaded")
			return
		}
		receipt = append(receipt, block.Text)
	}
	status := "completed"
	if result.IsError {
		status = "failed"
	}
	a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": status, "rawOutput": map[string]string{"output": strings.Join(receipt, "\n")}}))
	a.end(id, "end_turn")
}

// permission asks as agy does for an allowlisted MCP tool call and logs the answer.
func (a *agent) permission(title string) {
	a.send(map[string]any{"id": "perm-" + title, "method": "session/request_permission", "params": map[string]any{
		"sessionId": a.session(),
		"toolCall":  map[string]any{"toolCallId": "call_1", "name": "mcp_dyna_post", "kind": "other", "title": title, "rawInput": map[string]any{"text": title}},
		"options":   []map[string]any{{"optionId": "allow", "name": "Allow", "kind": "allow_once"}, {"optionId": "deny", "name": "Deny", "kind": "reject_once"}},
	}})
}

var usage = map[string]any{"inputTokens": 100, "outputTokens": 20, "cachedReadTokens": 50, "cachedWriteTokens": 5, "thoughtTokens": 7, "totalTokens": 175}

func (a *agent) end(id json.RawMessage, reason string) {
	a.reply(id, map[string]any{"stopReason": reason, "usage": usage})
}

func (a *agent) text(s string) {
	a.update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": s}})
}

func (a *agent) prompt(id json.RawMessage, text string, steered, held chan string) {
	if steered != nil {
		if text == "steer404" {
			a.failStep(id, "Error 404, Message: not found, Status: NOT_FOUND", false)
			steered <- "steer"
			return
		}
		if text == "steerhang" {
			// Reproduce agy going IDLE after INVALID_ARGUMENT while prompts stay open.
			a.step(sessiondb.StepError, "INVALID_ARGUMENT (code 400): Request contains an invalid argument.")
			return
		}
		if text == "steerfailorphan" {
			// Answer the steer with an error step while leaving the first prompt unanswered.
			a.failStep(id, "Error 400, Message: Request contains an invalid argument., Status: INVALID_ARGUMENT", false)
			return
		}
		if text == "steer404orphan" {
			// Answer the steer with a retryable 404 while leaving the first prompt unanswered.
			a.failStep(id, "Error 404, Message: not found, Status: NOT_FOUND", false)
			return
		}
		if text != "quiet steer" {
			a.text("steer seen")
		}
		a.end(id, "end_turn")
		steered <- "steer"
		return
	}
	if strings.Contains(text, "addon-check") {
		result, err := a.servers["fixture"].call("ping", map[string]any{})
		if err != nil || result.IsError {
			a.fail(id, -32603, "add-on refused")
			return
		}
		a.text("addon OK")
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "dyna-check") {
		for _, lookup := range []struct {
			args map[string]any
			want string
		}{
			{map[string]any{"query": "goal"}, "dyna / goal"},
			{map[string]any{"server": "dyna", "tool": "goal"}, `"inputSchema"`},
		} {
			result, err := a.servers["sandbox"].call("tool_search", lookup.args)
			if err != nil || result.IsError || len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, lookup.want) {
				a.fail(id, -32603, "Dyna discovery failed")
				return
			}
		}
		for _, action := range []string{"help", "list", "list"} {
			result, err := a.servers["dyna"].call("goal", map[string]any{"action": action})
			if err != nil || result.IsError || len(result.Content) == 0 {
				a.fail(id, -32603, "Dyna call refused: "+action)
				return
			}
			if action != "help" {
				a.text(result.Content[0].Text)
			}
		}
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "role-wait-result") {
		held := make(chan string, 1)
		a.mu.Lock()
		a.held = held
		a.mu.Unlock()
		submit := func(answer string) bool {
			result, err := a.servers["dyna"].call("structured_output", map[string]any{"result": map[string]any{"answer": answer}})
			return err == nil && !result.IsError
		}
		if submit("invalid") || !submit("ok") || submit("ok") {
			a.fail(id, -32603, "expected exactly one accepted result")
			return
		}
		a.servers["dyna"].call("post", map[string]any{"text": "too late"})
		a.servers["sandbox"].call("read", map[string]any{"path": "too late"})
		if <-held == "cancel" {
			a.end(id, "cancelled")
		}
		return
	}
	if strings.Contains(text, "role-closing") || strings.Contains(text, "role-several") {
		a.text(`{"answer":`)
		a.text(`"ok"}`)
		if strings.Contains(text, "role-several") {
			a.update(map[string]any{"sessionUpdate": "usage_update"})
			a.text(`{"answer":"wrong"}`)
		}
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "role-limit-") {
		a.text(`{"answer":"ok"}`)
		a.update(map[string]any{"sessionUpdate": "usage_update"})
		if strings.Contains(text, "role-limit-after") {
			a.text(`{"answer":`)
		}
		a.end(id, "max_tokens")
		return
	}
	if strings.Contains(text, "role-retry") {
		a.text(`{"answer":"wrong"}`)
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "Your result was not accepted:") &&
		(strings.Contains(text, "Call dyna.structured_output") || strings.Contains(text, "return its path with dyna.structured_output")) {
		a.text(`{"answer":"ok"}`)
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "role-result") {
		result, err := a.servers["dyna"].call("structured_output", map[string]any{"result": map[string]any{"answer": "ok"}})
		if err != nil || result.IsError {
			a.fail(id, -32603, "structured output refused")
			return
		}
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "role-tools") {
		sandbox := a.servers["sandbox"]
		if result, err := sandbox.call("job", map[string]any{"action": "list"}); err != nil || !result.IsError {
			a.fail(id, -32603, "expected refusal of session jobs")
			return
		}
		result, err := sandbox.request("tools/list", map[string]any{})
		if err != nil || len(result.Tools) == 0 {
			a.fail(id, -32603, "sandbox tool list unavailable")
			return
		}
		a.text(string(result.Tools))
		a.end(id, "end_turn")
		return
	}
	if strings.Contains(text, "role-check") {
		ok := func(server, tool string, args map[string]any) bool {
			result, err := a.servers[server].call(tool, args)
			return err == nil && !result.IsError
		}
		report, _ := json.Marshal(map[string]any{
			"session": a.session(),
			"read":    ok("sandbox", "read", map[string]any{"path": "sample.txt"}),
			"write":   ok("sandbox", "write", map[string]any{"path": "role-write.txt", "content": "fixture"}),
			"bash":    ok("sandbox", "bash", map[string]any{"command": "echo fixture"}),
			"post":    ok("dyna", "post", map[string]any{"text": "fixture"}),
			"addon":   ok("fixture", "ping", map[string]any{}),
			"agent":   ok("dyna", "agent", map[string]any{"task": "fixture"}),
		})
		a.text(string(report))
		a.end(id, "end_turn")
		return
	}
	verb, rest, _ := strings.Cut(text, " ")
	switch verb {
	case "say":
		half := len(rest) / 2
		a.text(rest[:half])
		a.text(rest[half:])
		a.end(id, "end_turn")
	case "think":
		a.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hmm"}})
		a.text("thought")
		a.end(id, "end_turn")
	case "twopart":
		a.text("First part!")
		a.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "hmm"}})
		a.text("Second part.")
		a.end(id, "end_turn")
	case "tworeply":
		a.text("...cut Live Vulkan Boot Test #3!")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
		a.text("Watching PR #1870 CI.")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 20, "size": 100})
		a.end(id, "end_turn")
	case "midsteer":
		// Real agy mid-reply steer: prompt 1 is streaming when steer arrives, finishes its reply with usage_update, then prompt 2's reply follows.
		a.text("Hello ")
		reason := <-held
		a.mu.Lock()
		a.held = nil
		a.mu.Unlock()
		if reason == "cancel" {
			a.end(id, "cancelled")
			return
		}
		a.text("world!")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
		a.text("Got it.")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 20, "size": 100})
		a.end(id, "end_turn")
	case "toolusage":
		call := map[string]any{"toolCallId": "call_1", "name": "run_command", "kind": "execute", "title": "ls", "rawInput": map[string]any{"CommandLine": "ls"}}
		a.text("looking")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": "completed", "rawOutput": map[string]any{"output": "a.txt\n", "exit_code": 0}}))
		a.text("tool done")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 20, "size": 100})
		a.end(id, "end_turn")
	case "tool":
		input := map[string]any{"CommandLine": "ls", "toolSummary": "List files"}
		call := map[string]any{"toolCallId": "call_1", "name": "run_command", "kind": "execute", "title": "ls", "rawInput": input}
		a.text("looking")
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
		a.permission("ls")
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": "completed", "rawOutput": map[string]any{"output": "a.txt\n", "exit_code": 0}}))
		a.text("tool done")
		a.end(id, "end_turn")
	case "toolfail":
		call := map[string]any{"toolCallId": "call_1", "name": "run_command", "kind": "execute", "title": "false", "rawInput": map[string]any{"CommandLine": "false"}}
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": "completed", "rawOutput": map[string]any{"output": "exit 1\n", "exit_code": 1}}))
		a.text("failed")
		a.end(id, "end_turn")
	case "hold", "stubborn", "holdperm", "holdthink":
		if verb == "holdthink" {
			a.update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "thinking"}})
		}
		a.text("working")
		if verb == "stubborn" {
			select {}
		}
		reason := <-held
		a.mu.Lock()
		a.held = nil
		a.mu.Unlock()
		if reason == "cancel" {
			if verb == "holdperm" {
				a.permission("aborting") // asked while the aborted turn settles
				time.Sleep(100 * time.Millisecond)
			}
			a.end(id, "cancelled")
			return
		}
		a.text("after steer")
		a.end(id, "end_turn")
	// An upstream failure: agy shows it as chat text and ends the turn, and writes an error step to the session log.
	case "quota-confirmed", "quota-chat", "quota-mixed":
		const quota = "Error 429, Message: out [reason:QUOTA_EXHAUSTED quotaResetDelay:4m42s ], Status: RESOURCE_EXHAUSTED"
		if verb == "quota-chat" {
			a.text(quota)
			a.end(id, "end_turn")
			return
		}
		if verb == "quota-mixed" {
			a.step(sessiondb.StepError, "Error 403, Message: restricted, Status: PERMISSION_DENIED")
		}
		a.failStep(id, quota, false)
	case "quota":
		a.failStep(id, "Error 429, Message: You have exhausted your capacity on this model. Your quota will reset after 4m42s. Resets in 4m42s., Status: RESOURCE_EXHAUSTED", false)
	case "forbidden":
		a.failStep(id, "Error 403, Message: The caller does not have permission, Status: PERMISSION_DENIED", false)
	case "tos":
		a.failStep(id, "Error 403, Message: Your account is restricted (TOS_VIOLATION), Status: PERMISSION_DENIED", false)
	case "validation":
		a.failStep(id, "{\"error\": {\"code\": 403, \"status\": \"PERMISSION_DENIED\", \"details\": [{\"@type\": \"type.googleapis.com/google.rpc.ErrorInfo\", \"reason\": \"VALIDATION_REQUIRED\", \"domain\": \"cloudcode-pa.googleapis.com\", \"metadata\": {\"validation_url\": \"https://accounts.google.com/signin/continue?token=x\"}}]}}", false)
	case "fivexx":
		a.failStep(id, "Error 503, Message: backend unavailable, Status: UNAVAILABLE", false)
	case "notfound":
		a.failStep(id, "Error 404, Message: not found, Status: NOT_FOUND", false)
	case "notfoundlate":
		a.failStep(id, "Error 404, Message: not found, Status: NOT_FOUND", true)
	case "signature":
		a.failStep(id, "Error 400, Message: messages.3.content.0.thinking.signature: Field required, Status: INVALID_ARGUMENT", true)
	case "odd":
		a.failStep(id, "something nobody can parse", false)
	// The reply only says it: no error step, so it is no failure.
	case "quotatext":
		a.text("Error 429, Message: quota, Status: RESOURCE_EXHAUSTED")
		a.end(id, "end_turn")
	// A command that outlives the prompt: the response comes first, the command ends after FAKE_AGY_BG_MS, with a reply.
	case "bg":
		call := map[string]any{"toolCallId": "bg_1", "name": "run_command", "kind": "execute", "title": "sleep", "rawInput": map[string]any{"CommandLine": "sleep 1"}}
		a.text("started")
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
		a.end(id, "end_turn")
		delay, _ := time.ParseDuration(os.Getenv("FAKE_AGY_BG_DELAY"))
		time.Sleep(delay)
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": "completed", "rawOutput": map[string]any{"output": "slept"}}))
		a.text("background done")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
	// A late update of a session agy has left must not reach the turn.
	case "stale":
		a.send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "old-session", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "STALE"}}}})
		a.text("fresh")
		a.end(id, "end_turn")
	// A launch that completed whose child goes on, and a reply that comes after the turn ended.
	case "launch":
		call := map[string]any{"toolCallId": "call_9", "name": "invoke_subagent", "kind": "other", "title": "Invoke subagent", "rawInput": map[string]any{"Role": "r", "Prompt": "p"}}
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call", "status": "in_progress"}))
		a.update(merge(call, map[string]any{"sessionUpdate": "tool_call_update", "status": "completed"}))
		a.text("launched")
		a.end(id, "end_turn")
	case "late":
		a.text("ok")
		a.end(id, "end_turn")
		time.Sleep(400 * time.Millisecond)
		a.text("late reply")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
	// A failure, then a reply the agent streams on its own afterwards.
	case "quotalate":
		a.step(sessiondb.StepError, "Error 429, Message: quota, Status: RESOURCE_EXHAUSTED")
		a.text("Error 429")
		a.end(id, "end_turn")
		time.Sleep(400 * time.Millisecond)
		a.text("detached reply")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
	// A permission asked after the turn ended.
	case "permlate":
		a.text("ok")
		a.end(id, "end_turn")
		time.Sleep(400 * time.Millisecond)
		a.permission("late")
	// agy's own questions: a form, the legacy form and a question put as a permission.
	case "elicit":
		a.send(map[string]any{"id": "elicit-form", "method": "elicitation/create", "params": map[string]any{"mode": "form", "message": "q", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}})
		a.send(map[string]any{"id": "elicit-legacy", "method": "session/elicitation", "params": map[string]any{"mode": "form", "message": "q", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}})
		a.send(map[string]any{"id": "elicit-url", "method": "elicitation/create", "params": map[string]any{"mode": "url", "message": "q", "url": "https://example.com", "elicitationId": "e1"}})
		a.send(map[string]any{"id": "perm-question", "method": "session/request_permission", "params": map[string]any{"sessionId": a.session(), "toolCall": map[string]any{"toolCallId": "interaction_1", "title": "Pick"}, "options": []map[string]any{{"optionId": "a", "name": "A", "kind": "allow_once"}}}})
		a.text("asked")
		a.end(id, "end_turn")
	case "rejectprompt":
		a.fail(id, -32602, "invalid prompt parameters before accepting user input")
	case "rpcerror":
		a.fail(id, -32603, "boom")
	case "refusal":
		a.end(id, "refusal")
	case "maxtokens":
		a.text("cut")
		a.end(id, "max_tokens")
	case "crash":
		os.Exit(3)
	case "/compact":
		a.text("compacted")
		a.update(map[string]any{"sessionUpdate": "usage_update", "used": 1000, "size": 1048576})
		a.end(id, "end_turn")
	case "continue":
		if delay, err := time.ParseDuration(os.Getenv("FAKE_AGY_CONTINUE_DELAY")); err == nil && delay > 0 {
			time.Sleep(delay)
		}
		a.text("ok")
		a.end(id, "end_turn")
	default:
		a.text("ok")
		a.end(id, "end_turn")
	}
}

// failStep ends a turn as agy ends one on an upstream failure; reached: the model had answered before it.
func (a *agent) failStep(id json.RawMessage, text string, reached bool) {
	if reached {
		a.step(sessiondb.StepPlannerResponse, "answer")
	}
	a.step(sessiondb.StepError, text)
	a.text(text)
	a.end(id, "end_turn")
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

func (a *agent) directHelp() bool {
	result, err := a.servers["dyna"].call("post", map[string]any{"action": "help"})
	return err == nil && !result.IsError && len(result.Content) > 0
}
