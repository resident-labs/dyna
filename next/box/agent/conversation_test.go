package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/fakeharness"
)

// ledgerPi is Pi as the runner sees it, with a ledger per conversation: a new conversation starts with an empty one. Compact holds until
// Abort when hold is set.
type ledgerPi struct {
	mu            sync.Mutex
	texts         []string
	ledger        map[contract.DeliverySeq]bool
	conversations int
	release       chan struct{} // Start waits for it, if set
	hold          bool
	failNew       int // NewConversation fails this many times first
	aborted       chan struct{}
	abort         sync.Once
}

func (p *ledgerPi) Start(_ context.Context, id contract.TurnID, inputs []contract.TurnInput, accepted func()) (contract.TurnEnded, error) {
	p.mu.Lock()
	for _, input := range inputs {
		p.texts = append(p.texts, input.Text)
		p.ledger[input.Delivery] = true
	}
	release := p.release
	p.mu.Unlock()
	accepted()
	if release != nil {
		<-release
	}
	return contract.TurnEnded{Turn: id, Outcome: "completed"}, nil
}
func (p *ledgerPi) Delivered(_ context.Context, id contract.DeliverySeq) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ledger[id], nil
}
func (p *ledgerPi) NewConversation(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNew > 0 {
		p.failNew--
		return errors.New("pi could not open a new session file")
	}
	p.conversations++
	p.ledger = map[contract.DeliverySeq]bool{}
	return nil
}
func (p *ledgerPi) Compact(ctx context.Context, _ int64) (harness.Compaction, error) {
	if !p.hold {
		return harness.Compaction{}, nil
	}
	select {
	case <-p.aborted:
		return harness.Compaction{}, context.Canceled
	case <-ctx.Done():
		return harness.Compaction{}, ctx.Err()
	}
}
func (p *ledgerPi) Abort(context.Context) error {
	if p.aborted != nil {
		p.abort.Do(func() { close(p.aborted) })
	}
	return nil
}
func (p *ledgerPi) TransferModel(context.Context, contract.TurnID, contract.ModelChoice, int, string) (harness.ModelTransfer, error) {
	return harness.ModelTransfer{Path: "switched"}, nil
}
func (p *ledgerPi) Continue(context.Context, contract.TurnID, func()) (contract.TurnEnded, error) {
	panic("unexpected continuation")
}
func (p *ledgerPi) Recover(id contract.TurnID, _ []contract.TurnInput) (contract.TurnEnded, bool, error) {
	return contract.TurnEnded{Turn: id, Outcome: "completed"}, true, nil
}
func (p *ledgerPi) SetPromptSections(context.Context, []contract.ContextSection) error { return nil }
func (p *ledgerPi) Steer(context.Context, contract.TurnInput) error                    { return nil }
func (p *ledgerPi) FollowUp(context.Context, contract.TurnInput) error                 { return nil }
func (p *ledgerPi) ClearQueue(context.Context) error                                   { return nil }
func (p *ledgerPi) Close() error                                                       { return nil }
func (p *ledgerPi) Done() <-chan struct{}                                              { return nil }

// boundRunner is a runner over Pi's wrapper whose record starts as rec, saved where a restart would read it.
func boundRunner(t *testing.T, pi *ledgerPi, rec handoffRecord) (*Runner, *handoffStart, *sinkFake) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state", "handoff-gen")
	if rec.Gen != "" {
		if err := rec.save(path); err != nil {
			t.Fatal(err)
		}
	}
	w := &handoffStart{boxHarness: pi, file: func() string { return "/sessions/current.jsonl" }, sessions: t.TempDir(), path: path, rec: rec}
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	return &Runner{Harness: w, Sink: sink}, w, sink
}

func boundStart(turn contract.TurnID, gen, recovery string, inputs ...contract.TurnInput) contract.BoxMessage {
	return contract.BoxMessage{Body: contract.TurnStart{Turn: turn, Inputs: inputs, Conversation: &contract.ConversationStart{Generation: gen, Recovery: recovery}}}
}

