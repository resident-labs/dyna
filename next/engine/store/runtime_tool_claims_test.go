package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

// claimRig is a session's runtime conversation on its open turn, with direct tools granted or not.
func claimRig(t *testing.T, policy string) (*handoffRig, private.Conversation, Conversation) {
	t.Helper()
	r := newHandoffRig(t)
	r.computeHello("workspace")
	b := ConversationBinding{Model: contract.ModelChoice{Provider: contract.ModelProviderOpenAI, ID: "m"}, Harness: contract.HarnessPig, ToolPolicy: policy, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "acct", r.now)}
	r.owner("work")
	c, _ := r.dispatch("first", b, false)
	return r, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}, c
}

func (r *handoffRig) claims() int {
	r.t.Helper()
	var n int
	if err := r.s.Read().QueryRow(`SELECT count(*) FROM runtime_tool_claims`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// An invocation is claimed once, across an engine restart too, and none after its turn is sealed. The claims go when the
// turn ends.
func TestADirectToolRunsOnce(t *testing.T) {
	r, conv, c := claimRig(t, "dyna-v1")
	claim := func(turn contract.TurnID, invocation string) bool {
		t.Helper()
		claimed, err := r.s.ClaimRuntimeTool(r.ctx, conv, turn, invocation)
		if err != nil {
			t.Fatalf("%s %q: %v", turn, invocation, err)
		}
		return claimed
	}
	long := strings.Repeat("i", 1<<16)
	if !claim(c.Turn, "toolu_1") || claim(c.Turn, "toolu_1") || !claim(c.Turn, long) || claim(c.Turn, long) {
		t.Fatal("an invocation was not claimed exactly once")
	}
	var longest int
	if err := r.s.Read().QueryRow(`SELECT max(length(invocation)) FROM runtime_tool_claims`).Scan(&longest); err != nil || longest != 32 {
		t.Fatalf("kept %d bytes: %v", longest, err)
	}
	if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, ""); err == nil {
		t.Fatal("an empty invocation was claimed")
	}
	for _, turn := range []contract.TurnID{"", "other"} {
		if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, turn, "toolu_2"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("turn %q: %v", turn, err)
		}
	}

	var file string
	if err := r.s.Read().QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&file); err != nil {
		t.Fatal(err)
	}
	r.s.Close()
	s, err := Open(filepath.Dir(file))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	r.s = s
	if claim(c.Turn, "toolu_1") || !claim(c.Turn, "toolu_2") {
		t.Fatal("a restart forgot or lost a claim")
	}

	for range 2 {
		if err := r.s.SealRuntimeTools(r.ctx, "s", c.Turn); err != nil {
			t.Fatal(err)
		}
	}
	if claim(c.Turn, "toolu_3") || claim(c.Turn, "toolu_1") || r.claims() != 4 {
		t.Fatalf("claimed after the seal, %d kept", r.claims())
	}
	if _, err := r.s.writer.Exec(`UPDATE turns SET ended_at=1,outcome='completed' WHERE id=?`, c.Turn); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SealRuntimeTools(r.ctx, "s", c.Turn); err != nil || r.claims() != 0 {
		t.Fatalf("an ended turn keeps %d claims: %v", r.claims(), err)
	}
}

// A direct tool needs the box to still be the conversation's, not ready: a session's turn claims on a failed or lost box,
// while every other request of the turn still needs it ready. A changed workspace, a closing session or an activation that
// no longer serves claims nothing.
func TestADirectToolOutlivesItsCompute(t *testing.T) {
	r, conv, c := claimRig(t, "dyna-v1")
	for _, state := range []contract.BoxState{contract.BoxFailed, contract.BoxLost, contract.BoxStopped, contract.BoxReady} {
		if _, err := r.s.writer.Exec(`UPDATE boxes SET state=? WHERE id='b'`, state); err != nil {
			t.Fatal(err)
		}
		claimed, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, "toolu_"+string(state))
		if want := state != contract.BoxStopped; claimed != want || want != (err == nil) {
			t.Fatalf("%s box: %v %v", state, claimed, err)
		}
		if err := r.check(c, private.Pin{Turn: c.Turn}); (state == contract.BoxReady) != (err == nil) {
			t.Fatalf("%s box admits the turn's other requests: %v", state, err)
		}
	}
	if _, err := r.s.writer.Exec(`UPDATE sessions SET state='closing' WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, "closing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("closing session: %v", err)
	}
	if _, err := r.s.writer.Exec(`UPDATE sessions SET state='open' WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	r.computeHello("replaced")
	if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, "replaced"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("changed workspace: %v", err)
	}
	r.computeHello(c.Workspace)
	_, attempt, err := r.s.BeginProviderSwitch(r.ctx, LegacyRoutes{}, conv.Activation.Provider, "next", r.now)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.CloseProviderRoute(r.ctx, attempt, r.now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, "held"); !errors.Is(err, ErrConversationHeld) {
		t.Fatalf("held activation: %v", err)
	}
}

// Only a role that runs Dyna tools claims one.
func TestADirectToolNeedsItsGrant(t *testing.T) {
	r, conv, c := claimRig(t, "tools")
	if _, err := r.s.ClaimRuntimeTool(r.ctx, conv, c.Turn, "toolu_1"); !errors.Is(err, ErrToolNotGranted) || r.claims() != 0 {
		t.Fatalf("ungranted claim: %v", err)
	}
}
