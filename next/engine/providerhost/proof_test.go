package providerhost

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/harness/testutil"
)

func proofFixture(t *testing.T) (*Supervisor, private.Activation) {
	t.Helper()
	s, a := fixture(t)
	a.Provider = contract.ProviderAgy
	a.Account = "agy-fixture"
	token := s.Layout.HostAgyToken(string(a.Account))
	if err := os.MkdirAll(filepath.Dir(token), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("synthetic-only"), 0600); err != nil {
		t.Fatal(err)
	}
	return s, a
}

func TestAgyProofBelongsToOneLiveBoot(t *testing.T) {
	s, a := proofFixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	calls := logCalls(t)
	proof, lost, err := s.AgyProof(a)
	if err != nil || lost == nil {
		t.Fatalf("fresh launch: %v", err)
	}
	for _, other := range []private.Activation{
		{Provider: a.Provider, Account: a.Account, Generation: a.Generation + 1},
		{Provider: a.Provider, Account: "other", Generation: a.Generation},
		{Provider: contract.ProviderOpenAI, Account: a.Account, Generation: a.Generation},
	} {
		if _, _, err := s.AgyProof(other); err == nil {
			t.Fatal("accepted foreign activation")
		}
		s.Revoke(other)
	}
	if next, signal, err := s.AgyProof(a); err != nil || next != proof || signal != lost {
		t.Fatal("foreign revoke invalidated boot")
	}
	restart := &Supervisor{Layout: s.Layout, Binary: s.Binary}
	if _, _, err := restart.AgyProof(a); err == nil {
		t.Fatal("adopted an on-disk receipt")
	}
	if logCalls(t) != calls {
		t.Fatal("read-only snapshot performed external operations")
	}
	if err := restart.Start(t.Context(), a); !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("adopted existing agy boot: %v", err)
	}
	if strings.Count(logCalls(t), "provider-link probe") != 1 {
		t.Fatal("restarted supervisor probed a stale boot")
	}
	s.Revoke(a)
	select {
	case <-lost:
	default:
		t.Fatal("old proof survived revoke")
	}
	if _, _, err := s.AgyProof(a); err == nil {
		t.Fatal("revoked proof returned")
	}
	s.Revoke(a)
	if err := s.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	a.Generation++
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	next, signal, err := s.AgyProof(a)
	if err != nil || next == proof || signal == lost {
		t.Fatal("new activation inherited proof")
	}
	if err := s.Stop(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	select {
	case <-signal:
	default:
		t.Fatal("proof survived stop")
	}
}

func TestUnprovenLaunchHasNoAgyProof(t *testing.T) {
	for _, broken := range []string{"unready", "changed-id", "missing-capture", "changed-process", "receipt-failure", "bad-run"} {
		t.Run(broken, func(t *testing.T) {
			s, a := proofFixture(t)
			t.Setenv("FAKE_RECEIPT_BLOCK", filepath.Dir(s.Layout.ProviderBoot(identity(a))))
			if err := os.WriteFile(filepath.Join(s.Layout.Data, broken), []byte("bad"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), a); err == nil {
				t.Fatal("unproved launch succeeded")
			} else if broken == "missing-capture" && err != ErrRuntimeLost {
				t.Fatal("provider startup disclosed smoke diagnostics")
			}
			if _, _, err := s.AgyProof(a); err == nil {
				t.Fatal("unproved launch was eligible")
			}
		})
	}
}

func TestRevokeCannotRaceAgyProofPublication(t *testing.T) {
	s, a := proofFixture(t)
	done := make(chan error, 1)
	func() {
		startLock.Lock()
		defer startLock.Unlock()
		go func() { done <- s.Start(t.Context(), a) }()
		testutil.Eventually(t, 3*time.Second, "pending launch", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.agy != nil })
		if _, _, err := s.AgyProof(a); err == nil {
			t.Fatal("pending boot accepted")
		}
		s.Revoke(a)
	}()
	if err := <-done; !errors.Is(err, ErrRuntimeLost) {
		t.Fatalf("revoked launch return: %v", err)
	}
	if _, _, err := s.AgyProof(a); err == nil {
		t.Fatal("revoked launch published late")
	}
}