// An input the conversation being left took, but the box never reported done, is not done in the new one: the new conversation is
// opened before the ledger is read, and the input reaches it with the recovery ahead of it.
func TestRunnerBindsTheConversationBeforeReadingTheLedger(t *testing.T) {
	pi := &ledgerPi{ledger: map[contract.DeliverySeq]bool{5: true}}
	runner, w, sink := boundRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	if err := runner.Handle(t.Context(), boundStart("t", "g2", "RECOVERY", contract.TurnInput{Delivery: 5, Text: "the input"})); err != nil {
		t.Fatal(err)
	}
	<-sink.done
	runner.turns.Wait()
	if pi.conversations != 1 || len(pi.texts) != 1 || !strings.HasPrefix(pi.texts[0], "RECOVERY") || !strings.HasSuffix(pi.texts[0], "the input") {
		t.Fatalf("conversations %d, prompts %q", pi.conversations, pi.texts)
	}
	if want := (handoffRecord{Gen: "g2", Bound: true, Status: handoffAccepted}); w.rec != want || onDisk(t, w.path) != want {
		t.Fatalf("memory %+v, disk %+v", w.rec, onDisk(t, w.path))
	}
	// The same generation again reads the ledger as before, and carries nothing.
	if err := runner.Handle(t.Context(), boundStart("t2", "g2", "RECOVERY", contract.TurnInput{Delivery: 6, Text: "next"})); err != nil {
		t.Fatal(err)
	}
	<-sink.done
	runner.turns.Wait()
	if pi.conversations != 1 || pi.texts[1] != "next" || !sink.acked[5] || !sink.acked[6] {
		t.Fatalf("conversations %d, prompts %q, acked %v", pi.conversations, pi.texts, sink.acked)
	}
}

// A replay of the running turn leaves its conversation as it is, whatever it names: the engine pinned it when it dispatched the turn.
func TestRunnerLeavesTheRunningTurnsConversation(t *testing.T) {
	release := make(chan struct{})
	pi := &ledgerPi{ledger: map[contract.DeliverySeq]bool{}, release: release}
	runner, w, sink := boundRunner(t, pi, handoffRecord{})
	if err := runner.Handle(t.Context(), boundStart("t", "g1", "", contract.TurnInput{Delivery: 1, Text: "first"})); err != nil {
		t.Fatal(err)
	}
	// The replays come once Pi has taken the turn, past its opening.
	runner.mu.Lock()
	ready := runner.ready
	runner.mu.Unlock()
	<-ready
	for _, gen := range []string{"g2", "g1"} {
		if err := runner.Handle(t.Context(), boundStart("t", gen, "", contract.TurnInput{Delivery: 1, Text: "first"})); err != nil {
			t.Fatal(err)
		}
	}
	close(release)
	<-sink.done
	runner.turns.Wait()
	if w.Generation() != "g1" || pi.conversations != 1 || len(pi.texts) != 1 {
		t.Fatalf("generation %q, conversations %d, prompts %q", w.Generation(), pi.conversations, pi.texts)
	}
}

// failingBind is a harness whose conversation cannot open.
type failingBind struct{ fakeharness.Harness }

func (*failingBind) Generation() string { return "" }
func (*failingBind) Bind(context.Context, contract.ConversationStart) error {
	return errors.New("agy is not signed in on this host")
}

// A conversation that cannot open fails the turn as a setup failure, with the inputs unread, the harness's own text and the channel open;
// a harness that cannot bind at all fails it the same way.
func TestRunnerFailsATurnWhoseConversationCannotOpen(t *testing.T) {
	for name, h := range map[string]harness.Harness{"bind fails": &failingBind{}, "cannot bind": &fakeharness.Harness{}} {
		t.Run(name, func(t *testing.T) {
			sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
			runner := &Runner{Harness: h, Sink: sink}
			if err := runner.Handle(t.Context(), boundStart("t", "g1", "", contract.TurnInput{Delivery: 1, Text: "hello"})); err != nil {
				t.Fatalf("the channel would end: %v", err)
			}
			ended := <-sink.done
			if ended.Turn != "t" || ended.Outcome != contract.TurnFailed || ended.Cause != contract.CauseSetupFailed || ended.Error == "" || len(sink.acked) != 0 {
				t.Fatalf("ended %+v, acked %v", ended, sink.acked)
			}
			if name == "bind fails" && ended.Error != "agy is not signed in on this host" {
				t.Fatalf("the refusal was reworded: %q", ended.Error)
			}
			// The turn clears after the engine has its ending.
			runner.turns.Wait()
			runner.mu.Lock()
			active := runner.active
			runner.mu.Unlock()
			if active != "" {
				t.Fatalf("turn %q still active", active)
			}
		})
	}
}

