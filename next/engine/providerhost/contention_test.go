package providerhost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract/private"
)

func TestSwitchInspectionGetsFreshDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), switchRuntimeTimeout)
		defer cancel()
		// The host stays busy across the first inspector's deadline. The second
		// has to wait for the same operation, then leave time for launch and proof.
		free := time.After(77230 * time.Millisecond)
		calls := 0
		err := retryPodman(ctx, private.Activation{}, "inspection", func(check context.Context) error {
			calls++
			select {
			case <-free:
				return nil
			case <-check.Done():
				return errLookup
			}
		})
		deadline, _ := ctx.Deadline()
		if err != nil || calls != 2 || time.Until(deadline) < time.Minute {
			t.Fatalf("inspection: %v, attempts %d, launch budget %v", err, calls, time.Until(deadline))
		}
	})
}

func TestSwitchInspectionBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), switchRuntimeTimeout)
		defer cancel()
		start := time.Now()
		attempts := 0
		err := retryPodman(ctx, private.Activation{}, "inspection", func(check context.Context) error {
			attempts++
			<-check.Done()
			return errLookup
		})
		if !errors.Is(err, errLookup) || attempts != 3 || time.Since(start) != switchRuntimeTimeout {
			t.Fatalf("exhaustion: %v after %d attempts over %s", err, attempts, time.Since(start))
		}
	})
}

func TestSwitchRetriesInspectionWithoutReplayingLaunch(t *testing.T) {
	for adapter, setup := range map[string]func(*testing.T) (*Supervisor, private.Activation){"pig": fixture, "agy": proofFixture, "vibe": vibeFixture} {
		t.Run(adapter, func(t *testing.T) {
			s, a := setup(t)
			if err := os.WriteFile(filepath.Join(s.Layout.Data, "busy"), []byte("container inspect"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			id, boot, err := s.receipt(a)
			log := logCalls(t)
			if err != nil || id == "" || boot != "fixture-runtime-boot" ||
				strings.Count(log, "run --detach") != 1 || strings.Count(log, "container inspect ") != 2 || strings.Count(log, "provider-link probe") != 1 {
				t.Fatalf("unverified or repeated launch: %v\n%s", err, log)
			}
			if adapter != "pig" && strings.Count(log, "capture\n") != 2 {
				t.Fatal("lost isolation proof", log)
			}
		})
	}
}

func TestSwitchRetriesReadOnlyChecks(t *testing.T) {
	for _, command := range []string{"container exists", "ps --all", "exec"} {
		t.Run(command, func(t *testing.T) {
			s, a := fixture(t)
			if err := os.WriteFile(filepath.Join(s.Layout.Data, "busy"), []byte(command), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if log := logCalls(t); strings.Count(log, "run --detach") != 1 || strings.Count(log, command+" ") < 2 {
				t.Fatal(log)
			}
		})
	}
}

func TestSwitchReconcilesRemoval(t *testing.T) {
	for _, fault := range []string{"busy-after-rm", "lost-rm-reply", "replace-at-rm", "busy"} {
		t.Run(fault, func(t *testing.T) {
			s, a := fixture(t)
			if err := s.Start(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			// An interrupted launch has no receipt. Even here the first
			// observed ID must survive retries and exclude a replacement.
			if err := os.Remove(s.Layout.ProviderBoot(identity(a))); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.Layout.Data, fault), []byte("rm --force"), 0600); err != nil {
				t.Fatal(err)
			}
			before := logCalls(t)
			err := s.Stop(t.Context(), a)
			log := strings.TrimPrefix(logCalls(t), before)
			want := 1
			if fault == "busy" {
				want = 2 // first rm failed without removing the container
			}
			if strings.Count(log, "rm --force") != want {
				t.Fatalf("unexpected removal count: %s", log)
			}
			if fault == "replace-at-rm" {
				if !errors.Is(err, ErrRuntimeLost) || strings.Count(log, "container inspect ") != 2 {
					t.Fatalf("retried after identity changed: %v\n%s", err, log)
				}
				return
			}
			if err != nil || strings.Count(log, "container exists "+name(a)) != 3 {
				t.Fatalf("stop: %v\n%s", err, log)
			}
			next := a
			next.Generation++
			next.Account = "second"
			if err := s.Start(t.Context(), next); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSwitchFencesUnprovedLaunch(t *testing.T) {
	for _, failure := range []string{"bad-inspect", "bad-run"} {
		t.Run(failure, func(t *testing.T) {
			s, a := fixture(t)
			fault := filepath.Join(s.Layout.Data, failure)
			if err := os.WriteFile(fault, nil, 0600); err != nil {
				t.Fatal(err)
			}
			err := s.Start(t.Context(), a)
			if err == nil {
				t.Fatal("accepted unproved launch")
			}
			if failure == "bad-inspect" && (!errors.Is(err, errLookup) || !strings.Contains(err.Error(), "newly launched") ||
				!strings.Contains(err.Error(), "3 Podman attempts") || strings.Count(logCalls(t), "container inspect ") != 3) {
				t.Fatalf("exhaustion: %v\n%s", err, logCalls(t))
			}
			if id, _, err := s.receipt(a); err != nil || id != "" {
				t.Fatalf("published unverified launch: %s %v", id, err)
			}
			if err := os.Remove(fault); err != nil {
				t.Fatal(err)
			}
			next := a
			next.Generation++
			next.Account = "second"
			before := logCalls(t)
			if err := s.Start(t.Context(), next); !errors.Is(err, ErrRuntimeLost) {
				t.Fatalf("overlapping launch: %v", err)
			}
			if calls := strings.TrimPrefix(logCalls(t), before); strings.Count(calls, "container inspect ") != 1 || strings.Contains(calls, "run --detach") {
				t.Fatal("retried a foreign activation", calls)
			}
			if err := s.Stop(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context(), next); err != nil {
				t.Fatal(err)
			}
			log := logCalls(t)
			if strings.Count(log, "run --detach") != 2 || strings.Count(log, "rm --force") != 1 ||
				strings.Index(log, "rm --force") > strings.LastIndex(log, "run --detach") {
				t.Fatal(log)
			}
		})
	}
}

func TestSwitchProofRetriesOnlyMissingSample(t *testing.T) {
	for adapter, setup := range map[string]func(*testing.T) (*Supervisor, private.Activation){"agy": proofFixture, "vibe": vibeFixture} {
		for _, fault := range []string{"", "changed-process", "changed-capture"} {
			t.Run(adapter+"/"+fault, func(t *testing.T) {
				s, a := setup(t)
				for _, flag := range []string{"busy-capture", "busy-after-probe", fault} {
					if flag != "" {
						if err := os.WriteFile(filepath.Join(s.Layout.Data, flag), nil, 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				err := s.Start(t.Context(), a)
				if fault == "" && err != nil || fault != "" && !errors.Is(err, ErrRuntimeLost) {
					t.Fatalf("proof: %v", err)
				}
				log := logCalls(t)
				before, after, ok := strings.Cut(log, "provider-link probe\n")
				if !ok || strings.Count(log, "run --detach") != 1 || !strings.Contains(before, "capture\ncapture\n") || after != "capture\ncapture\n" {
					t.Fatal(log)
				}
				if id, _, err := s.receipt(a); err != nil || (id != "") != (fault == "") {
					t.Fatalf("unexpected receipt: %s, %v", id, err)
				}
			})
		}
	}
}
