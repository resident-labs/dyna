package store_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	. "github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func activationStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx := context.Background()
	err = s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO rooms(id,name,created_at,cpus,mem_bytes) VALUES('r','r',0,1,1),('other','other',0,1,1);
 INSERT INTO proxy_auths(id,provider,record,updated_at) VALUES('pa','claude','',0),('pb','claude','',0),('pz','openai-compatible-zai','',0);
 INSERT INTO accounts(id,proxy_id,provider,label) VALUES('a','pa','anthropic','A'),('b','pb','anthropic','B'),('z','pz','zai','Z');
 INSERT INTO account_rooms(account,room) VALUES('b','other')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, ctx
}

func eligible(t *testing.T, s *Store, ctx context.Context, room contract.RoomID) []string {
	t.Helper()
	ids, err := s.EligibleAccountProxyIDs(ctx, room)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// A provider with no activation keeps every account eligible, as before. Once a switch begins none of the provider's
// accounts is offered new work until the new one is published; then only it is, and the room allowlist still applies to
// it. Another provider is untouched throughout.
func TestActivationNarrowsEligibilityToTheActiveAccount(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	active := func(room contract.RoomID, want ...string) {
		t.Helper()
		if got, err := s.ActiveAccountProxyIDs(ctx, room); err != nil || !slices.Equal(got, want) {
			t.Fatalf("active accounts for %s: %v %v, want %v", room, got, err, want)
		}
	}
	active("other")
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pa", "pb", "pz"}) {
		t.Fatalf("legacy eligibility changed: %v", got)
	}
	_, first, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "a", now)
	if err != nil {
		t.Fatal(err)
	}
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pz"}) {
		t.Fatalf("a first switch still serves the provider's accounts: %v", got)
	}
	if err := s.CloseProviderRoute(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ProviderRuntimeStarting(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishProviderActivation(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pa", "pz"}) {
		t.Fatalf("published: %v", got)
	}
	active("other", "pa")
	serving, err := s.ServingAccountProxyIDs(ctx)
	if err != nil || !slices.Equal(serving, []string{"pa", "pz"}) {
		t.Fatalf("serving: %v %v", serving, err)
	}
	_, second, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now)
	if err != nil {
		t.Fatal(err)
	}
	active("other")
	// Work already running keeps its account through the gate's own route; nothing new is offered it while it drains.
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pz"}) {
		t.Fatalf("a draining provider offers new work its account: %v", got)
	}
	if err := s.CloseProviderRoute(ctx, second, now); err != nil {
		t.Fatal(err)
	}
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pz"}) {
		t.Fatalf("switching serves the provider: %v", got)
	}
	if err := s.ProviderRuntimeStopped(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ProviderRuntimeStarting(ctx, second, now); err != nil {
		t.Fatal(err)
	}
	if err := s.PublishProviderActivation(ctx, second, now); err != nil {
		t.Fatal(err)
	}
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pb", "pz"}) {
		t.Fatalf("after the switch: %v", got)
	}
	active("other", "pb")
	active("r")
	// B serves only the room its allowlist names: room r is blocked, not given another account.
	if got := eligible(t, s, ctx, "r"); !slices.Equal(got, []string{"pz"}) {
		t.Fatalf("a room outside the active account's allowlist got: %v", got)
	}
}

// Generations come from one sequence and are never reused: A, then B, then A again gives three generations.
func TestActivationGenerationsAreNeverReused(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	var seen []int64
	for _, account := range []contract.AccountID{"a", "b", "a"} {
		seen = append(seen, storetest.Activate(t, s, contract.ProviderAnthropic, account).Generation)
	}
	// A held attempt spends its generation too.
	_, held, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderZAI, "z", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.HoldProviderSwitch(ctx, held, "start failed", now); err != nil {
		t.Fatal(err)
	}
	_, again, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderZAI, "z", now)
	if err != nil {
		t.Fatal(err)
	}
	seen = append(seen, held.Generation, again.Generation)
	if !slices.IsSorted(seen) || len(slices.Compact(slices.Clone(seen))) != len(seen) {
		t.Fatalf("generations repeat or go back: %v", seen)
	}
	got, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := (private.Activation{Provider: contract.ProviderAnthropic, Account: "a", Generation: seen[2]}); got.Providers[contract.ProviderAnthropic].Activation != want {
		t.Fatalf("A back again must be a new activation: %+v, want %+v", got.Providers[contract.ProviderAnthropic].Activation, want)
	}
}