// A new conversation that cannot open leaves the generation untaken: the turn fails, and the next turn of the same generation opens it
// and carries its recovery, instead of running in the conversation being left.
func TestRunnerRetriesAGenerationWhoseConversationCouldNotOpen(t *testing.T) {
	pi := &ledgerPi{ledger: map[contract.DeliverySeq]bool{}, failNew: 1}
	runner, w, sink := boundRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	if err := runner.Handle(t.Context(), boundStart("t1", "g2", "RECOVERY", contract.TurnInput{Delivery: 1, Text: "first try"})); err != nil {
		t.Fatal(err)
	}
	if ended := <-sink.done; ended.Outcome != contract.TurnFailed || ended.Cause != contract.CauseSetupFailed {
		t.Fatalf("ended %+v", ended)
	}
	runner.turns.Wait()
	if w.Generation() != "g1" {
		t.Fatalf("generation %q taken before its conversation opened", w.Generation())
	}
	// A restart in between would open a new conversation: the saved record already names the generation.
	if saved := onDisk(t, w.path); saved.Gen != "g2" || saved.Status != handoffPending {
		t.Fatalf("saved %+v", saved)
	}
	if err := runner.Handle(t.Context(), boundStart("t2", "g2", "RECOVERY", contract.TurnInput{Delivery: 1, Text: "first try"})); err != nil {
		t.Fatal(err)
	}
	<-sink.done
	runner.turns.Wait()
	if pi.conversations != 1 || len(pi.texts) != 1 || !strings.HasPrefix(pi.texts[0], "RECOVERY") || w.Generation() != "g2" {
		t.Fatalf("conversations %d, prompts %q, generation %q", pi.conversations, pi.texts, w.Generation())
	}
}

// A compaction of the conversation being left stops before the new one opens.
func TestRunnerStopsACompactionOfTheConversationItLeaves(t *testing.T) {
	pi := &ledgerPi{ledger: map[contract.DeliverySeq]bool{}, hold: true, aborted: make(chan struct{})}
	runner, w, sink := boundRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.Compact{Turn: "quiet", OverTokens: 1}}); err != nil {
		t.Fatal(err)
	}
	for {
		runner.mu.Lock()
		compacting := runner.compacting != nil
		runner.mu.Unlock()
		if compacting {
			break
		}
	}
	if err := runner.Handle(t.Context(), boundStart("t", "g2", "", contract.TurnInput{Delivery: 1, Text: "after"})); err != nil {
		t.Fatal(err)
	}
	<-sink.done
	runner.turns.Wait()
	sink.mu.Lock()
	answered := len(sink.compacted) == 1 && sink.compacted[0].Error != ""
	sink.mu.Unlock()
	if !answered || w.Generation() != "g2" || pi.conversations != 1 {
		t.Fatalf("compaction answers %+v, generation %q, conversations %d", sink.compacted, w.Generation(), pi.conversations)
	}
}

