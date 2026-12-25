package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
)

func TestRuntimeReceiptReplayedAfterOutput(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("work")
	first, inputs := r.dispatch("first", b, false)
	worker := private.Conversation{Session: "s", Room: "r", Generation: first.Generation, Workspace: first.Workspace, Activation: first.Activation, Model: first.Model}
	ack := func(seq contract.DeliverySeq) error {
		return r.s.RuntimeDeliveryDone(r.ctx, worker, first.Turn, seq)
	}
	if err := ack(inputs[0].Seq); err != nil {
		t.Fatal(err)
	}
	r.owner("unread steer")
	_, steer := r.dispatch("steer", b, false)
	// The reconnect replays the start, but the worker's pending output commits
	// before its native ledger answers that start with the same receipt.
	_, replay := r.dispatch("resume", b, true)
	out := contract.TurnOutputRequest{Outcome: contract.TurnCompleted}
	r.end(first.Turn, out)
	if err := ack(replay[0].Seq); err != nil {
		t.Fatalf("replayed receipt: %v", err)
	}
	if err := ack(steer[0].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted unread steer: %v", err)
	}
	r.now = r.now.Add(time.Second)
	next, pending := r.dispatch("next", b, false)
	if next.Generation != first.Generation || len(pending) != 1 || pending[0].Seq != steer[0].Seq || pending[0].Consumed {
		t.Fatalf("unexpected work after replay: %+v %+v", next, pending)
	}
	r.end(first.Turn, out)
	if err := ack(inputs[0].Seq); err != nil {
		t.Fatalf("duplicate after next turn started: %v", err)
	}
	if err := ack(pending[0].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted next turn's input: %v", err)
	}
	r.end(next.Turn, out)
	if err := ack(pending[0].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted a read on a different turn: %v", err)
	}
	r.now = r.now.Add(time.Second)
	r.owner("new generation")
	b.Model.ID = "other"
	fresh, _ := r.dispatch("fresh", b, false)
	if err := ack(inputs[0].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted receipt from retired generation: %v", err)
	}
	worker.Generation, worker.Model = fresh.Generation, fresh.Model
	if err := ack(inputs[0].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("new generation claimed an old turn: %v", err)
	}
}

func TestRuntimeReceiptCannotConsumeAReassignedInput(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	r.owner("work")
	binding := ConversationBinding{Model: contract.ModelChoice{ID: "model"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	first, inputs := r.dispatch("first", binding, false)
	seq := inputs[0].Seq
	ack := func(c Conversation) error {
		return r.s.RuntimeDeliveryDone(r.ctx, private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}, c.Turn, seq)
	}
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseHarnessFailed})
	r.now = r.now.Add(time.Second)
	r.owner("continue")
	next, _ := r.dispatch("next", binding, false)
	if next.Generation != first.Generation {
		t.Fatal("test requires a retry on the same generation")
	}
	if err := ack(first); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old turn acknowledged the retry: %v", err)
	}
	for range 2 {
		if err := ack(next); err != nil {
			t.Fatal(err)
		}
	}
	r.computeHello("replacement")
	if err := ack(next); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old workspace still accepted: %v", err)
	}
}

func TestWorkerLossDoesNotRepeatAnUnacknowledgedWrite(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("write one")
	old, initial := r.dispatch("first", b, false)
	worker := private.Conversation{Session: "s", Room: "r", Generation: old.Generation, Workspace: old.Workspace, Activation: old.Activation, Model: old.Model}
	if _, err := r.s.ClaimWorker(r.ctx, worker, old.Turn); err != nil {
		t.Fatal(err)
	}
	r.owner("write two")
	_, steer := r.dispatch("again", b, false)
	if len(steer) != 1 || steer[0].Queue == nil {
		t.Fatalf("missing steer: %+v", steer)
	}
	out := contract.TurnOutputRequest{Turn: old.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseInterrupted}
	event := contract.Event{ID: "lost", Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Body: contract.TurnEnded{Session: "s", Turn: out.Turn, Outcome: out.Outcome, Cause: out.Cause}}
	if err := r.s.EndLostConversation(r.ctx, "s", out, event, 0); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Second)
	r.owner("check progress")
	next, inputs := r.dispatch("next", b, false)
	if next.Generation == old.Generation || next.Recovery == "" || len(inputs) != 3 || inputs[0].Seq != initial[0].Seq || inputs[1].Seq != steer[0].Seq || inputs[2].Consumed {
		t.Fatalf("recovery: %+v %+v", next, inputs)
	}
	for _, input := range inputs[:2] {
		if !input.Consumed || !input.Uncertain {
			t.Fatalf("ambiguous command would execute again: %+v", input)
		}
	}
}

// Older migration fixtures start at the current schema and undo later steps.
const dropAfter159 = dropRoomWants + dropAgentResults + dropQuotaNotice + dropRuntimeRecovery
const dropRuntimeRecovery = `ALTER TABLE conversation_receipts DROP COLUMN confirmed_turn;
 ALTER TABLE deliveries DROP COLUMN runtime_retry;`

