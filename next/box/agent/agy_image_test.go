package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
	"github.com/resident-labs/dyna/harness/pig"
)

// The CLI can't read a large steer from its stdin until its HTTP call returns.
// It finishes the original prompt immediately after MCP, before processing the image.
func TestAgySandboxImage(t *testing.T) {
	dir := t.TempDir()
	img := image.NewRGBA(image.Rect(0, 0, 1024, 768))
	rand.New(rand.NewSource(42)).Read(img.Pix)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	if buf.Len() <= 128<<10 {
		t.Fatalf("image too small: %d", buf.Len())
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.jpg"), buf.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"success", "unsupported", "refused", "stale"} {
		t.Run(tc, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "agy.log")
			t.Setenv(fakeagent.EnvVar, "1")
			t.Setenv("FAKE_AGY_LOG", log)
			switch tc {
			case "unsupported":
				t.Setenv("FAKE_AGY_NO_IMAGE", "1")
			case "refused":
				t.Setenv("FAKE_AGY_IMAGE_ERROR", "1")
			}
			sandbox := sandboxmcp.New(compute.Tools(compute.New(nil).Bind(contract.ToolScope{Dir: dir}), false, nil), func() contract.TurnID { return "turn" })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Dyna-Conversation") != "scoped" {
					http.Error(w, "missing conversation scope", http.StatusForbidden)
					return
				}
				sandbox.ServeHTTP(w, r)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			h, err := agy.Open(ctx, agy.Config{
				Binary: exe, Dir: dir, GeminiDir: t.TempDir(), SessionDir: t.TempDir(), New: true,
				Model: contract.ModelChoice{ID: "gemini-3.8-flash"}, CancelTimeout: time.Second,
				MCPServers: []agy.MCPServer{{Name: "sandbox", URL: srv.URL, Headers: map[string]string{"X-Dyna-Conversation": "scoped"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			if err := h.Bind(ctx, contract.ConversationStart{Generation: "image"}); err != nil {
				t.Fatal(err)
			}
			sandbox.Bind(h)
			if tc == "stale" {
				// Begin the HTTP request in one turn and finish reading its body
				// in the next. The sender must already be bound to the first.
				in, out := io.Pipe()
				defer out.Close()
				req := httptest.NewRequest(http.MethodPost, "/", in)
				rec := httptest.NewRecorder()
				done := make(chan struct{})
				for _, id := range []contract.TurnID{"first", "second"} {
					res, err := h.Start(ctx, id, []contract.TurnInput{{Text: "say hello"}}, func() {
						if id == "first" {
							go func() { sandbox.ServeHTTP(rec, req); close(done) }()
							io.WriteString(out, "{")
						} else {
							io.WriteString(out, `"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"path":"sample.jpg"}}}`)
							out.Close()
							<-done
						}
					})
					if err != nil || res.Final != "hello" || res.Usage.InputTokens != 150 {
						t.Fatalf("%s: %+v %v", id, res, err)
					}
				}
				if !strings.Contains(rec.Body.String(), `"isError":true`) || !strings.Contains(rec.Body.String(), "no turn") {
					t.Fatalf("stale result %s", rec.Body)
				}
				return
			}
			inputs := []contract.TurnInput{{Delivery: 42, Text: "sandbox-image"}}
			res, err := h.Start(ctx, "turn", inputs, nil)
			if tc == "refused" {
				if err == nil || !strings.Contains(err.Error(), "-32602") {
					t.Fatalf("refusal: %+v, %v", res, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			recovered, done, err := h.Recover("turn", inputs)
			if err != nil {
				t.Fatal(err)
			}
			mirror, err := os.ReadFile(h.SessionFile())
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Count(mirror, []byte(`"role":"user"`)) != 1 || bytes.Contains(mirror, []byte("queued as a native image")) {
				t.Fatalf("unexpected user input or internal receipt in mirror (%d bytes)", len(mirror))
			}
			wire, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if tc == "unsupported" {
				if done || bytes.Contains(mirror, []byte(encoded)) || !bytes.Contains(mirror, []byte(`"isError":true`)) || !bytes.Contains(mirror, []byte("does not support")) || bytes.Count(wire, []byte(`"method":"session/prompt"`)) != 1 {
					t.Fatalf("unsupported: %s", mirror)
				}
				return
			}
			deliveries := map[contract.DeliverySeq]contract.TurnID{42: "turn"}
			items, _, _, err := pig.ReadTranscript(bytes.NewReader(mirror), deliveries, "agy", "", 0, 10)
			if err != nil || len(items) == 0 || items[0].Tool != "read" || items[0].Image == nil || items[0].Output != "Read image file [image/jpeg]" || items[0].Failed || items[0].ImageData != "" || bytes.Count(mirror, []byte(encoded)) != 1 {
				t.Fatalf("bad read preview: %+v, %v", items, err)
			}
			full, _, _, err := pig.ReadTranscript(bytes.NewReader(mirror), deliveries, "agy", items[0].Image.Item, 0, 1)
			if err != nil || len(full) != 1 || full[0].ImageData != encoded {
				t.Fatalf("lightbox image not preserved: %v", err)
			}
			if tc == "refused" {
				if done {
					t.Fatal("recovered a failed steer")
				}
				return
			}
			if res.Outcome != contract.TurnCompleted || res.Final != "image seen" || res.Usage.InputTokens != 300 || !done || recovered.Final != res.Final {
				t.Fatalf("result: %+v, recovery: %+v, %t", res, recovered, done)
			}
			if bytes.Count(wire, []byte(encoded)) != 1 || bytes.Count(wire, []byte(`"method":"session/prompt"`)) != 2 {
				t.Fatalf("expected exactly one image steer, log length %d", len(wire))
			}
			for _, line := range bytes.Split(wire, []byte("\n")) {
				if !bytes.Contains(line, []byte(encoded)) {
					continue
				}
				var msg struct {
					Params struct {
						SessionID string
						Prompt    []struct{ Type, Text, MimeType, Data string }
					}
				}
				if err := json.Unmarshal(line, &msg); err != nil {
					t.Fatal(err)
				}
				blocks := msg.Params.Prompt
				if msg.Params.SessionID != "fake-session-1" || len(blocks) != 2 || blocks[0].Type != "text" || !strings.Contains(blocks[0].Text, "untrusted") || blocks[1].Type != "image" || blocks[1].MimeType != "image/jpeg" || blocks[1].Data != encoded {
					t.Fatal("expected a labeled native image for this session")
				}
			}
		})
	}
}