// Real PiG: each generation is a fresh session file that starts from its own recovery, once; nothing an earlier generation's
// conversation holds reaches the model, a switch back to an earlier model gets a generation of its own, and a restart inside a bound
// generation reads no session file.
func TestRealPiStartsEachBoundGenerationFresh(t *testing.T) {
	b := newPiBox(t, "reply one", "reply two", "reply three", "reply four")
	native, w := b.open(hello(""))
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1)}
	run := func(runner *Runner, turn contract.TurnID, gen, recovery string, delivery contract.DeliverySeq, text string) {
		t.Helper()
		if err := runner.Handle(t.Context(), boundStart(turn, gen, recovery, contract.TurnInput{Delivery: delivery, Text: text})); err != nil {
			t.Fatal(err)
		}
		if ended := <-sink.done; ended.Error != "" {
			t.Fatal(ended.Error)
		}
		runner.turns.Wait()
	}
	runner := &Runner{Harness: w, Sink: sink}
	run(runner, "t1", "a1", "RECOVERY_A1", 1, "PRIVATE_A1")
	run(runner, "t2", "a1", "RECOVERY_A1", 2, "second in a1")
	first := native.SessionFile()
	run(runner, "t3", "b1", "RECOVERY_B1", 3, "first in b1")
	if native.SessionFile() == first {
		t.Fatal("the new generation wrote the earlier session file")
	}
	for i, want := range []struct{ has, lacks []string }{
		{[]string{"RECOVERY_A1", "PRIVATE_A1"}, nil},
		{[]string{"PRIVATE_A1", "second in a1"}, nil},
		{[]string{"RECOVERY_B1", "first in b1"}, []string{"PRIVATE_A1", "RECOVERY_A1", "second in a1"}},
	} {
		sent := b.sent(i)
		for _, text := range want.has {
			if strings.Count(sent, text) != 1 {
				t.Errorf("request %d has %q %d times:\n%s", i, text, strings.Count(sent, text), sent)
			}
		}
		for _, text := range want.lacks {
			if strings.Contains(sent, text) {
				t.Errorf("request %d carries %q from another generation", i, text)
			}
		}
	}
	// A restart while the next generation's recovery is owed: Pi opens a new file, and the text comes with the turn, not from a file.
	if err := w.Bind(t.Context(), contract.ConversationStart{Generation: "a2", Recovery: "RECOVERY_A2"}); err != nil {
		t.Fatal(err)
	}
	native.Close()
	reopened, w2 := b.open(hello(""))
	if w2.rec != (handoffRecord{Gen: "a2", Bound: true, Status: handoffPending}) || w2.history != "" {
		t.Fatalf("record %+v, history %q", w2.rec, w2.history)
	}
	run(&Runner{Harness: w2, Sink: sink}, "t4", "a2", "RECOVERY_A2", 4, "back on a")
	if reopened.SessionFile() == first || strings.Contains(b.sent(3), "PRIVATE_A1") || strings.Count(b.sent(3), "RECOVERY_A2") != 1 {
		t.Fatalf("after the restart, file %s:\n%s", reopened.SessionFile(), b.sent(3))
	}
	if entries, err := os.ReadDir(b.sessions); err != nil || len(entries) != 3 {
		t.Fatalf("session files %v: %v", entries, err)
	}
}

// summarizingPi is Pi with a summary the test controls: it holds until release closes or its context ends, which is the only way PiG's
// summary stops, and counts the model calls. called gets a value as each call begins, if set.
type summarizingPi struct {
	ledgerPi
	calls   atomic.Int32
	summary string
	release chan struct{}
	called  chan struct{}
}

