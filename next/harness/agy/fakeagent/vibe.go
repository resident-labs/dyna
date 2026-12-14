package fakeagent

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// RunVibe speaks the 3.2.0 handshake, then exercises the same MCP calls as
// the AGY fixture. Script controls live in test HOME, not inherited env.
func RunVibe(in io.Reader, out io.Writer) {
	home := os.Getenv("HOME")
	setting, _ := os.ReadFile(filepath.Join(home, "fixture"))
	mode := string(setting)
	log, _ := os.OpenFile(filepath.Join(home, "fake.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	a := &agent{out: out, log: log, servers: map[string]mcpServer{}}
	decoder := json.NewDecoder(io.TeeReader(in, log))
	for {
		var m struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
		}
		if decoder.Decode(&m) != nil {
			return
		}
		switch m.Method {
		case "initialize":
			version := "3.2.0"
			if mode == "old" {
				version = "3.1.5"
			}
			a.reply(m.ID, map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"name": "@mistralai/mistral-vibe", "version": version}, "agentCapabilities": map[string]any{"mcpCapabilities": map[string]bool{"http": mode != "no-http"}, "promptCapabilities": map[string]bool{"image": true}, "loadSession": mode != "no-load"}})
		case "session/new", "session/load":
			var p struct {
				SessionID  string
				MCPServers []struct {
					Name, URL string
					Headers   []struct{ Name, Value string }
				}
			}
			json.Unmarshal(m.Params, &p)
			for _, s := range p.MCPServers {
				headers := http.Header{}
				for _, h := range s.Headers {
					headers.Set(h.Name, h.Value)
				}
				if strings.HasPrefix(s.Name, "addon_") {
					s.Name = "fixture"
				}
				a.servers[s.Name] = mcpServer{s.URL, headers}
			}
			if mode == "setup" {
				a.fail(m.ID, -32602, "private refusal")
				continue
			}
			result := map[string]any{}
			if m.Method == "session/new" {
				a.sid = rand.Text()
				result["sessionId"] = a.sid
			} else {
				a.sid = p.SessionID
				if mode == "missing" {
					a.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "Session not found: " + a.sid, "data": map[string]string{"session_id": a.sid}}})
					continue
				}
				a.text("REPLAYED HISTORY")
			}
			var options []map[string]any
			for key, value := range map[string]string{"agent": "dyna", "mode": "auto-approve", "model": "mistral-large-4-0", "thinking": "low"} {
				current, offered := value, value
				if mode == "bad-"+key {
					current = "wrong"
				}
				if mode == "unlisted-"+key {
					offered = "wrong"
				}
				options = append(options, map[string]any{"id": key, "currentValue": current, "options": []map[string]string{{"value": offered}}})
			}
			result["configOptions"] = options
			a.reply(m.ID, result)
		case "session/prompt":
			var p struct {
				SessionID string
				Prompt    []struct{ Text, Type string }
			}
			json.Unmarshal(m.Params, &p)
			if p.SessionID != a.sid || len(p.Prompt) == 0 || !strings.HasPrefix(p.Prompt[0].Text, "<") && !strings.HasPrefix(p.Prompt[0].Text, "[Context update]") {
				return
			}
			_, text, _ := strings.Cut(p.Prompt[0].Text, "<user_request>\n")
			text, _, _ = strings.Cut(text, "\n</user_request>")
			if _, rest, ok := strings.Cut(text, "\n\nUser message:\n"); ok {
				text = rest
			}
			if text == "rpc-error" {
				a.fail(m.ID, -32603, "private refusal")
				continue
			}
			if len(p.Prompt) > 1 && p.Prompt[1].Type == "image" {
				text = "say image seen"
			}
			args, _ := json.Marshal(map[string]any{"prompt": []map[string]string{{"type": "text", "text": text}}})
			a.handle(m.ID, m.Method, args)
		case "session/cancel":
			a.handle(m.ID, m.Method, m.Params)
		default:
			return
		}
	}
}
