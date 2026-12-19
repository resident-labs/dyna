package vibe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/acp"
	"github.com/resident-labs/dyna/harness/agy/fakeagent"
	"github.com/resident-labs/dyna/harness/pig"
)

func TestMain(m *testing.M) {
	if os.Getenv("VIBE_TEST_DISABLE_KEYRING") == "1" && os.Getenv("VIBE_HOME") != "" {
		fakeagent.RunVibe(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}
func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func fixture(t *testing.T) Config {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	account := t.TempDir()
	env, auth := filepath.Join(account, ".env"), filepath.Join(account, "auth_mechanism.json")
	put(t, env, "MISTRAL_API_KEY=fixture-secret-only\n")
	put(t, auth, `{"version":1,"mechanism":"api_key"}`)
	c := Config{Binary: binary, Dir: t.TempDir(), Home: t.TempDir(), EnvFile: env, AuthFile: auth, SessionDir: t.TempDir(), Proxy: "127.0.0.1:9876", Generation: "a", Model: contract.ModelChoice{Provider: contract.ModelProviderMistral, ID: "mistral-large-4-0", Thinking: contract.ThinkingLow}, Instructions: "session rules @/root/image.png"}
	c.MCPServers = []acp.MCPServer{{Name: "sandbox", URL: "http://127.0.0.1:12345/sandbox", Headers: map[string]string{"X-Dyna-Conversation": "transport-fixture"}}}
	return c
}
func open(t *testing.T, c Config) *Harness {
	t.Helper()
	h, err := Prepare(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := h.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := h.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := h.Bind(t.Context(), contract.ConversationStart{Generation: c.Generation, Recovery: "only once"}); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestPolicyAndCredentials(t *testing.T) {
	c := fixture(t)
	c.Model.Thinking = "native"
	t.Setenv("MISTRAL_API_KEY", "never-inherit")
	t.Setenv("NODE_OPTIONS", "never-inherit")
	h := open(t, c)
	home := filepath.Join(c.Home, "vibe")
	cmd := h.adapter.Command("/private/tmp")
	if !slices.Equal(cmd.Args, []string{c.Binary}) || cmd.Dir != c.Dir || !slices.Contains(cmd.Env, "HTTPS_PROXY=http://"+c.Proxy) || !slices.Contains(cmd.Env, "VIBE_HOME="+home) || !slices.Contains(cmd.Env, "VIBE_TEST_DISABLE_KEYRING=1") || strings.Contains(strings.Join(cmd.Env, " "), "never-inherit") {
		t.Fatal("ambient executable, environment, cwd or credentials")
	}
	for _, source := range []string{c.EnvFile, c.AuthFile} {
		path := filepath.Join(home, filepath.Base(source))
		info, err := os.Lstat(path)
		if err != nil || info.Mode() != 0600 || read(t, path) != read(t, source) || h.adapter.Policy[path] != nil {
			t.Fatal("sign-in not private and byte exact")
		}
	}
	config := read(t, filepath.Join(home, "config.toml"))
	wire := read(t, filepath.Join(c.Home, "fake.log"))
	for _, bad := range []string{"read_*", "write_*", "thinking =", "fixture-secret-only", "authenticate", "session/set_config_option"} {
		if strings.Contains(config+wire, bad) {
			t.Errorf("unexpected %q in policy or wire", bad)
		}
	}
	if !strings.Contains(wire, `"name":"sandbox"`) || !strings.Contains(config, tools) || !strings.Contains(config, `active_model = "mistral-large-4-0"`) {
		t.Fatal("model or namespace was not pinned")
	}
	put(t, filepath.Join(home, "agents", "dyna.toml"), `enabled_tools=["*"]`)
	if _, err := h.Start(t.Context(), "t", []contract.TurnInput{{Delivery: 5, Text: "must not run"}}, nil); err == nil || !h.StateLost() {
		t.Fatal("policy change must stop the CLI")
	}
	if ok, err := h.Delivered(t.Context(), 5); err != nil || ok {
		t.Fatal("unwritten prompt was consumed")
	}
}

func TestColdCatalogBeforeExactModel(t *testing.T) {
	c := fixture(t)
	c.Model.ID = "zai-glm-5-3-flash-vibe-free"
	put(t, filepath.Join(c.Home, "fixture"), "catalog")
	h := open(t, c)
	wire := read(t, filepath.Join(c.Home, "fake.log"))
	first, second, ok := strings.Cut(wire, `"method":"session/new"`)
	if !ok || strings.Count(first, `"initialize"`) != 1 || strings.Count(second, `"initialize"`) != 1 || strings.Count(second, `"session/new"`) != 1 {
		t.Fatal("expected separate warmup and real CLIs")
	}
	warm, real, _ := strings.Cut(second, `"initialize"`)
	if !strings.Contains(warm, `"mcpServers":[]`) || strings.Contains(warm, "transport-fixture") || !strings.Contains(real, "transport-fixture") || strings.Contains(wire, "session/prompt") || strings.Contains(wire, "session/set_config_option") {
		t.Fatal("warmup exposed tools, dispatched a prompt or edited policy")
	}
	if h.session == "" || h.CanPark() {
		t.Fatal("warmup counted as a settled prompt")
	}
}

func TestColdCatalogCancellation(t *testing.T) {
	c := fixture(t)
	put(t, filepath.Join(c.Home, "fixture"), "catalog-stall")
	h, err := Prepare(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := h.Connect(ctx); err != ErrSetup || h.session != "" || h.StateLost() || h.Close() != nil {
		t.Fatalf("canceled warmup: %v", err)
	}
	wire := read(t, filepath.Join(c.Home, "fake.log"))
	if strings.Count(wire, `"session/new"`) != 1 || strings.Contains(wire, "transport-fixture") || strings.Contains(wire, "session/prompt") {
		t.Fatal("started a real session without a catalog")
	}
}

func TestNegotiationFailsBeforeInput(t *testing.T) {
	for _, mode := range []string{"setup", "old", "no-http", "no-load", "no-image", "bad-agent", "bad-mode", "bad-model", "alias", "catalog-exit", "unlisted-model", "bad-thinking", "unlisted-thinking"} {
		t.Run(mode, func(t *testing.T) {
			c := fixture(t)
			put(t, filepath.Join(c.Home, "fixture"), mode)
			h, err := Prepare(c)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.Connect(t.Context()); err != ErrSetup || h.StateLost() {
				t.Fatalf("negotiation: %v", err)
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(h.SessionFile()); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("setup wrote a transcript")
			}
		})
	}
}

func TestExactLoadAndSerialDelivery(t *testing.T) {
	ctx := t.Context()
	c := fixture(t)
	h := open(t, c)
	if err := h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextCwd, Text: "@~/picture.jpg"}}); err != nil {
		t.Fatal(err)
	}
	first := []contract.TurnInput{{Delivery: 1, Text: "say first"}}
	got, err := h.Start(ctx, "turn", first, func() {
		if err := h.Steer(ctx, contract.TurnInput{Delivery: 2, Text: "say second"}); err != nil {
			t.Error(err)
		}
	})
	if err != nil || got.Final != "first\n\nsecond" || got.Usage.InputTokens != 200 || !h.CanPark() {
		t.Fatalf("start: %+v %v", got, err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	c.Resume = h.SessionFile()
	for mode, want := range map[string]error{"setup": ErrSetup, "missing": ErrStateLost} {
		put(t, filepath.Join(c.Home, "fixture"), mode)
		h, err := Prepare(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Connect(ctx); err != want || h.StateLost() != (want == ErrStateLost) {
			t.Fatalf("%s: %v", mode, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(c.Home, "fixture"), "")
	again := open(t, c)
	if again.session != h.session {
		t.Fatal("session changed")
	}
	if ok, err := again.Delivered(ctx, 2); !ok || err != nil {
		t.Fatalf("lost steer: %v", err)
	}
	if recovered, ok, err := again.Recover("turn", first); err != nil || !ok || recovered.Final != got.Final {
		t.Fatalf("recovery: %+v %v", recovered, err)
	}
	if err := again.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextPreamble, Text: "updated session rules"}}); err != nil {
		t.Fatal(err)
	}
	got, err = again.Start(ctx, "later", []contract.TurnInput{{Delivery: 3, Text: "/clear @/private/image.png"}}, nil)
	if err != nil || got.Final != "ok" {
		t.Fatalf("later turn: %+v %v", got, err)
	}
	if err := again.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextPreamble, Text: "warm session rules"}}); err != nil {
		t.Fatal(err)
	}
	deliveries := map[contract.DeliverySeq]contract.TurnID{3: "later", 4: "warm", 5: "unchanged"}
	for _, delivery := range []contract.DeliverySeq{4, 5} {
		if _, err := again.Start(ctx, deliveries[delivery], []contract.TurnInput{{Delivery: delivery, Text: "say warm"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	wire := read(t, filepath.Join(c.Home, "fake.log"))
	mirror := read(t, c.Resume)
	if strings.Count(wire, "Changed section preamble") != 2 || strings.Count(wire, "<dyna_instructions>") > 1 || strings.Count(wire, "only once") != 1 || strings.Count(wire, `"session/new"`) != 2 || strings.Count(wire, `"mcpServers":[]`) != 1 || strings.Count(wire, `"session/load"`) != 3 {
		t.Fatal("unexpected replay or prompt update count")
	}
	if strings.Contains(wire, "@/") || strings.Contains(wire, "@~") || !strings.Contains(wire, "@\u200b/private/image.png") {
		t.Fatal("native file mention on the wire")
	}
	if strings.Contains(mirror, "REPLAYED HISTORY") || strings.Contains(mirror, "only once") || !strings.Contains(mirror, "/clear @/private/image.png") || strings.Count(mirror, `"custom_message"`) != 2 {
		t.Fatal("unexpected history, user text or context update count in mirror")
	}
	// Only the hidden updates may carry instructions. The normal transcript reader must
	// associate each one with the turn it preceded, with none for unchanged sections.
	for line := range strings.SplitSeq(mirror, "\n") {
		if strings.Contains(line, "session rules") && (!strings.Contains(line, `"display":false`) || strings.Contains(line, "/clear") || strings.Contains(line, "say warm")) {
			t.Fatalf("context mixed with user input: %s", line)
		}
	}
	items, _, _, err := pig.ReadTranscript(strings.NewReader(mirror), deliveries, "vibe", "", 0, 64)
	if err != nil || len(items) != 5 {
		t.Fatalf("transcript: %+v %v", items, err)
	}
	for i, expected := range []string{"updated session rules", "warm session rules"} {
		update := items[2*i]
		if update.Kind != contract.TranscriptContext || update.Turn != deliveries[contract.DeliverySeq(i+3)] || update.ID == "" || update.At.IsZero() || len(update.Sections) == 0 || update.Sections[0].Name != "preamble" || !strings.Contains(update.Sections[0].Diff, "+"+expected) {
			t.Fatalf("context update: %+v", update)
		}
	}
	changed := c.Model
	changed.Thinking = contract.ThinkingHigh
	if _, err := again.TransferModel(ctx, "t", changed, 0, ""); !errors.Is(err, harness.ErrRefused) {
		t.Fatal("hot fallback")
	}
	c.Generation = "other"
	if _, err := Prepare(c); err != ErrStateLost {
		t.Fatalf("other generation: %v", err)
	}
}

func TestFailureAndCancel(t *testing.T) {
	for _, text := range []string{"rpc-error", "account-quota", "maxtokens", "hold", "stubborn", "crash"} {
		t.Run(text, func(t *testing.T) {
			c := fixture(t)
			c.CancelTimeout = 250 * time.Millisecond
			h := open(t, c)
			result, err := h.Start(t.Context(), "turn", []contract.TurnInput{{Delivery: 1, Text: text}}, func() {
				if text == "hold" || text == "stubborn" {
					_ = h.Abort(context.Background())
				}
			})
			switch text {
			case "account-quota":
				if err != nil || result.Cause != contract.CauseModelFailed || result.Outcome != contract.TurnFailed || result.ModelRetryAfterSeconds <= 0 || result.ModelRetryAfterSeconds > 3600 || strings.Contains(result.Error, "private") {
					t.Fatal(result, err)
				}
			case "rpc-error":
				if err != nil || result.Cause != contract.CauseHarnessFailed || h.StateLost() || result.Error != "Vibe prompt failed (ACP -32603): internal or provider error" {
					t.Fatalf("unmasked or retryable refusal: %+v %v", result, err)
				}
			case "maxtokens":
				if err != nil || result.Cause != contract.CauseOutputLimit {
					t.Fatal(result, err)
				}
			case "hold":
				if err != nil || result.Outcome != contract.TurnStopped || h.StateLost() {
					t.Fatal(result, err)
				}
			default:
				if err == nil || !h.StateLost() || h.CanPark() {
					t.Fatalf("unconfirmed prompt reusable: %+v %v", result, err)
				}
			}
		})
	}
}

func TestImagesNeverDegradeToText(t *testing.T) {
	c := fixture(t)
	var reads int
	c.ReadFiles = func(_ context.Context, _ contract.TurnID, paths []string) (map[string][]byte, error) {
		reads++
		return map[string][]byte{"wrong.jpg": []byte("not an image")}, nil
	}
	h := open(t, c)
	cache := filepath.Join(c.Home, "vibe", "model_catalog_cache.json")
	record := func(id string, vision bool, stored int64) string {
		return fmt.Sprintf(`{"private-fixture-account":{"stored_at_timestamp":%d,"payload":{"models":[{"id":%q,"capabilities":{"vision":%t}}]}}}`, stored, id, vision)
	}
	now := time.Now().Unix()
	tries := 0
	refuse := func(files ...contract.TurnFile) {
		t.Helper()
		tries++
		seq := contract.DeliverySeq(tries)
		_, err := h.Start(t.Context(), "image", []contract.TurnInput{{Text: "[Dyna] Attached: /input/blob (image/png, 1 KB, shown to you).", Delivery: seq, Files: files}}, nil)
		if err == nil || strings.Contains(err.Error(), "private-fixture-account") {
			t.Fatalf("image refusal: %v", err)
		}
		if delivered, err := h.Delivered(t.Context(), seq); err != nil || delivered {
			t.Fatal("refusal consumed input")
		}
	}
	for _, failure := range []string{record(c.Model.ID, false, now), record("another", true, now), record(c.Model.ID, true, 1), "not-json"} {
		put(t, cache, failure)
		refuse(contract.TurnFile{Path: "/input/blob", Bytes: 64})
	}
	put(t, cache, record(c.Model.ID, true, now))
	refuse(contract.TurnFile{Path: "over.png", Bytes: 7864321})
	refuse(slices.Repeat([]contract.TurnFile{{Path: "a.jpg", Bytes: 10}}, 9)...)
	if reads != 0 {
		t.Fatal("downloaded for unsupported model or over limit")
	}
	refuse(contract.TurnFile{Path: "missing.gif"})
	refuse(contract.TurnFile{Path: "wrong.jpg"})
	if reads != 2 || strings.Contains(read(t, filepath.Join(c.Home, "fake.log")), `"session/prompt"`) {
		t.Fatal("missing or invalid bytes silently became text")
	}
}

func TestCompactionCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		fields string
		want   bool
	}{
		{`"sessionUpdate":"tool_call","status":"completed","rawInput":{"trigger":"manual"}`, true},
		{`"sessionUpdate":"tool_call_update","status":"completed","rawOutput":{"trigger":"automatic","error":null}`, true},
		{`"sessionUpdate":"tool_call","status":"in_progress","rawInput":{"trigger":"automatic"}`, false},
		{`"sessionUpdate":"tool_call_update","status":"completed","rawOutput":{"trigger":"automatic","error":"failure"}`, false},
		{`"sessionUpdate":"tool_call_update","status":"completed","rawOutput":{}`, false},
		{`"sessionUpdate":"tool_call","status":"completed","title":"Compacting conversation history..."`, false},
	} {
		r := &reply{calls: map[string]string{}}
		h := &Harness{session: "same", turn: &turn{current: r}}
		raw := []byte(`{"sessionId":"same","update":{"toolCallId":"cp","kind":"think","_meta":{"checkpoint_kind":"compaction"},` + tc.fields + `}}`)
		h.notify("session/update", raw)
		if (r.compacted == "cp") != tc.want {
			t.Error(string(raw), r.compacted)
		}
		r.compacted = ""
		h.notify("session/update", []byte(`{"sessionId":"same","update":{"toolCallId":"other","kind":"think","_meta":{"tool_name":"compact"},`+tc.fields+`}}`))
		if r.compacted != "" {
			t.Error("ordinary tool projected as checkpoint", tc.fields)
		}
	}
}

func TestRestoresSkillsOnNextPromptAfterCheckpoint(t *testing.T) {
	c := fixture(t)
	ctx := t.Context()
	var calls int
	skills := []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "fresh skill"}}
	c.RestoreSkills = func(context.Context) ([]contract.ContextSection, error) { calls++; return skills, nil }
	h := open(t, c)
	prompt := func(id contract.DeliverySeq, text string) {
		t.Helper()
		if got, err := h.Start(ctx, contract.TurnID(fmt.Sprint(id)), []contract.TurnInput{{Delivery: id, Text: text}}, nil); err != nil || got.Outcome != contract.TurnCompleted {
			t.Fatal(got, err)
		}
	}
	prompt(1, "vibe-checkpoint")
	if calls != 0 {
		t.Fatal("restored on notification reader")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	c.Resume = h.SessionFile()
	restore := c.RestoreSkills
	c.RestoreSkills = func(ctx context.Context) ([]contract.ContextSection, error) {
		if err := h.Abort(ctx); err != nil {
			t.Fatal(err)
		}
		return skills, nil
	}
	h = open(t, c)
	if got, err := h.Start(ctx, "aborted", []contract.TurnInput{{Delivery: 2, Text: "never sent"}}, nil); err != nil || got.Outcome != contract.TurnStopped {
		t.Fatal(got, err)
	}
	h.cfg.RestoreSkills = restore
	h.SetPromptSections(ctx, []contract.ContextSection{{Key: contract.ContextLoadedSkills, Text: "stale skill"}})
	prompt(2, "vibe-checkpoint") // duplicate completion of the same checkpoint
	h.SetPromptSections(ctx, skills)
	prompt(3, "say warm")
	h.SetPromptSections(ctx, nil)
	prompt(4, "say removed")
	wire := read(t, filepath.Join(c.Home, "fake.log"))
	if calls != 1 || strings.Count(wire, "fresh skill") != 1 || strings.Contains(wire, "stale skill") || strings.Contains(wire, "never sent") || strings.Count(wire, "Removed section loaded_skills.") != 1 {
		t.Fatal(calls, wire)
	}
}

func TestUnknownServerRejected(t *testing.T) {
	c := fixture(t)
	for _, name := range []string{"read", "write", "github", "addon_1"} {
		c.MCPServers[0].Name = name
		if _, err := Prepare(c); err != ErrSetup {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestSandboxNamesAndPromptBoundary(t *testing.T) {
	r := &reply{calls: map[string]string{}}
	h := &Harness{session: "same", turn: &turn{id: "turn", current: r}}
	var labels []string
	h.cfg.Activity = func(_ contract.TurnID, _ contract.ActivityKind, label string) { labels = append(labels, label) }
	notify := func(id, name string) {
		h.notify("session/update", []byte(fmt.Sprintf(`{"sessionId":"same","update":{"sessionUpdate":"tool_call","status":"completed","toolCallId":%q,"_meta":{"tool_name":%q},"rawInput":{"path":"src/a.go"},"rawOutput":"done"}}`, id, name)))
	}
	notify("unbound", "sandbox_read")
	capture := h.MirrorSandbox()
	notify("duplicate", "sandbox_read")
	notify("other", "dyna_post")
	if !slices.Equal(labels, []string{"read a.go", "mcp__dyna__post a.go"}) {
		t.Fatalf("labels: %v", labels)
	}
	call := capture()
	req := contract.ToolRequest{Turn: "turn", Call: "late", Tool: "read"}
	if !call.Start(req) {
		t.Fatal("active prompt refused")
	}
	h.turn.current = &reply{}
	call.Finish(req, contract.ToolResult{Content: []contract.ToolContent{{Type: "image", Data: "late"}}})
	if call.Start(req) || len(h.turn.current.held) != 0 || len(r.held) != 5 {
		t.Fatal("stale image crossed the prompt boundary")
	}
}
