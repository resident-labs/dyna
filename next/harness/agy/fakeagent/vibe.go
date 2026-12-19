package fakeagent

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RunVibe speaks the 3.2.0 handshake, then exercises the same MCP calls as
// the AGY fixture. Script controls live in test HOME, not inherited env.
func RunVibe(in io.Reader, out io.Writer) {
	home := os.Getenv("HOME")
	setting, _ := os.ReadFile(filepath.Join(home, "fixture"))
	mode := string(setting)
	catalog := filepath.Join(os.Getenv("VIBE_HOME"), "model_catalog_cache.json")
	_, cacheErr := os.Stat(catalog)
	cold := os.IsNotExist(cacheErr)
	joined := filepath.Join(home, "warmup-done")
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
			a.reply(m.ID, map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"name": "@mistralai/mistral-vibe", "version": version}, "agentCapabilities": map[string]any{"mcpCapabilities": map[string]bool{"http": mode != "no-http"}, "promptCapabilities": map[string]bool{"image": mode != "no-image"}, "loadSession": mode != "no-load"}})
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
			// The real CLI starts a background fetch but answers the cold
			// session with its built-ins. Only a fresh process sees the catalog.
			model := "mistral-large-4-0"
			if cold {
				if m.Method != "session/new" || p.MCPServers == nil || len(p.MCPServers) != 0 {
					return
				}
			} else if mode == "catalog" {
				if _, err := os.Stat(joined); err != nil {
					return
				}
				model = "zai-glm-5-3-flash-vibe-free"
			}
			var options []map[string]any
			for key, value := range map[string]string{"agent": "dyna", "mode": "auto-approve", "model": model, "thinking": "low"} {
				current, offered := value, value
				if mode == "bad-"+key {
					current = "wrong"
				}
				if mode == "unlisted-"+key {
					offered = "wrong"
				}
				description := offered
				if mode == "alias" && key == "model" {
					description = "other-wire-id"
				}
				options = append(options, map[string]any{"id": key, "currentValue": current, "options": []map[string]string{{"value": offered, "description": description}}})
			}
			result["configOptions"] = options
			a.reply(m.ID, result)
			if cold {
				if mode == "catalog-exit" {
					return
				}
				if mode != "catalog-stall" {
					data := fmt.Sprintf(`{"private-fixture-account":{"stored_at_timestamp":%d,"payload":{"models":[{"id":"mistral-large-4-0","capabilities":{"vision":true}},{"id":"zai-glm-5-3-flash-vibe-free"}]}}}`, time.Now().Unix())
					if os.WriteFile(catalog+".tmp", []byte(data), 0600) != nil || os.Rename(catalog+".tmp", catalog) != nil {
						return
					}
				}
				// No second session or prompt in the warmup process.
				if decoder.Decode(&m) == io.EOF {
					_ = os.WriteFile(joined, nil, 0600)
				}
				return
			}
		case "session/prompt":
			var p struct {
				SessionID string
				Prompt    []struct{ Text, Type, Data, MimeType string }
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
			if text == "vibe-checkpoint" || text == "read-picture-compact" {
				a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "cp-1", "kind": "think", "_meta": map[string]string{"checkpoint_kind": "compaction"}, "status": "completed", "rawOutput": map[string]any{"trigger": "automatic", "error": nil}})
			}
			if text == "account-quota" {
				data := map[string]any{"reason": "usage_limit", "resetAt": time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}
				a.send(map[string]any{"id": m.ID, "error": map[string]any{"code": -31001, "message": "private refusal", "data": data}})
				continue
			}
			if text == "rpc-error" {
				a.fail(m.ID, -32603, "private refusal")
				continue
			}
			if text == "read-picture" || text == "read-picture-compact" {
				a.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "read1", "_meta": map[string]string{"tool_name": "sandbox_read"}, "status": "in_progress", "rawInput": map[string]string{"path": "sample.jpg"}})
				result, err := a.servers["sandbox"].call("read", map[string]any{"path": "sample.jpg"})
				a.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "read1", "status": "completed", "rawOutput": "lossy result"})
				if err != nil || result.IsError || len(result.Content) == 0 {
					return
				}
				im := result.Content[len(result.Content)-1]
				if im.Type != "image" {
					return
				}
				p.Prompt = append(p.Prompt, struct{ Text, Type, Data, MimeType string }{Type: im.Type, Data: im.Data, MimeType: im.MimeType})
			}
			if len(p.Prompt) > 1 && p.Prompt[1].Type == "image" {
				// Decode the native block and render the fixture's red/blue halves.
				block := p.Prompt[1]
				data, err := base64.StdEncoding.DecodeString(block.Data)
				if err != nil || block.MimeType != "image/jpeg" {
					return
				}
				img, err := jpeg.Decode(bytes.NewReader(data))
				if err != nil || img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
					return
				}
				l, _, _, _ := img.At(4, 4).RGBA()
				_, _, r, _ := img.At(24, 4).RGBA()
				if l < 60000 || r < 60000 {
					return
				}
				text = "say red left, blue right"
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