func TestLinkReportingLostBootInvalidatesAgyProof(t *testing.T) {
	s, a := proofFixture(t)
	if err := s.Start(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	_, lost, err := s.AgyProof(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Layout.Data, "status"), []byte(provider.RuntimeLost), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Resume(t.Context(), a, "session", "generation", http.NotFoundHandler()); !errors.Is(err, ErrRuntimeLost) {
		t.Fatal(err)
	}
	select {
	case <-lost:
	default:
		t.Fatal("proof survived lost boot")
	}
}

func TestStopPublishedAfterLostBoot(t *testing.T) {
	ctx := t.Context()
	s, a := proofFixture(t)
	if err := s.Start(ctx, a); err != nil {
		t.Fatal(err)
	}
	restart := &Supervisor{Layout: s.Layout}
	id, _, err := restart.receipt(a)
	if err != nil || id == "" {
		t.Fatal(id, err)
	}
	initial := logCalls(t)
	for range 2 { // including a crash after physical removal but before the CAS
		if err := restart.StopPublished(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	calls := strings.TrimPrefix(logCalls(t), initial)
	if strings.Count(calls, "rm --force --time=5 "+id+"\n") != 1 || strings.Contains(calls, "exec ") || strings.Contains(calls, "run ") {
		t.Fatal(calls)
	}
	if got, err := os.ReadFile(s.Layout.HostAgyToken(string(a.Account))); err != nil || string(got) != "synthetic-only" {
		t.Fatal("stop changed sign-in")
	}
	if _, _, err := restart.AgyProof(a); err == nil {
		t.Fatal("reconstructed a boot proof")
	}
	if err := os.Remove(s.Layout.ProviderBoot(identity(a))); err != nil {
		t.Fatal(err)
	}
	if err := restart.StopPublished(ctx, a); err == nil {
		t.Fatal("accepted absence without a receipt")
	}
}

func TestStopPublishedRequiresReceiptAtRemoval(t *testing.T) {
	for _, fault := range []string{"missing", "damaged", "changed ID", "foreign label", "renamed", "unknown", "bad-inspect", "stuck"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			s, a := proofFixture(t)
			if err := s.Start(ctx, a); err != nil {
				t.Fatal(err)
			}
			restart := &Supervisor{Layout: s.Layout}
			id, _, err := restart.receipt(a)
			if err != nil || id == "" {
				t.Fatal(id, err)
			}
			root := s.Layout.Data
			receipt := s.Layout.ProviderBoot(identity(a))
			container := filepath.Join(root, name(a))
			switch fault {
			case "missing":
				err = os.Remove(receipt)
			case "damaged":
				err = os.WriteFile(receipt, []byte(id+" bad"), 0600)
			case "changed ID":
				err = os.WriteFile(container, []byte(strings.Repeat("1", 64)+" true "+identity(a)), 0600)
			case "foreign label":
				err = os.WriteFile(container, []byte(id+" true other"), 0600)
			case "renamed":
				err = os.Rename(container, filepath.Join(root, "renamed"))
			default:
				err = os.WriteFile(filepath.Join(root, fault), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := restart.StopPublished(ctx, a); err == nil {
				t.Fatal("accepted an unverified stop")
			}
			if fault != "stuck" && strings.Contains(logCalls(t), "rm --force") {
				t.Fatal("removed an unverified container")
			}
			if fault == "missing" {
				// The ordinary switch path can still clean up a launch interrupted
				// before its receipt was written.
				if err := restart.Stop(ctx, a); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRestoreAgyAuthenticatesExistingBoot(t *testing.T) {
	for _, fault := range []string{"same", "legacy", "missing", "damaged", "rebooted", "unknown", "changed-process", "process-incarnation", "changed-id", "missing-capture", "unready", "different mounts"} {
		t.Run(fault, func(t *testing.T) {
			s, a := proofFixture(t)
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			proof, _, err := s.AgyProof(a)
			if err != nil {
				t.Fatal(err)
			}
			id, boot, digest, err := s.readBoot(a)
			if err != nil || digest != proof.Digest() {
				t.Fatal("missing launch digest", err)
			}
			restart := &Supervisor{Layout: s.Layout, Binary: s.Binary}
			claim := s.Layout.ProviderBoot(identity(a))
			switch fault {
			case "same":
			case "legacy":
				err = os.WriteFile(claim, []byte(id+" "+boot), 0600)
			case "missing":
				err = os.Remove(claim)
			case "damaged":
				err = os.WriteFile(claim, []byte("agy2 broken "+id+" "+boot), 0600)
			case "changed-id":
				err = os.WriteFile(filepath.Join(s.Layout.Data, name(a)), []byte(strings.Repeat("3", 64)+" true "+identity(a)), 0600)
			case "different mounts":
				restart.Binary += ".different"
			default:
				err = os.WriteFile(filepath.Join(s.Layout.Data, fault), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := logCalls(t)
			err = restart.RestoreAgy(t.Context(), a)
			next, _, observed := restart.AgyProof(a)
			calls := strings.TrimPrefix(logCalls(t), before)
			if strings.Contains(calls, "run ") || strings.Contains(calls, "rm ") || strings.Contains(calls, "attach") {
				t.Fatal("startup mutated runtime")
			}
			if fault != "same" && fault != "legacy" {
				if !errors.Is(err, ErrRuntimeLost) || observed == nil {
					t.Fatal("restored unproven boot", err)
				}
				return
			}
			if err != nil || observed != nil || proof != next || strings.Count(calls, "capture\n") != 2 || strings.Count(calls, "provider-link probe") != 1 {
				t.Fatal(err, observed, calls)
			}
			if current, nonce, saved, err := restart.readBoot(a); err != nil || current != id || nonce != boot || saved != digest {
				t.Fatal("receipt changed identity", err)
			}
		})
	}
}
