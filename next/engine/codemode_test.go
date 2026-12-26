package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/live"
)

// Codemode is on for a profile that says nothing about it, saved or new, and only an explicit off turns it off.
func TestCodemodeIsOnUnlessTurnedOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	stored := `{"old":{"provider":"openai","model":"m","allowedModels":["m"],"thinking":"low"},"off":{"provider":"openai","model":"m","allowedModels":["m"],"thinking":"low","codemode":false}}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadProfiles(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{profiles: config}
	if !s.profileCodemode("old") || s.profileCodemode("off") || s.profileCodemode("missing") {
		t.Fatal("wrong defaults")
	}
	// Off is written out, or the next start would read it as on.
	data, err := json.Marshal(config.entries["off"])
	if err != nil || !strings.Contains(string(data), `"codemode":false`) {
		t.Fatalf("%s %v", data, err)
	}
}

// A session gets exec only when its box said that it can run it. A box from before codemode keeps bash and job, and the
// prompt for them, until it restarts. The prompt that a running program recovers is the one for the tools it has.
func TestExecWaitsForABoxThatCanRunIt(t *testing.T) {
	s, c, turn := directTurn(t)
	ctx := t.Context()
	session, current, p := s.currentConversation(ctx, c, private.Pin{Turn: turn})
	if p != nil {
		t.Fatal(p)
	}
	connect := func(can bool) {
		t.Helper()
		handle, problem := s.lockSession(ctx, c.Session)
		if problem != nil {
			t.Fatal(problem)
		}
		channel := live.NewChannel(func() {})
		channel.SetCodemode(contract.CodemodeSupport{Session: can})
		handle.SetChannel(channel)
		handle.Unlock()
	}
	preamble := func() string {
		t.Helper()
		answer, problem := s.ContextPrompt(ctx, boxCaller(c.Session), contract.ContextPromptRequest{Section: contract.ContextPreamble, Turn: turn, Workspace: c.Workspace})
		if problem != nil {
			t.Fatal(problem)
		}
		return answer.Sections[0].Text
	}
	for _, can := range []bool{false, true} {
		connect(can)
		hello, problem := s.RuntimeHello(ctx, s.runtimeTarget(session, "", current).binding)
		if problem != nil || hello.Codemode != can {
			t.Fatalf("box can %v: %v %v", can, hello.Codemode, problem)
		}
		// This box is from before exec for workflow agents.
		if s.agentCodemode(session.ID, session.Profile) {
			t.Fatal("a workflow agent got exec")
		}
		if strings.Contains(preamble(), "todo and exec") != can {
			t.Fatalf("box can %v: wrong prompt", can)
		}
	}
	// The box can run exec now, and the program from before it has bash until it parks.
	handle, _ := s.lookupSession(c.Session)
	handle.AttachRuntime(ctx, 1, "g", "w", turn, func(ctx context.Context, _ <-chan contract.BoxMessage, _ <-chan struct{}) error {
		<-ctx.Done()
		return ctx.Err()
	})
	handle.Unlock()
	for _, has := range []bool{false, true} {
		s.RuntimeCodemode(c.Session, has)
		if strings.Contains(preamble(), "todo and exec") != has {
			t.Fatalf("program has %v: wrong prompt", has)
		}
	}
}
