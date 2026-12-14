package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/providerhost"
	"github.com/resident-labs/dyna/engine/store"
	"github.com/resident-labs/dyna/engine/store/storetest"
)

func fixtureBoot(t *testing.T) podman.ProviderProof {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "perl"), []byte("#!/bin/sh\nprintf '%064d\\n' 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	observed, err := podman.CaptureProvider(ctx, podman.ProviderSpec{ID: strings.Repeat("1", 64), Name: "fixture", ActivationLabel: strings.Repeat("2", 64), ReadOnlyBinds: map[string]string{
		"/opt/dyna/runtime": "/fixture/runtime", box.AgyBinary: "/fixture/program", provider.TokenPath: "/fixture/synthetic", provider.EgressDir: "/fixture/exit",
	}})
	if err != nil {
		t.Fatal(err)
	}
	return observed
}

func TestReproofIsScopedToOneInventory(t *testing.T) {
	ctx := t.Context()
	observed := fixtureBoot(t)
	a := private.Activation{Provider: contract.ProviderAgy, Account: "fixture", Generation: 3}
	admission := box.AgyAdmission{Registration: 7, Destination: "fixture", Cutover: "verified", Engine: true}
	for _, scenario := range []string{"valid", "ordinary", "published", "unknown", "no boot", "rotate", "revision", "ledger", "lost snapshot", "revoked"} {
		t.Run(scenario, func(t *testing.T) {
			state := store.AgyReproof{Registration: admission.Registration, Cutover: admission.Cutover, Revision: 4, Ledger: 6}
			ordinary := scenario == "ordinary" || scenario == "published"
			if !ordinary {
				state.Activation = a
			}
			revoked := make(chan struct{})
			unavailable := errors.New("unavailable")
			var reads, boots int
			p := providerReproof{
				snapshot: func(_ context.Context, got box.AgyAdmission) (store.AgyReproof, error) {
					reads++
					if got.Registration != admission.Registration || got.Destination != admission.Destination || got.Cutover != admission.Cutover {
						t.Fatal("changed registration")
					}
					if scenario == "unknown" || scenario == "lost snapshot" && reads == 2 {
						return store.AgyReproof{}, unavailable
					}
					return state, nil
				},
				boot: func(got private.Activation) (podman.ProviderProof, <-chan struct{}, error) {
					boots++
					if got != a {
						t.Fatal("asked for another provider boot")
					}
					if scenario == "no boot" {
						return podman.ProviderProof{}, nil, unavailable
					}
					return observed, revoked, nil
				},
			}
			got, finish, err := p.begin(ctx, admission)
			if scenario == "unknown" || scenario == "no boot" {
				if got != (podman.ProviderProof{}) || finish != nil || err != unavailable {
					t.Fatal("missing evidence allowed an exception")
				}
				return
			}
			if err != nil || finish == nil {
				t.Fatalf("observation: %v", err)
			}
			if ordinary {
				if got != (podman.ProviderProof{}) || boots != 0 {
					t.Fatal("ordinary inventory requested a boot")
				}
			} else if got != observed || boots != 1 {
				t.Fatal("missing boot observation")
			}
			switch scenario {
			case "published":
				state.Activation = a
			case "revision":
				state.Revision++
			case "ledger":
				state.Ledger++
			case "rotate":
				state.Activation.Generation++
			case "revoked":
				close(revoked)
			}
			if accepted := finish() == nil; accepted != (scenario == "valid" || scenario == "ordinary") || reads != 2 {
				t.Fatalf("admission accepted=%t reads=%d boots=%d", accepted, reads, boots)
			}
		})
	}
}