func (p *summarizingPi) Summarize(ctx context.Context, instructions string) (string, error) {
	p.calls.Add(1)
	if p.called != nil {
		p.called <- struct{}{}
	}
	if !strings.Contains(instructions, "next step") {
		return "", errors.New("no handoff instructions")
	}
	if p.release != nil {
		select {
		case <-p.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return p.summary, nil
}

func askRunner(t *testing.T, pi *summarizingPi, rec handoffRecord) (*Runner, *handoffStart, *sinkFake) {
	t.Helper()
	runner, w, sink := boundRunner(t, &pi.ledgerPi, rec)
	w.boxHarness = pi
	sink.answered = make(chan struct{}, 4)
	return runner, w, sink
}

// Pi's summary of an idle conversation goes to the engine masked, for the request and generation it was asked for. A repeat of the
// request while the summary runs asks the model nothing more, and the request is recorded before the model is asked, so after a restart
// the same request gets no summary and no second call.
func TestHandoffAskSummarizesOnceAndMasks(t *testing.T) {
	secret := "ghp_" + strings.Repeat("a", 30)
	pi := &summarizingPi{ledgerPi: ledgerPi{ledger: map[contract.DeliverySeq]bool{}}, summary: "goal and next step, token " + secret, release: make(chan struct{}), called: make(chan struct{}, 1)}
	runner, w, sink := askRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	ask := contract.HandoffAsk{Generation: "g1", Request: "r1"}
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: ask}); err != nil {
		t.Fatal(err)
	}
	<-pi.called
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: ask}); err != nil {
		t.Fatal(err)
	}
	if turn, request := runner.ModelPin(); turn != "" || request != "r1" {
		t.Fatalf("pin %q %q", turn, request)
	}
	if onDisk(t, w.path).Asked != "r1" {
		t.Fatalf("the request was not recorded before the model was asked: %+v", onDisk(t, w.path))
	}
	// The answer counts as outstanding until the engine has it, after the summary itself has ended.
	hold := make(chan struct{})
	sink.mu.Lock()
	sink.holdAnswer = hold
	sink.mu.Unlock()
	close(pi.release)
	<-sink.answered
	runner.mu.Lock()
	answering, asking := runner.answering, runner.asking
	runner.mu.Unlock()
	if answering != 1 || asking != "" {
		t.Fatalf("while the answer is unacknowledged: answering %d, asking %q", answering, asking)
	}
	close(hold)
	for {
		runner.mu.Lock()
		answering = runner.answering
		runner.mu.Unlock()
		if answering == 0 {
			break
		}
	}
	if len(sink.handoffs) != 1 || sink.handoffs[0] != (contract.HandoffResultRequest{Generation: "g1", Request: "r1", Summary: "goal and next step, token [masked]"}) {
		t.Fatalf("answers %+v", sink.handoffs)
	}
	if _, request := runner.ModelPin(); request != "" {
		t.Fatalf("pin %q after the answer", request)
	}
	// After a restart the request is known and the summary is not: nothing is asked again.
	restarted := &summarizingPi{ledgerPi: ledgerPi{ledger: map[contract.DeliverySeq]bool{}}, summary: "again"}
	runner2, _, sink2 := askRunner(t, restarted, onDisk(t, w.path))
	if err := runner2.Handle(t.Context(), contract.BoxMessage{Body: ask}); err != nil {
		t.Fatal(err)
	}
	<-sink2.answered
	if pi.calls.Load() != 1 || restarted.calls.Load() != 0 || sink2.handoffs[0].Summary != "" {
		t.Fatalf("model calls %d and %d, answer %+v", pi.calls.Load(), restarted.calls.Load(), sink2.handoffs)
	}
}

// What gets no summary, answered at once: another generation, a running turn, and a harness with none.
func TestHandoffAskAnswersNoneItCannotGive(t *testing.T) {
	pi := &summarizingPi{ledgerPi: ledgerPi{ledger: map[contract.DeliverySeq]bool{}}, summary: "next step"}
	runner, _, sink := askRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g0", Request: "old"}}); err != nil {
		t.Fatal(err)
	}
	<-sink.answered
	release := make(chan struct{})
	pi.ledgerPi.release = release
	if err := runner.Handle(t.Context(), boundStart("t", "g1", "", contract.TurnInput{Delivery: 1, Text: "busy"})); err != nil {
		t.Fatal(err)
	}
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g1", Request: "busy"}}); err != nil {
		t.Fatal(err)
	}
	<-sink.answered
	close(release)
	<-sink.done
	runner.turns.Wait()
	agySink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, answered: make(chan struct{}, 1)}
	agyRunner := &Runner{Harness: &fakeharness.Harness{}, Sink: agySink}
	if err := agyRunner.Handle(t.Context(), contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g1", Request: "agy"}}); err != nil {
		t.Fatal(err)
	}
	<-agySink.answered
	if pi.calls.Load() != 0 || len(sink.handoffs) != 2 || sink.handoffs[0].Summary != "" || sink.handoffs[1].Summary != "" || agySink.handoffs[0].Summary != "" {
		t.Fatalf("model calls %d, answers %+v %+v", pi.calls.Load(), sink.handoffs, agySink.handoffs)
	}
}

