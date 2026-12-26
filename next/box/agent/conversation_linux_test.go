package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/compute"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/agy"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
	"github.com/resident-labs/dyna/harness/pig"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

func workerHello() contract.RuntimeHello {
	return contract.RuntimeHello{
		Session: "ses_one", Generation: "generation-one", Harness: contract.HarnessPig,
		Model:          contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "test-model", Thinking: contract.ThinkingLow},
		TextOnlyModels: []contract.TextOnlyModel{{Provider: contract.ModelProviderAnthropic, Model: "test-model"}},
		Instructions:   "You are a test worker.", Workdir: "/box/work/repo",
	}
}

func TestConversationRejectsAnotherGenerationOrModel(t *testing.T) {
	hello := workerHello()
	for _, msg := range []contract.BoxMessage{
		{Body: contract.TurnStart{Turn: "turn", Model: hello.Model}},
		{Body: contract.TurnStart{Turn: "turn", Model: hello.Model, Conversation: &contract.ConversationStart{Generation: "older"}}},
		{Body: contract.TurnStart{Turn: "turn", Model: contract.ModelChoice{Provider: contract.ModelProviderAnthropic, ID: "another"}, Conversation: &contract.ConversationStart{Generation: hello.Generation}}},
		{Body: contract.HandoffAsk{Generation: "older", Request: "req"}},
		{Body: contract.Compact{}},
		{Body: contract.SaveDiff{}},
	} {
		if checkConversationMessage(hello, msg) == nil {
			t.Errorf("accepted wrong message %+v", msg.Body)
		}
	}
}

type ackedTranscriptEngine struct {
	requests []contract.TranscriptAppendRequest
	stored   []byte
	failNext bool
}

func (e *ackedTranscriptEngine) TranscriptAppend(_ context.Context, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, error) {
	e.requests = append(e.requests, req)
	if e.failNext {
		e.failNext = false
		return contract.TranscriptAppendResponse{}, errors.New("engine temporarily unreachable")
	}
	acked := int64(len(e.stored))
	if req.Offset > acked {
		return contract.TranscriptAppendResponse{}, errors.New("offset past acked")
	}
	end := req.Offset + int64(len(req.Bytes))
	if end > acked {
		e.stored = append(e.stored, req.Bytes[acked-req.Offset:]...)
		acked = end
	}
	return contract.TranscriptAppendResponse{AckedOffset: acked}, nil
}