func TestRuntimeRecoverySurvivesUpgradeAndRestart(t *testing.T) {
	r := newHandoffRig(t)
	dir := filepath.Dir(r.s.lock.Name())
	reopen := func() {
		t.Helper()
		if err := r.s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		r.s = s
		t.Cleanup(func() { s.Close() })
	}
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("write")
	first, _ := r.dispatch("first", b, false)
	lose := func(c Conversation) {
		t.Helper()
		worker := private.Conversation{Session: "s", Room: "r", Generation: c.Generation, Workspace: c.Workspace, Activation: c.Activation, Model: c.Model}
		if _, err := r.s.ClaimWorker(r.ctx, worker, c.Turn); err != nil {
			t.Fatal(err)
		}
		out := contract.TurnOutputRequest{Turn: c.Turn, Outcome: contract.TurnFailed, Cause: contract.CauseInterrupted}
		event := contract.Event{ID: contract.EventID("lost" + string(c.Turn)), Room: "r", Time: r.now, From: contract.Principal{Kind: contract.PrincipalSession, Session: "s"}, Body: contract.TurnEnded{Session: "s", Turn: c.Turn, Outcome: out.Outcome, Cause: out.Cause}}
		if err := r.s.EndLostConversation(r.ctx, "s", out, event, c.Activation.Generation); err != nil {
			t.Fatal(err)
		}
		r.now = r.now.Add(time.Second)
	}
	if _, err := r.s.writer.Exec(dropAfter159 + `UPDATE meta SET value='159' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	reopen()
	if err := compareSchema(r.s.writer); err != nil {
		t.Fatal(err)
	}
	lose(first)
	reopen()
	d, err := r.s.DispatchConversation(r.ctx, "s", "early", contract.Event{Time: r.now}, false, false, r.plan(b, ""))
	if err != nil || d.Turn != "" || d.LostRuntime != b.Activation {
		t.Fatalf("spent or forgot wake during cooldown: %+v %v", d, err)
	}
	b.Activation = r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	next, inputs := r.dispatch("next", b, false)
	if len(inputs) != 1 || !inputs[0].Uncertain || !inputs[0].Consumed {
		t.Fatalf("unsafe replay: %+v", inputs)
	}
	lose(next)
	b.Activation = r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)
	d, err = r.s.DispatchConversation(r.ctx, "s", "loop", contract.Event{Time: r.now}, false, false, r.plan(b, ""))
	if err != nil || d.Turn != "" || d.LostRuntime.Generation != 0 {
		t.Fatalf("repeated retry: %+v %v", d, err)
	}
}

func TestRuntimePreflightBelongsToOneWorkerAndTurn(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("work")
	first, _ := r.dispatch("first", b, false)
	worker := private.Conversation{Session: "s", Room: "r", Generation: first.Generation, Workspace: first.Workspace, Activation: first.Activation, Model: first.Model}
	check := func(want RuntimePreflight) {
		t.Helper()
		c, err := r.s.SessionConversation(r.ctx, worker.Session)
		if err != nil || c.Preflight != want {
			t.Fatalf("preflight %q, want %q: %v", c.Preflight, want, err)
		}
	}
	check(RuntimeWaiting)
	if _, err := r.s.writer.Exec(`UPDATE session_conversations SET binding=CAST(json_remove(CAST(binding AS TEXT),'$.Preflight') AS BLOB)`); err != nil {
		t.Fatal(err)
	}
	channel := func(drained, legacy, stop contract.TurnID) {
		t.Helper()
		got, sent, err := r.s.RuntimeChannel(r.ctx, worker, drained)
		if err != nil || got != legacy || sent != stop {
			t.Fatalf("inherited %q, stop %q: %v", got, sent, err)
		}
	}
	channel("", first.Turn, "")
	if _, _, err := r.s.RequestTurnStop(r.ctx, worker.Session, r.now); err != nil {
		t.Fatal(err)
	}
	channel("", "", first.Turn)
	check(RuntimeStopping)
	// A link lost before flushing Stop has no proof the worker received it.
	channel("", "", first.Turn)
	channel(first.Turn, "", "")
	check(RuntimeWaiting)
	if err := r.s.GrantRuntimeContext(r.ctx, worker, first.Turn); err != nil {
		t.Fatal(err)
	}
	check(RuntimeGranted)
	if _, _, err := r.s.OpenRuntimeConversation(r.ctx, worker); err != nil {
		t.Fatal(err)
	}
	// A second disconnect between the new process hello and its start.
	r.dispatch("replay", b, true)
	check(RuntimeWaiting)
	if err := r.s.GrantRuntimeContext(r.ctx, worker, first.Turn); err != nil {
		t.Fatal(err)
	}
	r.end(first.Turn, contract.TurnOutputRequest{Outcome: contract.TurnCompleted})
	r.now = r.now.Add(time.Second)
	r.owner("next input")
	next, _ := r.dispatch("next", b, false)
	if next.Generation != first.Generation {
		t.Fatal("expected warm generation")
	}
	if err := r.s.GrantRuntimeContext(r.ctx, worker, first.Turn); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale context: %v", err)
	}
	check(RuntimeWaiting)
}

func TestFailedTurnConfirmsOnlyItsOwnReadSteer(t *testing.T) {
	r := newHandoffRig(t)
	r.computeHello("compute")
	b := ConversationBinding{Model: contract.ModelChoice{ID: "m"}, Harness: contract.HarnessPig, Activation: r.s.activateForTurn(t, contract.ProviderOpenAI, "a", r.now)}
	r.owner("start")
	first, _ := r.dispatch("first", b, false)
	worker := private.Conversation{Session: "s", Room: "r", Generation: first.Generation, Workspace: first.Workspace, Activation: first.Activation, Model: first.Model}
	ack := func(turn contract.TurnID, seq contract.DeliverySeq) error {
		return r.s.RuntimeDeliveryDone(r.ctx, worker, turn, seq)
	}
	r.owner("consumed steer")
	r.owner("unread steer")
	_, steers := r.dispatch("steer", b, false)
	if len(steers) != 2 || steers[0].Queue == nil {
		t.Fatalf("missing steers: %+v", steers)
	}
	seq := steers[0].Seq
	if err := ack(first.Turn, seq); err != nil {
		t.Fatal(err)
	}
	failed := contract.TurnOutputRequest{Outcome: contract.TurnFailed, Cause: contract.CauseModelFailed}
	r.end(first.Turn, failed)
	if err := ack(first.Turn, steers[1].Seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted unread steer: %v", err)
	}
	// The replayed receipt was queued behind the failed result. It may land
	// before or after the retry takes the input, but cannot change its routing.
	delivery := func() string {
		t.Helper()
		var snapshot string
		if err := r.s.Read().QueryRow(`SELECT json_array(state,turn,queue,wake,reply_kind,reply_target_kind,reply_target_id,reply_home,reply_to) FROM deliveries WHERE to_kind='session' AND to_id='s' AND seq=?`, seq).Scan(&snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	confirm := func(turn contract.TurnID) {
		t.Helper()
		before := delivery()
		if err := ack(turn, seq); err != nil {
			t.Fatalf("late receipt for %s: %v", turn, err)
		}
		if after := delivery(); before != after {
			t.Fatalf("late receipt changed delivery: %s -> %s", before, after)
		}
	}
	confirm(first.Turn)
	r.now = r.now.Add(time.Second)
	next, inputs := r.dispatch("next", b, false)
	if next.Generation != first.Generation || len(inputs) != 3 || inputs[1].Seq != seq {
		t.Fatalf("missing retry: %+v %+v", next, inputs)
	}
	confirm(first.Turn)
	if err := ack(next.Turn, seq); err != nil {
		t.Fatal(err)
	}
	// A retry can already carry a recovery sentinel. Its latest proof of
	// consumption must not overwrite that original routing decision.
	if _, err := r.s.writer.Exec(`UPDATE conversation_receipts SET generation=? WHERE session='s' AND seq=?`, uncertainReceipt, seq); err != nil {
		t.Fatal(err)
	}
	r.end(next.Turn, failed)
	confirm(next.Turn)
	if err := ack(first.Turn, seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted a superseded receipt: %v", err)
	}
	r.now = r.now.Add(time.Second)
	r.owner("new generation")
	b.Model.ID = "other"
	fresh, pending := r.dispatch("fresh", b, false)
	if fresh.Generation == first.Generation || len(pending) < 2 || pending[1].Seq != seq || !pending[1].Uncertain {
		t.Fatalf("lost recovery marker: %+v", pending)
	}
	if err := ack(next.Turn, seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("accepted retired generation: %v", err)
	}
	worker.Generation, worker.Model = fresh.Generation, fresh.Model
	if err := ack(next.Turn, seq); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("new generation claimed prior receipt: %v", err)
	}
}

func TestUpgradeDoesNotInferAReceiptTurn(t *testing.T) {
	r := newHandoffRig(t)
	dir := filepath.Dir(r.s.lock.Name())
	if _, err := r.s.writer.Exec(dropAfter163 + `ALTER TABLE conversation_receipts DROP COLUMN confirmed_turn;
 INSERT INTO conversation_receipts(session,seq,generation) VALUES('s',1,'original');
 UPDATE meta SET value='160' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var generation string
	var turn sql.NullString
	if err := s.Read().QueryRow(`SELECT generation,confirmed_turn FROM conversation_receipts WHERE session='s' AND seq=1`).Scan(&generation, &turn); err != nil || generation != "original" || turn.Valid {
		t.Fatalf("upgraded receipt %q %+v: %v", generation, turn, err)
	}
}