// A summary whose time runs out is stopped and answered empty, and a turn in a new conversation that arrives during one stops it, each by
// ending the summary's context: Pi's Abort does not reach a summary.
func TestHandoffAskIsBoundedAndANewConversationStopsIt(t *testing.T) {
	pi := &summarizingPi{ledgerPi: ledgerPi{ledger: map[contract.DeliverySeq]bool{}, aborted: make(chan struct{})}, summary: "next step", release: make(chan struct{})}
	runner, _, sink := askRunner(t, pi, handoffRecord{Gen: "g1", Bound: true, Status: handoffAccepted})
	// The summary's time is the shorter of HandoffTimeout and what the channel has left.
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := runner.Handle(short, contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g1", Request: "slow"}}); err != nil {
		t.Fatal(err)
	}
	<-sink.answered
	if sink.handoffs[0].Summary != "" {
		t.Fatalf("answer %+v", sink.handoffs)
	}
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g1", Request: "second"}}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Handle(t.Context(), boundStart("t", "g2", "RECOVERY", contract.TurnInput{Delivery: 1, Text: "go on"})); err != nil {
		t.Fatal(err)
	}
	// The new conversation stops the summary at once, well inside its own limit.
	select {
	case <-sink.answered:
	case <-time.After(contract.HandoffTimeout / 3):
		t.Fatal("the new conversation did not stop the summary")
	}
	<-sink.done
	runner.turns.Wait()
	if sink.handoffs[1].Summary != "" || pi.conversations != 1 || !strings.HasPrefix(pi.texts[0], "RECOVERY") {
		t.Fatalf("answers %+v, conversations %d, prompts %q", sink.handoffs, pi.conversations, pi.texts)
	}
	select {
	case <-pi.ledgerPi.aborted:
		t.Fatal("a summary was stopped with Abort")
	default:
	}
}

// Real PiG: the summary covers the whole conversation, the newest turn included, in one request that declares no tools and leaves the
// session file as it was.
func TestRealPiSummarizesTheWholeConversationWithoutTools(t *testing.T) {
	b := newPiBox(t, "FIRST_REPLY", "NEWEST_REPLY", "goal, results and the next step")
	native, w := b.open(hello(""))
	sink := &sinkFake{acked: map[contract.DeliverySeq]bool{}, done: make(chan contract.TurnEnded, 1), answered: make(chan struct{}, 1)}
	runner := &Runner{Harness: w, Sink: sink}
	for i, text := range []string{"FIRST_TASK", "NEWEST_TASK"} {
		if err := runner.Handle(t.Context(), boundStart(contract.TurnID(text), "g1", "", contract.TurnInput{Delivery: contract.DeliverySeq(i + 1), Text: text})); err != nil {
			t.Fatal(err)
		}
		<-sink.done
		runner.turns.Wait()
	}
	if len(b.model.Requests()[0].Tools) == 0 {
		t.Fatal("the turn declared no tools, so the summary's lack of them proves nothing")
	}
	before, err := os.ReadFile(native.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Handle(t.Context(), contract.BoxMessage{Body: contract.HandoffAsk{Generation: "g1", Request: "r1"}}); err != nil {
		t.Fatal(err)
	}
	<-sink.answered
	after, err := os.ReadFile(native.SessionFile())
	if err != nil {
		t.Fatal(err)
	}
	requests := b.model.Requests()
	if sink.handoffs[0].Summary != "goal, results and the next step" || len(requests) != 3 || string(after) != string(before) {
		t.Fatalf("answer %+v, requests %d, file grew %d bytes", sink.handoffs, len(requests), len(after)-len(before))
	}
	summary := b.sent(2)
	if len(requests[2].Tools) != 0 || !strings.Contains(summary, "FIRST_TASK") || !strings.Contains(summary, "NEWEST_TASK") || !strings.Contains(summary, "NEWEST_REPLY") {
		t.Fatalf("tools %d, request:\n%s", len(requests[2].Tools), summary)
	}
}