func TestIdleConversationResumesOnlyTheAcknowledgedFile(t *testing.T) {
	hello := workerHello()
	dir := filepath.Join(t.TempDir(), "sessions")
	engine := &ackedTranscriptEngine{}
	transcript := NewTranscript(engine, dir)
	if resume, err := transcript.openConversation(t.Context(), hello, false); err != nil || resume != "" {
		t.Fatalf("first open: %q %v", resume, err)
	}
	file := filepath.Join(dir, "current.jsonl")
	writeSession(t, file, "acknowledged")
	if err := transcript.bindConversation(hello, file); err != nil {
		t.Fatal(err)
	}
	if transcript.checkpoint(hello, file) {
		t.Fatal("evicted with an unsent transcript")
	}
	if err := transcript.Sync(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	if !transcript.checkpoint(hello, file) {
		t.Fatal("did not checkpoint a settled conversation")
	}
	writeSession(t, filepath.Join(dir, "newer.jsonl"), "must not resume")
	if _, err := transcript.openConversation(t.Context(), hello, false); err == nil {
		t.Fatal("reused native state without a resume grant")
	}
	if resume, err := transcript.openConversation(t.Context(), hello, true); err != nil || resume != file {
		t.Fatalf("resume: %q %v", resume, err)
	}
	// After a mid-turn crash the file has grown past the last acked offset;
	// a fresh Transcript instance re-syncs only the unsent tail from the engine.
	writeSession(t, file, "acknowledged+unsent")
	resumed := NewTranscript(engine, dir)
	if resume, err := resumed.openConversation(t.Context(), hello, true); err != nil || resume != file {
		t.Fatalf("crash resume: %q %v", resume, err)
	}
	if got := string(engine.stored); got != "acknowledged+unsent" {
		t.Fatalf("transcript after crash resync = %q, want %q", got, "acknowledged+unsent")
	}
	if last := engine.requests[len(engine.requests)-1]; last.Offset != int64(len("acknowledged")) || string(last.Bytes) != "+unsent" {
		t.Fatalf("resync request = %+v, want tail from offset %d", last, len("acknowledged"))
	}
	// A transient engine error during resync must not declare state lost.
	engine.failNext = true
	if _, err := NewTranscript(engine, dir).openConversation(t.Context(), hello, true); err == nil || errors.Is(err, provider.ErrStateLost) {
		t.Fatalf("transient engine error = %v, want non-StateLost error", err)
	}
	old := hello
	old.Generation = "older"
	if _, err := NewTranscript(engine, dir).openConversation(t.Context(), old, true); err != provider.ErrStateLost {
		t.Fatalf("another generation reopened the file: %v", err)
	}
	// A local file shorter than what the engine already acknowledged is lost.
	writeSession(t, file, "truncated")
	if _, err := NewTranscript(engine, dir).openConversation(t.Context(), hello, true); err != provider.ErrStateLost {
		t.Fatalf("resumed truncated state: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTranscript(engine, dir).openConversation(t.Context(), hello, true); err != provider.ErrStateLost {
		t.Fatalf("resumed another file after state loss: %v", err)
	}
}

func TestRunConversationOverHTTP2(t *testing.T) {
	for _, adapter := range []contract.Harness{contract.HarnessPig, contract.HarnessAgy, contract.HarnessVibe} {
		t.Run(string(adapter), func(t *testing.T) { testConversation(t, adapter, false) })
	}
	t.Run("agy-silent-no-append", func(t *testing.T) { testConversation(t, contract.HarnessAgy, true) })
}

func fakeAgyWorker(t *testing.T, hello *contract.RuntimeHello) conversationWorker {
	t.Helper()
	t.Setenv(fakeagent.EnvVar, "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	account := t.TempDir()
	writeFakeAgyToken(t, account)
	hello.Harness = contract.HarnessAgy
	hello.Model = contract.ModelChoice{Provider: contract.ModelProviderGoogle, ID: "gemini-3.8-flash", Thinking: contract.ThinkingLow}
	return conversationWorker{adapter: contract.HarnessAgy, agyBinary: binary, accountDir: account, proxy: "127.0.0.1:1"}
}

func fakeVibeWorker(t *testing.T, hello *contract.RuntimeHello) conversationWorker {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	account := t.TempDir()
	writeSession(t, filepath.Join(account, ".env"), "MISTRAL_API_KEY=fixture-only\n")
	writeSession(t, filepath.Join(account, "auth_mechanism.json"), `{"version":1,"mechanism":"api_key"}`)
	hello.Harness = contract.HarnessVibe
	hello.Model = contract.ModelChoice{Provider: contract.ModelProviderMistral, ID: "mistral-large-4-0", Thinking: "native"}
	return conversationWorker{adapter: hello.Harness, vibeBinary: binary, accountDir: account, proxy: "127.0.0.1:1"}
}

func testConversation(t *testing.T, adapter contract.Harness, silent bool) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, "pi"))
	cwd := filepath.Join(home, "cwd")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	hello := workerHello()

	checkout := t.TempDir()
	tools := compute.New(nil).Bind(contract.ToolScope{Dir: checkout})
	model := pigtest.NewModel(
		[]pigtest.Block{{Tool: "read", Input: `{"path":"sample.txt"}`}},
		[]pigtest.Block{{Text: "first answer"}},
		[]pigtest.Block{{Text: "second answer"}},
		[]pigtest.Block{{Text: "third answer"}},
	)
	prompts := []string{"first task", "second task", "after parking"}
	answers := []string{"first answer", "second answer", "third answer"}
	var picture bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	draw.Draw(img, image.Rect(0, 0, 16, 32), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(16, 0, 32, 32), image.NewUniform(color.RGBA{B: 255, A: 255}), image.Point{}, draw.Src)
	if err := jpeg.Encode(&picture, img, nil); err != nil {
		t.Fatal(err)
	}
	file := contract.TurnFile{Path: filepath.Join(box.AttachmentFolder, "3", "role.jpg"), Bytes: int64(picture.Len())}
	prompts[2] = "[Dyna] Attached: " + file.Path + " (image/jpeg, 1 KB, shown to you).\nafter parking"
	worker := conversationWorker{adapter: adapter}
	if adapter == contract.HarnessAgy {
		worker = fakeAgyWorker(t, &hello)
		hello.SessionPrefix = contract.SessionRecovery
		hello.Instructions = hello.SessionPrefix + "\n\n" + hello.Instructions
		t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
		t.Setenv("FAKE_AGY_AUTH_FAIL", "1")
		prompts[0], prompts[1] = "say ready", "sandbox-image-compact"
		answers = []string{"ready", "image seen", "ok"}
		if silent {
			t.Setenv("FAKE_AGY_NO_APPEND", "1")
			prompts[1] = "sandbox-image-silent"
		}
		if err := os.WriteFile(filepath.Join(checkout, "sample.jpg"), picture.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	} else if adapter == contract.HarnessVibe {
		worker = fakeVibeWorker(t, &hello)
		writeSession(t, filepath.Join(home, "fixture"), "setup")
		if err := os.WriteFile(filepath.Join(checkout, "sample.jpg"), picture.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		prompts[0], prompts[1] = "say ready", "read-picture-compact"
		answers = []string{"ready", "red left, blue right", "red left, blue right"}
	} else {
		writeSession(t, filepath.Join(cwd, "sample.txt"), "wrong local file")
		writeSession(t, filepath.Join(cwd, "AGENTS.md"), "wrong local instructions")
		writeSession(t, filepath.Join(checkout, "sample.txt"), "right compute file")
	}
	messages := make(chan contract.BoxMessage, 1)
	outputs := make(chan contract.TurnOutputRequest, 2)
	ackSecond := make(chan struct{})
	var mu sync.Mutex
	var transcript []byte
	var delivered []contract.DeliverySeq
	var attached, read bool
	var readID string
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2: %s", r.Proto)
		}
		decode := func(value any) {
			if err := json.NewDecoder(r.Body).Decode(value); err != nil {
				t.Error(err)
			}
		}
		switch r.URL.Path {
		case contract.RuntimeHelloPath:
			json.NewEncoder(w).Encode(hello)
		case "/v1/box/channel":
			select {
			case <-r.Context().Done():
				return
			case msg := <-messages:
				if err := json.NewEncoder(w).Encode(msg); err != nil {
					return
				}
				if http.NewResponseController(w).Flush() != nil {
					return
				}
				// A broken channel is not a new native conversation.
				if msg.Body.(contract.TurnStart).Turn == "turn_first" {
					panic(http.ErrAbortHandler)
				}
			}
		case "/v1/compute.attach":
			var input contract.TurnInput
			decode(&input)
			if r.Header.Get(contract.TurnHeader) != "turn_third" || len(input.Files) != 1 || input.Files[0] != file {
				t.Error("wrong attachment request")
			}
			mu.Lock()
			attached = true
			mu.Unlock()
			json.NewEncoder(w).Encode(input)
		case "/v1/compute.files":
			var req contract.ComputeFilesRequest
			decode(&req)
			mu.Lock()
			if !attached || r.Header.Get(contract.TurnHeader) != "turn_third" || len(req.Paths) != 1 || req.Paths[0] != file.Path {
				t.Error("image not read from the right compute turn")
			}
			read = true
			mu.Unlock()
			json.NewEncoder(w).Encode(contract.ComputeFilesResponse{Files: map[string][]byte{file.Path: picture.Bytes()}})
		case "/v1/runtime/skills":
			json.NewEncoder(w).Encode(contract.ComputeContextResponse{Sections: []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "verified skill"}}})
		case "/v1/compute.context":
			if r.Header.Get(contract.TurnHeader) == "" {
				t.Error("unscoped context fetch")
			}
			json.NewEncoder(w).Encode(contract.ComputeContextResponse{Sections: []contract.ContextSection{
				{Key: contract.ContextProject, Text: "right compute instructions"},
				{Key: contract.ContextCwd, Text: hello.Workdir},
			}})
		case "/v1/tool.call":
			var req contract.ToolRequest
			decode(&req)
			if req.Tool != "read" || req.Turn == "" || string(req.Turn) != r.Header.Get(contract.TurnHeader) {
				t.Error("unscoped workspace tool")
			}
			mu.Lock()
			readID = req.Call
			mu.Unlock()
			json.NewEncoder(w).Encode(tools.Call(r.Context(), req))
		case "/model/v1/messages":
			model.ServeHTTP(w, r)
		case "/v1/transcript.append":
			var req contract.TranscriptAppendRequest
			decode(&req)
			mu.Lock()
			defer mu.Unlock()
			if len(req.Bytes) > 0 && req.Offset != int64(len(transcript)) {
				t.Errorf("offset %d after %d bytes", req.Offset, len(transcript))
			}
			transcript = append(transcript, req.Bytes...)
			json.NewEncoder(w).Encode(contract.TranscriptAppendResponse{AckedOffset: int64(len(transcript))})
		case "/v1/delivery.done":
			var req contract.DeliveryDoneRequest
			decode(&req)
			if r.Header.Get(contract.TurnHeader) == "" {
				t.Error("unscoped delivery acknowledgment")
			}
			mu.Lock()
			delivered = append(delivered, req.Delivery)
			mu.Unlock()
			json.NewEncoder(w).Encode(contract.DeliveryDoneResponse{})
		case "/v1/turn.output":
			var req contract.TurnOutputRequest
			decode(&req)
			mu.Lock()
			want := map[contract.TurnID]int{"turn_first": 1, "turn_second": 2, "turn_third": 3}[req.Turn]
			if req.Turn == "turn_setup" {
				if len(delivered) != 0 || len(transcript) != 0 {
					t.Error("setup refusal consumed input")
				}
			} else if req.Turn == "turn_resume" {
				if len(delivered) != 2 {
					t.Error("failed resume consumed the next input")
				}
			} else if want == 0 || !strings.Contains(string(transcript), req.Final) || len(delivered) != want || int(delivered[len(delivered)-1]) != want {
				t.Error("turn ended before delivery and transcript were acknowledged")
			}
			mu.Unlock()
			outputs <- req
			if req.Turn == "turn_second" {
				select {
				case <-ackSecond:
				case <-r.Context().Done():
					return
				}
			}
			json.NewEncoder(w).Encode(contract.TurnOutputResponse{})
		case "/v1/turn.activity", "/v1/box.notice":
			json.NewEncoder(w).Encode(struct{}{})
		default:
			t.Errorf("unexpected worker route: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	start := func() func() {
		t.Helper()
		run, stop := context.WithCancel(ctx)
		client := newClient(link)
		grant, err := client.runtimeHello(run)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		go client.Run(run)
		current, err := worker.open(run, client, grant, home, cwd)
		if err != nil {
			stop()
			t.Fatal(err)
		}
		go func() { done <- current.serve(run) }()
		return func() {
			t.Helper()
			// A complete transcript alone isn't enough. Hold the worker's
			// terminal acknowledgement through the first park check.
			if !worker.resume {
				if current.park() {
					t.Fatal("parked before turn.output was acknowledged")
				}
				close(ackSecond)
			}
			for !current.park() {
				select {
				case err := <-done:
					t.Fatalf("worker stopped before park: %v", err)
				case <-ctx.Done():
					t.Fatal("worker never became idle")
				case <-time.After(time.Millisecond):
				}
			}
			stop()
			if err := <-done; err != nil {
				t.Fatalf("park: %v", err)
			}
		}
	}
	park := start()
	if adapter != contract.HarnessPig {
		if adapter == contract.HarnessVibe {
			writeSession(t, filepath.Join(home, "fixture"), "")
		}
		// Even after login recovers, the failed attempt must report a setup
		// refusal. The next turn can then connect and take the same input.
		t.Setenv("FAKE_AGY_AUTH_FAIL", "")
		messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn_setup", Conversation: &contract.ConversationStart{Generation: hello.Generation}, Model: hello.Model, Inputs: []contract.TurnInput{{Delivery: 1, Text: prompts[0]}}}}
		select {
		case got := <-outputs:
			if got.Turn != "turn_setup" || got.Outcome != contract.TurnFailed || got.Cause != contract.CauseSetupFailed || adapter == contract.HarnessAgy && got.Error != agy.ErrSignInRequired.Error() {
				t.Fatalf("setup: %+v", got)
			}
		case err := <-done:
			t.Fatalf("worker stopped on setup refusal: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var saved agy.SessionMeta
	for i, word := range []string{"first", "second", "third"} {
		if i == 2 {
			park()
			writeSession(t, filepath.Join(home, "sessions", "newer.jsonl"), "not my conversation")
			worker.resume = true
			if adapter == contract.HarnessAgy {
				// The CLI rejected session/resume without saying the session was
				// lost. No prompt was sent. A replay is not a new attempt.
				t.Setenv("FAKE_AGY_RESUME_UNKNOWN", "1")
				park = start()
				t.Setenv("FAKE_AGY_RESUME_UNKNOWN", "")
				for range 2 {
					messages <- contract.BoxMessage{Body: contract.TurnStart{Turn: "turn_resume", Conversation: &contract.ConversationStart{Generation: hello.Generation}, Model: hello.Model, Inputs: []contract.TurnInput{{Delivery: 3, Text: prompts[i]}}}}
					select {
					case got := <-outputs:
						if got.Turn != "turn_resume" || got.Outcome != contract.TurnFailed || got.Cause != contract.CauseSetupFailed {
							t.Fatalf("resume: %+v", got)
						}
					case err := <-done:
						t.Fatalf("worker died on failed resume: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				park()
				// Refresh moves the entire HOME. The new worker must resume
				// the same native ID with its own MCP grant and current token.
				moved := filepath.Join(t.TempDir(), "conversation-restored")
				if err := os.Rename(home, moved); err != nil {
					t.Fatal(err)
				}
				home, cwd = moved, filepath.Join(moved, "cwd")
				t.Setenv("HOME", home)
				t.Setenv("FAKE_AGY_LOG", filepath.Join(home, "fake.log"))
				data, err := os.ReadFile(filepath.Join(home, "sessions/agy-session.json"))
				if err != nil || json.Unmarshal(data, &saved) != nil || saved.SessionID == "" || saved.Gen != hello.Generation {
					t.Fatal("missing saved agy session", err)
				}
				writeSession(t, filepath.Join(worker.accountDir, "antigravity-acp/antigravity-oauth-token"), "updated-fixture")
				writeSession(t, filepath.Join(home, "agy/antigravity-acp/settings.json"), "stale")
			}
			park = start()
		}
		turn := contract.TurnID("turn_" + word)
		input := contract.TurnInput{Delivery: contract.DeliverySeq(i + 1), Text: prompts[i]}
		if i == 2 {
			input.Files = []contract.TurnFile{file}
		}
		start := contract.TurnStart{Turn: turn, Conversation: &contract.ConversationStart{Generation: hello.Generation, Recovery: "fresh worker"}, Inputs: []contract.TurnInput{input}, Model: hello.Model}
		if adapter == contract.HarnessAgy {
			start.Sections = []contract.ContextSection{{Key: "dyna_time", Text: word}}
			start.Instructions = hello.Instructions
		}
		messages <- contract.BoxMessage{Body: start}
		select {
		case got := <-outputs:
			if got.Turn != turn || got.Final != answers[i] || got.Outcome != contract.TurnCompleted {
				t.Fatalf("turn: %+v", got)
			}
		case err := <-done:
			t.Fatalf("worker stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	park()
	mu.Lock()
	if !attached || !read {
		t.Error("the provider did not use compute for the attachment")
	}
	mu.Unlock()
	if err := os.Remove(filepath.Join(home, "sessions", conversationFile)); err != nil {
		t.Fatal(err)
	}
	if err := worker.run(t.Context(), link); err != provider.ErrStateLost {
		t.Fatalf("missing binding: %v", err)
	}
	if adapter != contract.HarnessPig {
		items, _, _, err := pig.ReadTranscript(bytes.NewReader(transcript), map[contract.DeliverySeq]contract.TurnID{2: "turn_second"}, string(adapter), "", 0, 20)
		if err != nil {
			t.Fatal(err)
		}
		tools := slices.DeleteFunc(items, func(item pig.TranscriptItem) bool { return item.Kind != contract.TranscriptTool })
		if len(tools) != 1 || tools[0].Tool != "read" || tools[0].Image == nil || tools[0].Image.Item != readID || tools[0].Image.Media != "image/jpeg" || tools[0].Output != "Read image file [image/jpeg]" {
			t.Fatalf("expected one preview for compute call %s, got %+v", readID, tools)
		}
		// The third prompt runs on a new worker after a silent or reported summary.
		wire, err := os.ReadFile(filepath.Join(home, "fake.log"))
		if err != nil {
			t.Fatal(err)
		}
		// A silent summary gives us no reason to reset the baseline.
		// Even after parking, the only change should be the clock.
		if silent {
			if bytes.Count(wire, []byte("right compute instructions")) != 1 || bytes.Count(wire, []byte("Changed section dyna_time:")) != 2 || bytes.Contains(wire, []byte("verified skill")) {
				t.Error("the silent summary lost its baseline or triggered a full restore")
			}
		} else if bytes.Count(wire, []byte("verified skill")) != 1 {
			t.Error("missing or duplicated skill recovery")
		}
		if adapter == contract.HarnessAgy {
			app := filepath.Join(home, "agy/antigravity-acp")
			if token, err := os.ReadFile(filepath.Join(app, "antigravity-oauth-token")); err != nil || string(token) != "updated-fixture" {
				t.Error("did not sync current account")
			}
			if settings, err := os.ReadFile(filepath.Join(app, "settings.json")); err != nil || !json.Valid(settings) {
				t.Error("did not rewrite policy")
			}
		}
		setups := 0
		var firstGrant json.RawMessage
		for _, raw := range bytes.Split(bytes.TrimSpace(wire), []byte("\n")) {
			var msg struct {
				Method string
				Params struct {
					SessionID  string
					MCPServers []struct {
						Name, URL string
						Headers   json.RawMessage
					}
					Meta struct {
						Antigravity struct {
							SystemPrompt    struct{ Append string }
							EagerMcpServers []string
						}
					} `json:"_meta"`
				}
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Method == "session/new" || msg.Method == "session/load" || msg.Method == "session/resume" {
				servers := msg.Params.MCPServers
				// A separate tool-free Vibe process warms the cold model catalog.
				if adapter == contract.HarnessVibe && msg.Method == "session/new" && len(servers) == 0 {
					continue
				}
				if adapter == contract.HarnessAgy {
					if len(servers) == 1 {
						if setups == 0 {
							firstGrant = servers[0].Headers
						} else if msg.Method != "session/resume" || msg.Params.SessionID != saved.SessionID || servers[0].URL == "" || bytes.Equal(firstGrant, servers[0].Headers) {
							t.Error("worker did not resume the saved agy ID with a fresh sandbox grant")
						}
					}
					setup := msg.Params.Meta.Antigravity
					prefixOK := strings.HasPrefix(setup.SystemPrompt.Append, hello.SessionPrefix+"\n\n") && !strings.Contains(setup.SystemPrompt.Append, "test worker")
					if silent {
						prefixOK = setup.SystemPrompt.Append == ""
					}
					if !prefixOK || !slices.Equal(setup.EagerMcpServers, []string{"sandbox"}) {
						t.Errorf("%s: wrong session prefix or eager servers: %+v", msg.Method, setup)
					}
				}
				setups++
				if len(servers) != 1 || servers[0].Name != "sandbox" {
					t.Errorf("%s servers: %v", msg.Method, servers)
				}
			}
		}
		if setups < 2 {
			t.Errorf("expected both new and resumed sandbox setup, got %d", setups)
		}
	}
	if adapter == contract.HarnessPig {
		requests := model.Requests()
		if len(requests) != 4 || !strings.Contains(requests[3].AllText(), "first answer") || strings.Count(requests[3].AllText(), "fresh worker") != 1 {
			t.Fatal("did not retain one native conversation and one recovery")
		}
		all := string(requests[0].System) + requests[3].AllText()
		for _, request := range requests {
			names := requestTools(t, request)
			if !slices.Equal(names, []string{"bash", "edit", "job", "read", "todo", "write"}) {
				t.Errorf("provider menu: %v", names)
			}
		}
		for _, want := range []string{"right compute instructions", "right compute file", hello.Workdir} {
			if !strings.Contains(all, want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(all, "wrong local") || strings.Contains(all, cwd) {
			t.Error("local files or cwd reached the model")
		}
	}
}

func TestStopWhileFetchingComputeContextLeavesInputUnread(t *testing.T) {
	sink := &sinkFake{done: make(chan contract.TurnEnded, 1)}
	started := make(chan struct{})
	runner := &Runner{Harness: &harnessFake{}, Sink: sink, Context: func(ctx context.Context, turn contract.TurnID) ([]contract.ContextSection, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStart{Turn: "turn", Inputs: []contract.TurnInput{{Delivery: 1, Text: "test"}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := runner.Handle(ctx, contract.BoxMessage{Body: contract.TurnStop{Turn: "turn"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sink.done:
		if got.Outcome != contract.TurnStopped || got.Cause != contract.CauseNotStarted {
			t.Fatalf("unexpected outcome: %+v", got)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestConversationRetriesOnlyUnavailableTurnReports(t *testing.T) {
	var calls []string
	var mu sync.Mutex
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var result contract.TurnOutputRequest
		if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
			t.Error(err)
		}
		calls = append(calls, r.URL.Path+":"+string(result.Turn))
		code := contract.ErrUnavailable
		if len(calls) > 1 {
			code = contract.ErrStale
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(contract.Error{Code: code})
	}))
	client := newClient(link)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go client.Run(ctx)
	reporter := conversationReporter{Client: client}
	var problem apiError
	if err := reporter.TurnOutput(ctx, contract.TurnEnded{Turn: "turn", Outcome: contract.TurnCompleted}); !errors.As(err, &problem) || problem.code != contract.ErrStale {
		t.Fatalf("report: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 || calls[0] != "/v1/turn.output:turn" || calls[1] != calls[0] {
		t.Fatalf("calls: %v", calls)
	}
}

func TestRuntimeHelloRetriesAResetButNotAnInvalidBinding(t *testing.T) {
	var attempts atomic.Int32
	client := newClient(conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch attempts.Add(1) {
		case 1:
			w.Write([]byte(`{"session":"wrong","root":true,`))
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			panic(http.ErrAbortHandler)
		case 2:
			json.NewEncoder(w).Encode(workerHello())
		default:
			w.Write([]byte(`{"session":"wrong"}`))
		}
	})))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hello, err := client.runtimeHello(ctx)
	if err != nil || hello.Session != workerHello().Session || hello.Root {
		t.Fatalf("wrong binding after reset: %+v: %v", hello, err)
	}
	if _, err := client.runtimeHello(ctx); err == nil || attempts.Load() != 3 {
		t.Fatalf("invalid binding: %v after %d requests", err, attempts.Load())
	}
}

type closingNative struct {
	*handoffStart
	closeErr error
}

func (n closingNative) Close() error { return n.closeErr }

// A program that stayed up while its box gained exec parks, so that the turn starts on one that has it. One with work in
// progress stays, and so does one that already has the right tools.
func TestIdleProgramParksForNewTools(t *testing.T) {
	for _, test := range []struct {
		name, answer string
		had, busy    bool
		parks        bool
	}{
		{"gains exec", "on", false, false, true},
		{"loses exec", "off", true, false, true},
		{"same tools", "on", true, false, false},
		{"older engine", "", false, false, false},
		{"busy", "on", false, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var opened atomic.Int32
			link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.Header.Get(contract.CodemodeHeader) == "on") != test.had {
					t.Error("wrong tools reported")
				}
				if opened.Add(1) == 2 {
					w.WriteHeader(http.StatusForbidden) // ends a program that stayed
					return
				}
				if test.answer != "" {
					w.Header().Set(contract.CodemodeHeader, test.answer)
				}
			}))
			runner, native, _ := boundRunner(t, &ledgerPi{}, handoffRecord{Gen: "g", Bound: true, Status: handoffAccepted})
			if test.busy {
				runner.active = "turn"
			}
			dir := t.TempDir()
			file := filepath.Join(dir, "current.jsonl")
			writeSession(t, file, "saved")
			native.file = func() string { return file }
			transcript := NewTranscript(&ackedTranscriptEngine{}, dir)
			if err := transcript.Sync(t.Context(), file); err != nil {
				t.Fatal(err)
			}
			c := runningConversation{
				client: newClient(link), hello: contract.RuntimeHello{Harness: contract.HarnessPig, Generation: "g", Codemode: test.had},
				runner: runner, native: closingNative{native, nil}, server: &conversationServer{Server: &http.Server{}},
				activity: &activity{}, transcript: transcript,
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if err := c.serve(ctx); (err == provider.ErrParked) != test.parks || ctx.Err() != nil {
				t.Fatalf("ended with %v", err)
			}
		})
	}
}

func TestStaleChannelRequiresCleanPiGShutdown(t *testing.T) {
	failed := errors.New("native shutdown failed")
	for _, test := range []struct {
		harness  contract.Harness
		closeErr error
	}{
		{contract.HarnessPig, failed},
		{contract.HarnessAgy, nil},
	} {
		link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/box/channel" {
				t.Errorf("unexpected path: %s", r.URL.Path)
			}
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(contract.Error{Code: contract.ErrConflict})
		}))
		runner, native, _ := boundRunner(t, &ledgerPi{}, handoffRecord{})
		c := runningConversation{
			client: newClient(link), hello: contract.RuntimeHello{Harness: test.harness},
			runner: runner, native: closingNative{native, test.closeErr},
			server:   &conversationServer{Server: &http.Server{}},
			activity: &activity{}, transcript: NewTranscript(&transcriptEngine{}, t.TempDir()),
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := c.serve(ctx)
		cancel()
		var problem apiError
		if !errors.As(err, &problem) || problem.code != contract.ErrConflict {
			t.Errorf("%s: expected terminal refusal, got %v", test.harness, err)
		}
		if test.closeErr != nil && !errors.Is(err, test.closeErr) {
			t.Errorf("lost shutdown failure: %v", err)
		}
	}
}

func TestProviderAdapterMustMatchHello(t *testing.T) {
	hello := workerHello()
	link := conversationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != contract.RuntimeHelloPath {
			t.Error("mismatched adapter reached engine channel")
		}
		json.NewEncoder(w).Encode(hello)
	}))
	worker := conversationWorker{adapter: contract.HarnessVibe, proxy: "127.0.0.1:1"}
	if err := worker.run(t.Context(), link); err == nil || !strings.Contains(err.Error(), "adapter") {
		t.Fatalf("adapter mismatch: %v", err)
	}
}

// The real conversation worker and ACP subprocess outlive an engine link.
// Lose the complete HTTP/2 transport after the first input is consumed, then
// replay the same start and steer the still-running prompt on a new link.
func TestAgyActiveTurnAcrossEngineRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "cwd"), 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(home, "wire")
	t.Setenv("FAKE_AGY_LOG", log)
	hello := workerHello()
	worker := fakeAgyWorker(t, &hello)
	worker.home = home
	start := contract.TurnStart{Turn: "active", Conversation: &contract.ConversationStart{Generation: hello.Generation}, Model: hello.Model, Inputs: []contract.TurnInput{{Delivery: 1, Text: "hold restart-fixture"}}}
	active := make(chan struct{}, 1)
	result := make(chan contract.TurnOutputRequest, 1)
	links := &workflowLinks{}
	connect := func(restart bool) net.Conn {
		t.Helper()
		engine, client := net.Pipe()
		go provider.ServeLink(ctx, engine, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enc := json.NewEncoder(w)
			switch r.URL.Path {
			case contract.RuntimeHelloPath:
				if restart {
					t.Error("worker started twice")
				}
				enc.Encode(hello)
			case "/v1/box/channel":
				enc.Encode(contract.BoxMessage{Body: start})
				if restart {
					enc.Encode(contract.BoxMessage{Body: contract.TurnSteer{Queue: contract.QueueSteer, Input: contract.TurnInput{Delivery: 2, Text: "continue after restart"}}})
				}
				http.NewResponseController(w).Flush()
				<-r.Context().Done()
			case "/v1/compute.context":
				enc.Encode(contract.ComputeContextResponse{})
			case "/v1/transcript.append":
				var req contract.TranscriptAppendRequest
				json.NewDecoder(r.Body).Decode(&req)
				enc.Encode(contract.TranscriptAppendResponse{AckedOffset: req.Offset + int64(len(req.Bytes))})
			case "/v1/turn.activity":
				if !restart {
					select {
					case active <- struct{}{}:
					default:
					}
				}
				enc.Encode(contract.TurnActivityResponse{})
			case "/v1/delivery.done":
				enc.Encode(contract.DeliveryDoneResponse{})
			case "/v1/turn.output":
				var req contract.TurnOutputRequest
				json.NewDecoder(r.Body).Decode(&req)
				if !restart {
					t.Error("turn ended on original engine")
				}
				enc.Encode(contract.TurnOutputResponse{})
				result <- req
			default:
				t.Errorf("unexpected route %s", r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		link, err := provider.ClientLink(ctx, client)
		if err != nil {
			t.Fatal(err)
		}
		links.mu.Lock()
		if links.replaced != nil {
			close(links.replaced)
		}
		links.link, links.replaced = link, make(chan struct{})
		links.mu.Unlock()
		return engine
	}
	first := connect(false)
	defer first.Close()
	done := make(chan error, 1)
	go func() { done <- worker.run(ctx, &http.Client{Transport: links}) }()
	select {
	case <-active:
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first.Close()
	second := connect(true)
	defer second.Close()
	select {
	case got := <-result:
		if got.Turn != start.Turn || got.Outcome != contract.TurnCompleted || !strings.Contains(got.Final, "after steer") {
			t.Fatalf("resumed result: %+v", got)
		}
	case err := <-done:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wire, err := os.ReadFile(log)
	if err != nil || bytes.Count(wire, []byte("hold restart-fixture")) != 1 || bytes.Count(wire, []byte("continue after restart")) != 1 {
		t.Fatal("replayed a native prompt", err)
	}
}
