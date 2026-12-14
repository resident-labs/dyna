package podman

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/box"
)

type reproofRunner struct{ t *testing.T }

func (r reproofRunner) Run(ctx context.Context, in []byte, args ...string) ([]byte, error) {
	for _, arg := range args {
		if strings.Contains(arg, "NEVER_READ_THIS_PATH") || arg == "-M" || arg == "forward" {
			r.t.Fatalf("unsafe route or launch spec leak")
		}
	}
	if !slices.Contains(args, "ProxyCommand=false") {
		r.t.Fatal("inventory allowed direct fallback")
	}
	out, err := (nativeShellRunner{}).Run(ctx, in, args...)
	if strings.Contains(string(out), "NEVER_READ_THIS_PATH") {
		r.t.Fatal("private metadata on the wire")
	}
	return out, err
}

func TestProviderReproofOnlyForOneLiveEngineRegistration(t *testing.T) {
	spec, root := providerFixture(t)
	ctx := t.Context()
	anchor, err := CaptureProvider(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+"/podman", root+"/local-metadata"); err != nil {
		t.Fatal(err)
	}
	write(t, root+"/podman", `#!/bin/bash
set -eu
case "$1 $2" in
 'info --format') if [[ $3 == '{{.Store.VolumePath}}' ]]; then echo "$PROOF_ROOT/volumes"; else exec "$PROOF_ROOT/local-metadata" "$@"; fi;;
 'container inspect')
  if [[ $4 == *'dyna.provider.activation'* ]]; then exec "$PROOF_ROOT/local-metadata" "$@"; fi
  if [[ $4 == *'printf '* ]]; then printf '%s\0' "$PROOF_ROOT/agy/tokens/NEVER_READ_THIS_PATH"; else echo '{}'; fi;;
 'ps -aq')
  if [[ $SCENARIO != missing ]]; then echo "$PROOF_ID";fi
  if [[ $SCENARIO == duplicate ]]; then echo "$PROOF_ID";fi
  if [[ $SCENARIO == foreign ]]; then printf '%064d\n' 99;fi;;
 'volume ls'|'pod ps') ;;
 *) exit 99;;
esac`, 0700)
	t.Setenv("SCENARIO", "clean")
	h, err := New("user@host", t.TempDir(), "host", reproofRunner{t}, root)
	if err != nil {
		t.Fatal(err)
	}
	write(t, h.socket, "master", 0600)
	h.restored = true
	a := box.AgyAdmission{Registration: 1, Engine: true, Destination: h.destination, Cutover: "verified"}
	h.SetAgyAdmission(func(context.Context, bool) (box.AgyAdmission, func(), error) { return a, func() {}, nil })
	if err := h.ProvePlacement(ctx, a); !errors.Is(err, errUnproven) {
		t.Fatalf("missing callback: %v", err)
	}
	h.SetProviderProof(func(context.Context, box.AgyAdmission) (ProviderProof, func() error, error) {
		return ProviderProof{}, nil, nil
	})
	if err := h.ProvePlacement(ctx, a); !errors.Is(err, errProviderProof) {
		t.Fatalf("no registration recheck: %v", err)
	}
	var reads, checks int
	var stale bool
	h.SetProviderProof(func(_ context.Context, got box.AgyAdmission) (ProviderProof, func() error, error) {
		reads++
		if got.Registration != 1 || got.Cutover != "verified" || !got.Engine {
			t.Fatal("unrelated host got a witness")
		}
		return anchor, func() error {
			checks++
			if stale {
				return errProviderProof
			}
			return nil
		}, nil
	})
	if _, err := h.InspectAgy(ctx, h.destination, "", false); err == nil || reads != 0 {
		t.Fatal("preview applied the exception")
	}
	if _, err := h.InspectAgy(ctx, h.destination, "held", false); err == nil || reads != 0 {
		t.Fatal("post-drain applied the exception")
	}
	for range 2 {
		if err := h.ProvePlacement(ctx, a); err != nil {
			t.Fatal(err)
		}
		if h.AgyProven(a) {
			t.Fatal("reused an engine proof as placement authority")
		}
	}
	if reads != 2 || checks != 2 {
		t.Fatalf("cached proof: %d / %d", reads, checks)
	}
	stale = true
	if _, err := h.BoxEpoch(ctx, "box_1"); !errors.Is(err, errProviderProof) || checks != 3 || h.agyProof.Load() != nil {
		t.Fatalf("stale witness reached box use: %v", err)
	}
	stale = false
	for _, scenario := range []string{"missing", "duplicate", "foreign"} {
		t.Setenv("SCENARIO", scenario)
		if err := h.ProvePlacement(ctx, a); err == nil || h.agyProof.Load() != nil {
			t.Fatalf("accepted %s", scenario)
		}
	}
	t.Setenv("SCENARIO", "clean")
	t.Setenv("PROCESSES", "bad")
	if err := h.ProvePlacement(ctx, a); err == nil {
		t.Fatal("accepted an unrelated process")
	}
	t.Setenv("PROCESSES", "tree")
	write(t, root+"/proc/sys/kernel/random/boot_id", "12345678-abcd-0000-0000-000000000000\n", 0600)
	if err := h.ProvePlacement(ctx, a); err == nil {
		t.Fatal("accepted another kernel")
	}
	a.Engine = false
	before := reads
	if err := h.ProvePlacement(ctx, a); err == nil || reads != before {
		t.Fatal("non-engine registration got a supervisor exemption")
	}
}
