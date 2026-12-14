package engine

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

type lostLinkHost struct {
	err error
}

func (h *lostLinkHost) Serve(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return h.err
}

func (h *lostLinkHost) Resume(context.Context, private.Activation, contract.SessionID, string, http.Handler) error {
	return h.err
}

func (h *lostLinkHost) Retire(context.Context, private.Activation, contract.SessionID, string) error {
	return nil
}

func TestLostRuntimeSelfHealsOncePerGeneration(t *testing.T) {
	for _, kind := range []string{"pig", "agy"} {
		t.Run(kind, func(t *testing.T) {
			r, agyID := newAgyGateRig(t)
			s, ctx := r.actions.service, r.ctx
			sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
			account := contract.AccountID("a")
			provider := contract.ProviderAnthropic
			sessionID := contract.SessionID("s1")
			if kind == "agy" {
				account = agyID
				provider = contract.ProviderAgy
				sessionID = "s4"
			}
			if _, p := r.activate(account); p != nil {
				t.Fatal(p)
			}
			if kind == "agy" {
				sqlExec(t, r.st, "UPDATE boxes SET state='ready', harness='' WHERE id='b4'")
			}
			snap, err := r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			gen1 := snap.Providers[provider].Activation
			if !snap.Providers[provider].Serving() || gen1.Account != account {
				t.Fatalf("initial activation = %+v", snap.Providers[provider])
			}

			s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler {
				return http.NotFoundHandler()
			})
			boxID := r.sessions[sessionID].Box
			if err := r.st.NoteBoxHello(ctx, boxID, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := r.st.Post(ctx, contract.Event{ID: "wake", Room: "r", From: contract.Principal{Kind: contract.PrincipalOwner}, Time: time.Now(), Body: contract.PostCreated{Text: "wake"}}, []contract.Delivery{{To: contract.Principal{Kind: contract.PrincipalSession, Session: sessionID}, Surface: contract.SurfaceSession, Wake: true, Reply: contract.ReplyChannel{Kind: contract.ReplyNone}}}); err != nil {
				t.Fatal(err)
			}
			startEv, err := s.engineEvent("r", contract.TurnStarted{})
			if err != nil {
				t.Fatal(err)
			}
			d, err := s.dispatchConversation(ctx, sessionID, "t1", startEv, false, false, "")
			if err != nil || d.Conversation.Activation != gen1 {
				t.Fatalf("dispatch = %+v (err=%v), want activation %+v", d, err, gen1)
			}
			r.runtimes.mu.Lock()
			r.runtimes.calls = nil
			r.runtimes.started = nil
			r.runtimes.mu.Unlock()

			target := s.runtimeTarget(r.sessions[sessionID], "", d.Conversation)
			if err := target.serve(ctx, nil); !errors.Is(err, providerhost.ErrRuntimeLost) {
				t.Fatalf("first serve = %v, want ErrRuntimeLost", err)
			}
			// Concurrent/duplicate ErrRuntimeLost for gen1 coalesces into one restart.
			s.providerGate.RecoverLostRuntime(gen1)
			s.providerGate.healWG.Wait()

			snap, err = r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row2 := snap.Providers[provider]
			if !row2.Serving() || row2.Account != account || row2.Generation <= gen1.Generation {
				t.Fatalf("after first self-heal = %+v (was gen %d)", row2, gen1.Generation)
			}
			r.runtimes.mu.Lock()
			startedCount := len(r.runtimes.started)
			calls := append([]string(nil), r.runtimes.calls...)
			r.runtimes.mu.Unlock()
			if startedCount != 1 {
				t.Fatalf("expected exactly 1 restart for gen1, got %d (%v)", startedCount, calls)
			}

			// A later ErrRuntimeLost on gen2 self-heals to gen3 immediately (no stale cooldown).
			s.providerGate.RecoverLostRuntime(row2.Activation)
			s.providerGate.healWG.Wait()
			snap, err = r.st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row3 := snap.Providers[provider]
			if !row3.Serving() || row3.Account != account || row3.Generation <= row2.Generation {
				t.Fatalf("after second self-heal = %+v (was gen %d)", row3, row2.Generation)
			}
		})
	}
}

func TestLostRuntimeFailedRecoveryRevertsAndRetriesAfterCooldown(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }
	s.providerGate.healCooldown = 10 * time.Second
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAnthropic].Activation

	r.runtimes.mu.Lock()
	r.runtimes.calls = nil
	r.runtimes.started = nil
	r.runtimes.failStart = true
	r.runtimes.mu.Unlock()

	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()

	// Cleanly failed start (attempt stopped) reverts to active instead of holding.
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; !row.Serving() || row.Activation != gen1 {
		t.Fatalf("after clean failed recovery = %+v, want active gen1", row)
	}

	// Within cooldown, another ErrRuntimeLost does not retry.
	r.runtimes.mu.Lock()
	r.runtimes.calls = nil
	r.runtimes.failStart = false
	r.runtimes.mu.Unlock()
	advance(5 * time.Second)
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()
	r.runtimes.mu.Lock()
	duringCooldown := len(r.runtimes.calls)
	r.runtimes.mu.Unlock()
	if duringCooldown != 0 {
		t.Fatalf("retried during cooldown: %v", r.runtimes.calls)
	}

	// Once cooldown elapses, recovery retries and self-heals to a fresh generation.
	advance(6 * time.Second)
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; !row.Serving() || row.Account != "a" || row.Generation <= gen1.Generation {
		t.Fatalf("after post-cooldown retry = %+v, want active gen > %d", row, gen1.Generation)
	}
}

