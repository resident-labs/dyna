package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/box/provider"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/store"
)

func TestReproofIsScopedToOneInventory(t *testing.T) {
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