// A held switch keeps its attempt, its detail and the runtime that may still run. While that runtime is recorded the next
// switch does not begin; once it is recorded stopped, the switch begins with the route still closed, never draining, so the
// held account serves nothing again. The held run's own steps are refused. An engine that stops mid-switch leaves it held,
// with the runtime it recorded.
func TestHoldAndRecover(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	first := storetest.Activate(t, s, contract.ProviderAnthropic, "a")
	_, second, _ := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now)
	if _, _, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now); !errors.Is(err, ErrSwitchUnderWay) {
		t.Fatalf("a second switch began over a draining one: %v", err)
	}
	s.CloseProviderRoute(ctx, second, now)
	if err := s.HoldProviderSwitch(ctx, second, "old runtime did not stop", now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now); !errors.Is(err, ErrRuntimeLive) {
		t.Fatalf("a switch began while the held runtime may run: %v", err)
	}
	if err := s.ProviderRuntimeStarting(ctx, second, now); !errors.Is(err, ErrSwitchLost) {
		t.Fatalf("a held switch recorded a runtime to start: %v", err)
	}
	if err := s.ProviderRuntimeStopped(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	before, third, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now)
	if err != nil {
		t.Fatal(err)
	}
	if before.State != contract.ProviderHeld || before.Attempt != second || before.Detail != "old runtime did not stop" || before.Activation != first || before.Live.Account != "" {
		t.Fatalf("the held row lost what the next run needs: %+v", before)
	}
	read, _ := s.ProviderActivations(ctx)
	if row := read.Providers[contract.ProviderAnthropic]; row.State != contract.ProviderSwitching {
		t.Fatalf("a switch from held drains, so the held account serves again: %+v", row)
	}
	if serves, err := s.ActivationServes(ctx, first); err != nil || serves {
		t.Fatalf("the held account serves again: %v %v", serves, err)
	}
	if err := s.PublishProviderActivation(ctx, second, now); !errors.Is(err, ErrSwitchLost) {
		t.Fatalf("a superseded attempt published: %v", err)
	}
	if err := s.PublishProviderActivation(ctx, third, now); !errors.Is(err, ErrSwitchLost) {
		t.Fatalf("an attempt published with no runtime recorded: %v", err)
	}
	if third.Generation <= second.Generation {
		t.Fatalf("a rerun reused a generation: %d after %d", third.Generation, second.Generation)
	}
	if err := s.ProviderRuntimeStarting(ctx, third, now); err != nil {
		t.Fatal(err)
	}
	read, _ = s.ProviderActivations(ctx)
	if err := s.RecoverProviderSwitches(ctx, now); err != nil {
		t.Fatal(err)
	}
	after, _ := s.ProviderActivations(ctx)
	if row := after.Providers[contract.ProviderAnthropic]; row.State != contract.ProviderHeld || row.Attempt != third || row.Live != third || row.Activation != first || after.Revision == read.Revision {
		t.Fatalf("recovery: %+v (revision %d → %d)", row, read.Revision, after.Revision)
	}
	if got := eligible(t, s, ctx, "other"); !slices.Equal(got, []string{"pz"}) {
		t.Fatalf("a held provider serves: %v", got)
	}
	if err := s.ProviderRuntimeStopped(ctx, second, now); !errors.Is(err, ErrSwitchLost) {
		t.Fatalf("a runtime that is not the recorded one was recorded stopped: %v", err)
	}
}