// A deployed engine first forgets which hosts are remote. Identifying one
// requires a managed command, so it must be able to pass strict inspection
// without any boot held by the process that just exited.
func TestReproofIdentifiesRemoteComputeAfterRestart(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddHost(ctx, box.Host{Name: "remote", SSH: "ssh://remote", State: box.HostReady, EngineHost: new(bool)}); err != nil {
		t.Fatal(err)
	}
	probe := &inventoryRunner{}
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{}, machineIDFile: filepath.Join(t.TempDir(), "machine-id")}
	connect := func() {
		t.Helper()
		h, err := podman.New("ssh://remote", t.TempDir(), "remote", probe, "/data")
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return st.AgyAdmission(ctx, "remote", mutate)
		})
		proof := providerReproof{snapshot: st.AgyReproof, boot: (&providerhost.Supervisor{}).AgyProof}
		h.SetProviderProof(proof.begin)
		b.hosts["remote"] = h
	}
	connect()
	if _, err := b.hosts["remote"].MachineID(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := st.PlanAgyCutover(ctx, func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return b.Verify(ctx, "", snapshot, time.Minute)
	})
	if err != nil {
		t.Fatal(err)
	}
	cutover, err := st.BeginAgyCutover(ctx, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	probe.cutover = cutover.ID
	evidence, err := b.Verify(ctx, cutover.ID, plan.Snapshot, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if problems, err := st.RecordAgyEvidence(ctx, cutover.ID, plan.Snapshot.Revision, evidence, time.Now()); err != nil || len(problems) != 0 {
		t.Fatal(problems, err)
	}
	storetest.Activate(t, st, contract.ProviderAgy, "fixture")
	if err := st.HoldAgyOnEngineHost(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	connect()
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("f", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	probe.state = 32
	if err := b.identify(ctx, "remote"); err == nil {
		t.Fatal("identification skipped strict inspection")
	}
	probe.state = 0
	if err := b.identify(ctx, "remote"); err != nil {
		t.Fatal(err)
	}
	if a, _, err := st.AgyAdmission(ctx, "remote", false); err != nil || a.Engine {
		t.Fatal("remote compute was not identified", err)
	}
}

// An exec-only registration has no restore steps, but it must identify
// without granting any access to compute, before the cutover and on relaunch.
func TestReproofIdentifiesExecOnlyOnRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddHost(ctx, box.Host{Name: "exec", SSH: "ssh://exec", State: box.HostReady, ExecOnly: true, NoAgents: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgyCutoverPossible(ctx); !errors.Is(err, store.ErrAgyCutoverImpossible) {
		t.Fatal("unknown exec-only registration allowed first activation", err)
	}
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{}, machineIDFile: filepath.Join(t.TempDir(), "machine-id")}
	if err := os.WriteFile(b.machineIDFile, []byte(strings.Repeat("f", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	probe := &inventoryRunner{}
	restore := func() {
		t.Helper()
		h, err := podman.New("ssh://exec", t.TempDir(), "exec", probe, "/data")
		if err != nil {
			t.Fatal(err)
		}
		h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
			return st.AgyAdmission(ctx, "exec", mutate)
		})
		proof := providerReproof{snapshot: st.AgyReproof, boot: (&providerhost.Supervisor{}).AgyProof}
		h.SetProviderProof(proof.begin)
		b.hosts["exec"] = h
		if err := b.Restore(ctx); err != nil {
			t.Fatal(err)
		}
		b.WaitRecovered()
		if ctx.Err() != nil || b.recoveries["exec"] != nil {
			t.Fatalf("exec-only recovery: %v", ctx.Err())
		}
	}
	restore()
	if err := st.AgyCutoverPossible(ctx); err != nil {
		t.Fatal(err)
	}
	// Complete a real mixed-role cutover, then leave just the exec-only
	// registration to identify on the next boot.
	if err := st.AddHost(ctx, box.Host{Name: "full", SSH: "ssh://full", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	hold := storetest.BeginAgyCutover(t, st)
	snapshot, err := st.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	evidence, _ := storetest.AgyEvidence(ctx, snapshot)
	if problems, err := st.RecordAgyEvidence(ctx, hold.ID, snapshot.Revision, evidence, time.Now()); err != nil || len(problems) != 0 {
		t.Fatal(problems, err)
	}
	if err := st.RemoveHost(ctx, "full"); err != nil {
		t.Fatal(err)
	}

	if err := st.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	probe.cutover = hold.ID
	scans := 0
	probe.during = func() { scans++ }
	if err := os.WriteFile(b.machineIDFile, []byte("0123456789abcdef0123456789abcdef"), 0600); err != nil {
		t.Fatal(err)
	}
	restore()
	hosts, err := st.Hosts(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].EngineHost == nil || !*hosts[0].EngineHost || scans != 0 {
		t.Fatalf("exec-only identification: %+v, scans %d, %v", hosts, scans, err)
	}
	a, _, err := st.AgyAdmission(ctx, "exec", false)
	if err != nil {
		t.Fatal(err)
	}
	a.ExecOnly = false // Stale caller cannot gain provider authority.
	if _, err := st.AgyReproof(ctx, a); err == nil {
		t.Fatal("store issued compute reproof for exec-only host")
	}
	if _, err := b.scopeRunner(ctx, contract.ControlPlane); err == nil {
		t.Fatal("identification enabled control-plane execution on an exec-only host")
	}
	if r, err := b.scopeRunner(ctx, "exec"); err != nil || r != b.hosts["exec"] {
		t.Fatal("changed exec-only host runner", err)
	}
}

func TestEnginePlacementExpiresWhileWaitingForAdmission(t *testing.T) {
	boot := fixtureBoot(t)
	for _, scenario := range []string{"current", "revoke", "master", "forget"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.AddHost(ctx, box.Host{Name: "one", SSH: "user@one", State: box.HostReady, EngineHost: new(true)}); err != nil {
				t.Fatal(err)
			}
			probe := &inventoryRunner{}
			h, err := podman.New("user@one", t.TempDir(), "one", probe, "/data")
			if err != nil {
				t.Fatal(err)
			}
			h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
				return st.AgyAdmission(ctx, "one", mutate)
			})
			if _, err := h.MachineID(ctx); err != nil {
				t.Fatal(err)
			}
			// An engine registration gets no provider exception in either
			// cutover scan. Use the actual driver both times, then publish.
			b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{"one": h}}
			plan, err := st.PlanAgyCutover(ctx, func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
				return b.Verify(ctx, "", snapshot, time.Minute)
			})
			if err != nil {
				t.Fatal(err)
			}
			cutover, err := st.BeginAgyCutover(ctx, plan, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			probe.cutover = cutover.ID
			evidence, err := b.Verify(ctx, cutover.ID, plan.Snapshot, time.Minute)
			if err != nil || probe.inventoryReads != 2 {
				t.Fatal("strict inventory", probe.inventoryReads, err)
			}
			if problems, err := st.RecordAgyEvidence(ctx, cutover.ID, plan.Snapshot.Revision, evidence, time.Now()); err != nil || len(problems) != 0 {
				t.Fatal(problems, err)
			}
			activation := storetest.Activate(t, st, contract.ProviderAgy, "fixture")
			revoked := make(chan struct{})
			scans := 0
			probe.provider = "provider " + strings.Repeat("0", 63) + "1\n"
			probe.during = func() { scans++ }
			b.providerProof = providerReproof{snapshot: st.AgyReproof, boot: func(a private.Activation) (podman.ProviderProof, <-chan struct{}, error) {
				if a != activation {
					return podman.ProviderProof{}, nil, errors.New("different activation")
				}
				return boot, revoked, nil
			}}
			h.SetProviderProof(b.providerProof.begin)
			unlock := st.LockAdmission()
			observed := make(chan *store.EnginePlacement)
			accepted := make(chan bool)
			go func() {
				p, err := b.ObservePlacement(ctx, "one")
				if err != nil {
					t.Error(err)
				}
				observed <- p
				release := st.LockAdmission()
				defer release()
				ok := false
				if p != nil {
					ok, err = st.CheckEnginePlacement(ctx, p)
					if err != nil {
						t.Error(err)
					}
				}
				accepted <- ok
			}()
			p := <-observed
			switch scenario {
			case "revoke":
				close(revoked)
			case "master":
				if err := os.Remove(probe.primary); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(probe.primary, nil, 0600); err != nil {
					t.Error(err)
				}
			case "forget":
				b.forgetHost(ctx, "one")
			}
			unlock()
			if ok := <-accepted; p == nil || ok != (scenario == "current") || scans != 1 {
				t.Fatalf("placement=%t scans=%d", ok, scans)
			}
			if scenario == "current" {
				if _, err := b.AgyPlaceable(ctx, "one"); err == nil {
					t.Fatal("placement leaked into health")
				}
				if _, err := h.MachineID(ctx); err != nil || scans != 2 {
					t.Fatalf("command skipped independent proof: scans=%d err=%v", scans, err)
				}
			}
		})
	}
}

// Only a receipt-bound stop is available. A normal Stop or Start would be
// an attempt to run the activation path on the restarted engine.
type strandedRuntime struct {
	engine.ProviderRuntimes
	live, revoked private.Activation
	probe         *inventoryRunner
}

func (s *strandedRuntime) Revoke(a private.Activation) { s.revoked = a }
func (s *strandedRuntime) StopPublished(_ context.Context, a private.Activation) error {
	if a != s.live || a != s.revoked {
		return providerhost.ErrRuntimeLost
	}
	s.probe.state = 0
	return nil
}

func TestAgyStopHeldRestoresStrictCompute(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddHost(ctx, box.Host{Name: "one", SSH: "user@one", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	hold := storetest.BeginAgyCutover(t, st)
	snapshot, err := st.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	evidence, _ := storetest.AgyEvidence(ctx, snapshot)
	if problems, err := st.RecordAgyEvidence(ctx, hold.ID, snapshot.Revision, evidence, time.Now()); err != nil || len(problems) != 0 {
		t.Fatal(problems, err)
	}
	live := storetest.Activate(t, st, contract.ProviderAgy, "fixture")
	if err := st.SetEngineHost(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	if err := st.HoldAgyOnEngineHost(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.ResetEngineHosts(ctx); err != nil {
		t.Fatal(err)
	}
	probe := &inventoryRunner{machine: strings.Repeat("a", 32), cutover: hold.ID, state: 32, native: true}
	h, err := podman.New("user@one", t.TempDir(), "one", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	h.SetAgyAdmission(func(ctx context.Context, mutate bool) (box.AgyAdmission, func(), error) {
		return st.AgyAdmission(ctx, "one", mutate)
	})
	proof := providerReproof{snapshot: st.AgyReproof, boot: (&providerhost.Supervisor{}).AgyProof}
	h.SetProviderProof(proof.begin)
	b := &Boxes{Store: st, hosts: map[contract.HostName]*podman.Host{"one": h}, machineIDFile: filepath.Join(t.TempDir(), "machine-id")}
	if err := os.WriteFile(b.machineIDFile, []byte(probe.machine), 0600); err != nil {
		t.Fatal(err)
	}
	f := box.Forward{Box: "pig", HostPath: filepath.Join(t.TempDir(), "pig", box.EngineSocket), EnginePath: filepath.Join(t.TempDir(), "engine.sock")}
	if b.identify(ctx, "one") == nil || h.AddForward(ctx, f) == nil || probe.machineReads != 0 || probe.inventoryReads < 2 {
		t.Fatal("unproved surviving runtime did not block identification and box forwards")
	}
	before := probe.inventoryReads
	actions := engine.New(st, nil, nil, time.Now).ConfigureAccounts(nil, nil)
	actions.SetProviderRuntimes(&strandedRuntime{live: live, probe: probe}, contract.HarnessPig)
	req := contract.AgyStopHeldRequest{Confirm: true, Account: live.Account, Generation: live.Generation}
	if out, p := actions.AgyStopHeld(ctx, contract.Principal{Kind: contract.PrincipalOwner}, req); p != nil || !out.Stopped || probe.inventoryReads != before {
		t.Fatal(out, p)
	}
	if err := b.identify(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if err := h.AddForward(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got, _, err := st.AgyAdmission(ctx, "one", false); err != nil || !got.Engine || probe.inventoryReads < before+2 {
		t.Fatal("strict host recovery failed", err)
	}
}

func TestRestoreAgyNeverHoldsAfterRestart(t *testing.T) {
	for _, fault := range []string{"same", "lost", "held"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			if err := st.AddHost(ctx, box.Host{Name: "one", SSH: "user@one", State: box.HostReady}); err != nil {
				t.Fatal(err)
			}
			a := storetest.ActivateIsolatedAgy(t, st, "fixture")
			if fault == "held" {
				if _, err := st.HoldActivation(ctx, a, "held", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			before, err := st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			called := false
			err = restoreAgy(ctx, st, func(_ context.Context, got private.Activation) error {
				called = true
				if got != a {
					t.Fatal("wrong generation")
				}
				if fault == "lost" {
					return providerhost.ErrRuntimeLost
				}
				return nil
			})
			if err != nil || called != (fault != "held") {
				t.Fatal(called, err)
			}
			after, err := st.ProviderActivations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row := after.Providers[contract.ProviderAgy]
			// A failed reproof keeps serving: a deploy alone must not hold Antigravity.
			if row.Live != a || after.AgyServing != (fault != "held") || before.Revision != after.Revision {
				t.Fatal("unexpected activation change", row.State)
			}
		})
	}
}
