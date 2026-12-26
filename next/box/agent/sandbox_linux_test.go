package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/sandboxmcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/vibe"
)

// Give otherwise identical reads different pixels. Neither the path nor the
// order of ACP notifications can tell these calls apart.
type imageCalls struct{ compute.Dispatcher }

func (d imageCalls) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	if req.Tool == "read" {
		return contract.ToolResult{Content: []contract.ToolContent{{Type: "image", MimeType: "image/png", Data: base64.StdEncoding.EncodeToString([]byte(req.Call))}}}
	}
	return d.Dispatcher.Call(ctx, req)
}

func TestConcurrentSandboxTranscript(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessAgy, contract.HarnessVibe} {
		t.Run(string(adapter), func(t *testing.T) {
			hello := workerHello()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			scripts := newScriptBox(t)
			sandbox := sandboxmcp.New(append(compute.Tools(imageCalls{compute.New(nil).Bind(contract.ToolScope{Dir: dir})}, false, nil), execTool(scripts.exec.Bind(scripts.scope), false)), func() contract.TurnID { return "turn" })
			servers := []acp.MCPServer{{Name: "sandbox", URL: "http://127.0.0.1:12345", Headers: map[string]string{"X-Dyna-Conversation": "scoped"}}}
			var labels []string
			finished := map[string]bool{}
			activity := func(_ contract.TurnID, kind contract.ActivityKind, label string) {
				if kind == contract.ActivityTool {
					labels = append(labels, label)
				}
			}
			finish := func(_ contract.TurnID, event contract.ToolFinished) { finished[event.Call] = !event.Failed }
			var session acpHarness
			if adapter == contract.HarnessAgy {
				worker := fakeAgyWorker(t, &hello)
				h, err := agy.Open(ctx, worker.agyConfig(hello, t.TempDir(), dir, t.TempDir(), "", servers))
				if err != nil {
					t.Fatal(err)
				}
				h.Activity, h.Finished = activity, finish
				sandbox.Bind(h)
				session = h
			} else {
				worker := fakeVibeWorker(t, &hello)
				cfg := worker.vibeConfig(hello, t.TempDir(), dir, t.TempDir(), "", servers)
				cfg.Activity, cfg.Finished = activity, finish
				h, err := vibe.Prepare(cfg)
				if err != nil {
					t.Fatal(err)
				}
				sandbox.Bind(h)
				if err := h.Connect(ctx); err != nil {
					t.Fatal(err)
				}
				session = h
			}
			defer session.Close()
			if err := session.Bind(ctx, contract.ConversationStart{Generation: hello.Generation}); err != nil {
				t.Fatal(err)
			}
			call := func(id int, tool, args string) {
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, tool, args)
				w := httptest.NewRecorder()
				sandbox.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader(body)))
				if w.Code != 200 || strings.Contains(w.Body.String(), `"isError":true`) {
					t.Errorf("%s: %s", tool, w.Body)
				}
			}
			aborted := make(chan error, 1)
			result, err := session.Start(ctx, "turn", []contract.TurnInput{{Delivery: 1, Text: "hold"}}, func() {
				call(1, "write", `{"path":"a.txt","content":"one\ntwo\n"}`)
				var group sync.WaitGroup
				for i, path := range []string{"same.png", "same.png", "other.png"} {
					group.Go(func() { call(2+i, "read", fmt.Sprintf(`{"path":%q}`, path)) })
				}
				for i, line := range []string{"one", "two"} {
					group.Go(func() {
						call(5+i, "edit", fmt.Sprintf(`{"path":"a.txt","edits":[{"oldText":%q,"newText":%q}]}`, line, strings.ToUpper(line)))
					})
				}
				group.Wait()
				command, _ := json.Marshal(map[string]string{"command": awkward, "title": "Odd text", "toolSummary": "s"})
				call(7, "exec", string(command))
				go func() { aborted <- session.Abort(ctx) }()
			})
			if err != nil || result.Outcome != contract.TurnStopped {
				t.Fatal(result, err)
			}
			if err := <-aborted; err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(session.SessionFile())
			if err != nil {
				t.Fatal(err)
			}
			deliveries := map[contract.DeliverySeq]contract.TurnID{1: "turn"}
			items, _, _, err := pig.ReadTranscript(bytes.NewReader(data), deliveries, string(adapter), "", 0, 20)
			if err != nil || len(labels) != 7 || len(finished) != 7 {
				t.Fatalf("%v labels:%v finished:%v", err, labels, finished)
			}
			i := 0
			for _, item := range items {
				if item.Kind != contract.TranscriptTool {
					continue
				}
				if i >= len(labels) || !finished[item.ID] || item.Ended == nil || item.Failed || labels[i] != pig.ActivityLabel(item.Tool, []byte(item.Arguments)) {
					t.Fatalf("tool %d: %+v labels: %v", i, item, labels)
				}
				i++
				switch item.Tool {
				case "read":
					full, _, _, err := pig.ReadTranscript(bytes.NewReader(data), deliveries, string(adapter), item.ID, 0, 1)
					if item.Image == nil || err != nil || len(full) != 1 || full[0].ImageData != base64.StdEncoding.EncodeToString([]byte(item.ID)) {
						t.Fatalf("wrong image: %+v, %v", item, err)
					}
				case "write":
					if item.Diff != "+1 one\n+2 two" {
						t.Errorf("write diff %q", item.Diff)
					}
				case "edit":
					if !strings.Contains(item.Diff, "-") || !strings.Contains(item.Diff, "+") || strings.Contains(item.Arguments, "ONE") != strings.Contains(item.Diff, "+1 ONE") {
						t.Errorf("wrong edit: %+v", item)
					}
				case "bash":
					var args struct{ Command, Description string }
					if err := json.Unmarshal([]byte(item.Arguments), &args); err != nil || args.Command != awkward || args.Description != "Odd text" || !strings.Contains(item.Output, "${HOME} `x` \\n") {
						t.Errorf("wrong command: %+v", item)
					}
				default:
					t.Errorf("noncanonical name %q", item.Tool)
				}
			}
			if i != 7 {
				t.Errorf("got %d tools", i)
			}
		})
	}
}