// A provider held from serving, its runtime unvouched for, keeps that runtime recorded; the next switch, to the same
// account included, stops it before it begins, and never drains.
func TestHeldActivationSwitchesWithoutServing(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	first := storetest.Activate(t, s, contract.ProviderAnthropic, "a")
	if held, err := s.HoldActivation(ctx, first, "retirement unconfirmed", now); err != nil || !held {
		t.Fatalf("hold: %v %v", held, err)
	}
	read, _ := s.ProviderActivations(ctx)
	if row := read.Providers[contract.ProviderAnthropic]; row.Live != first {
		t.Fatalf("the held runtime is not recorded: %+v", row)
	}
	again := storetest.Activate(t, s, contract.ProviderAnthropic, "a")
	if again == first || again.Generation <= first.Generation {
		t.Fatalf("the same account came back on its old activation: %+v", again)
	}
	if serves, err := s.ActivationServes(ctx, first); err != nil || serves {
		t.Fatalf("the held activation serves: %v %v", serves, err)
	}
}

// Any change to any provider's row outdates every admission read before it, a zero (legacy) one included.
func TestCheckAdmissionFailsClosedOnAnyChange(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	check := func(admission Admission) error {
		return s.Write(ctx, func(tx *sql.Tx) error { return s.CheckAdmission(ctx, tx, admission) })
	}
	read, err := s.ProviderActivations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	legacy := Admission{Revision: read.Revision}
	if err := check(legacy); err != nil {
		t.Fatalf("a current legacy admission was refused: %v", err)
	}
	_, attempt, err := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderZAI, "z", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := check(legacy); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("a legacy admission read before a switch began still runs: %v", err)
	}
	read, _ = s.ProviderActivations(ctx)
	during := Admission{Revision: read.Revision}
	s.CloseProviderRoute(ctx, attempt, now)
	if err := check(during); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("an admission survived the route closing: %v", err)
	}
	s.ProviderRuntimeStarting(ctx, attempt, now)
	s.PublishProviderActivation(ctx, attempt, now)
	read, _ = s.ProviderActivations(ctx)
	if err := check(Admission{Activation: attempt, Revision: read.Revision}); err != nil {
		t.Fatalf("a current admission was refused: %v", err)
	}
}

// An activation is current only while it is its provider's serving one; a zero one only while the provider is not governed.
func TestCheckActivation(t *testing.T) {
	s, ctx := activationStore(t)
	now := time.Unix(1000, 0)
	check := func(activation private.Activation) error {
		return s.Write(ctx, func(tx *sql.Tx) error { return s.CheckActivation(ctx, tx, activation) })
	}
	legacy := private.Activation{Provider: contract.ProviderAnthropic}
	if err := check(legacy); err != nil {
		t.Fatal(err)
	}
	_, a, _ := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "a", now)
	if err := check(legacy); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("legacy still current once a switch began: %v", err)
	}
	s.CloseProviderRoute(ctx, a, now)
	s.ProviderRuntimeStarting(ctx, a, now)
	s.PublishProviderActivation(ctx, a, now)
	if err := check(a); err != nil {
		t.Fatal(err)
	}
	_, b, _ := s.BeginProviderSwitch(ctx, LegacyRoutes{}, contract.ProviderAnthropic, "b", now)
	if err := check(a); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("a draining provider's activation passed: %v", err)
	}
	s.CloseProviderRoute(ctx, b, now)
	if err := check(a); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("a switching provider's old activation passed: %v", err)
	}
	s.ProviderRuntimeStopped(ctx, a, now)
	s.ProviderRuntimeStarting(ctx, b, now)
	s.PublishProviderActivation(ctx, b, now)
	if err := check(a); !errors.Is(err, ErrAdmissionStale) {
		t.Fatalf("the old account passed after the switch: %v", err)
	}
	if err := check(private.Activation{Provider: contract.ProviderZAI}); err != nil {
		t.Fatalf("another provider changed: %v", err)
	}
}
