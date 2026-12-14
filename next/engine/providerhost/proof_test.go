package providerhost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgyLaunchRequiresIsolationAndReadiness(t *testing.T) {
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
		})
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

func TestAgyAdoptsExistingReceiptAfterDeploy(t *testing.T) {
	for _, fault := range []string{"plain", "agy2", "damaged", "missing", "rebooted", "changed-id"} {
		t.Run(fault, func(t *testing.T) {
			s, a := proofFixture(t)
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			id, boot, err := s.receipt(a)
			if err != nil {
				t.Fatal(err)
			}
			claim := s.Layout.ProviderBoot(identity(a))
			switch fault {
			case "plain":
			case "agy2":
				err = os.WriteFile(claim, []byte("agy2 "+strings.Repeat("1", 64)+" "+id+" "+boot), 0600)
			case "damaged":
				err = os.WriteFile(claim, []byte("agy2 broken "+id+" "+boot), 0600)
			case "missing":
				err = os.Remove(claim)
			case "changed-id":
				err = os.WriteFile(filepath.Join(s.Layout.Data, name(a)), []byte(strings.Repeat("3", 64)+" true "+identity(a)), 0600)
			default:
				err = os.WriteFile(filepath.Join(s.Layout.Data, fault), nil, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := logCalls(t)
			restart := &Supervisor{Layout: s.Layout, Binary: s.Binary + ".new"}
			err = restart.Start(t.Context(), a)
			calls := strings.TrimPrefix(logCalls(t), before)
			if strings.Contains(calls, "run ") || strings.Contains(calls, "rm ") || strings.Contains(calls, "capture") {
				t.Fatal(calls)
			}
			if fault != "plain" && fault != "agy2" {
				if !errors.Is(err, ErrRuntimeLost) {
					t.Fatalf("adopted different runtime: %v", err)
				}
				return
			}
			if err != nil || strings.Count(calls, "provider-link probe") != 1 {
				t.Fatal(err, calls)
			}
			if current, nonce, err := restart.receipt(a); err != nil || current != id || nonce != boot {
				t.Fatal("receipt changed identity", err)
			}
		})
	}
}