func TestLostRuntimeContentionDoesNotBurnGeneration(t *testing.T) {
	r, agyID := newAgyGateRig(t)
	s, ctx := r.actions.service, r.ctx
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	s.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }
	s.providerGate.healCooldown = 5 * time.Second
	sqlExec(t, r.st, "UPDATE boxes SET state='stopped' WHERE id='b4'")
	if _, p := r.activate(agyID); p != nil {
		t.Fatal(p)
	}
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAgy].Activation

	// Hold AgyExclusive during the first recovery attempt to simulate contention.
	release, ok := s.AgyExclusive()
	if !ok {
		t.Fatal("could not acquire AgyExclusive")
	}
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()
	release()

	// Still on gen1 because AgyExclusive was busy; after cooldown, gen1 still heals.
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAgy]; !row.Serving() || row.Activation != gen1 {
		t.Fatalf("during contention = %+v, want unchanged gen1", row)
	}
	advance(6 * time.Second)
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAgy]; !row.Serving() || row.Account != agyID || row.Generation <= gen1.Generation {
		t.Fatalf("after contention cleared = %+v, want active gen > %d", row, gen1.Generation)
	}
}

func TestLostRuntimeUnstoppedFailedAttemptRetried(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAnthropic].Activation

	// Fail Start AND fail Stop of the new attempt (leaving an unknown live container).
	r.runtimes.mu.Lock()
	r.runtimes.failStart = true
	r.runtimes.probe = func(call string) {
		if strings.HasPrefix(call, "start ") {
			r.runtimes.mu.Lock()
			r.runtimes.failStop = true
			r.runtimes.mu.Unlock()
		}
	}
	r.runtimes.mu.Unlock()

	if !s.providerGate.recoverLostRuntime(ctx, gen1) {
		t.Fatal("failed stop was not retryable")
	}
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	failed := snap.Providers[contract.ProviderAnthropic]
	if !failed.Recovering() || failed.Live != failed.Attempt {
		t.Fatalf("lost failed attempt: %+v", failed)
	}
	r.runtimes.failStart, r.runtimes.failStop, r.runtimes.probe = false, false, nil
	r.runtimes.calls = nil
	if s.providerGate.recoverLostRuntime(ctx, gen1) {
		t.Fatal("retry did not heal")
	}
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; !row.Serving() || row.Generation <= failed.Attempt.Generation || strings.Join(r.runtimes.calls, ",") != "stop a,start a" {
		t.Fatalf("retry: %+v %v", row, r.runtimes.calls)
	}
}

func TestLostRuntimeDoesNotOverrideNewerOrHeldActivation(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	s, ctx := r.actions.service, r.ctx
	s.SetRuntime(ctx, ctx, &lostLinkHost{err: providerhost.ErrRuntimeLost}, nil)
	if _, p := r.activate("a"); p != nil {
		t.Fatal(p)
	}
	snap, err := r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen1 := snap.Providers[contract.ProviderAnthropic].Activation
	if _, p := r.activate("b"); p != nil {
		t.Fatal(p)
	}
	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gen2 := snap.Providers[contract.ProviderAnthropic].Activation

	r.runtimes.mu.Lock()
	r.runtimes.calls = nil
	r.runtimes.mu.Unlock()

	// Stale ErrRuntimeLost for gen1 must not disturb active gen2.
	s.providerGate.RecoverLostRuntime(gen1)
	s.providerGate.healWG.Wait()

	snap, err = r.st.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := snap.Providers[contract.ProviderAnthropic]; !row.Serving() || row.Activation != gen2 {
		t.Fatalf("stale recovery disturbed gen2: %+v", row)
	}
	r.runtimes.mu.Lock()
	calls := len(r.runtimes.calls)
	r.runtimes.mu.Unlock()
	if calls != 0 {
		t.Fatalf("stale recovery invoked runtime: %v", r.runtimes.calls)
	}

	// Held gen2 must not be recovered automatically.
	storetest.Hold(t, r.st, gen2)
	if _, _, err := r.st.BeginLostRuntimeSwitch(ctx, gen2, s.now()); !errors.Is(err, store.ErrAdmissionStale) {
		t.Fatalf("BeginLostRuntimeSwitch on held = %v, want ErrAdmissionStale", err)
	}
	s.providerGate.RecoverLostRuntime(gen2)
	s.providerGate.healWG.Wait()
	r.runtimes.mu.Lock()
	calls = len(r.runtimes.calls)
	r.runtimes.mu.Unlock()
	if calls != 0 {
		t.Fatalf("held recovery invoked runtime: %v", r.runtimes.calls)
	}
}
