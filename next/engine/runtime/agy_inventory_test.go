package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/podman"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

type inventoryRunner struct {
	cutover string
	seen    string
	state   int
	during  func()
}

func (r *inventoryRunner) Run(_ context.Context, in []byte, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	if slices.Contains(args, "-O") {
		return nil, nil
	}
	if strings.Contains(cmd, "/etc/machine-id") {
		return []byte("0123456789abcdef0123456789abcdefDYNA-END 00000000000000000032 000\n"), nil
	}
	if !strings.Contains(cmd, "dyna-agy-inventory") || !strings.Contains(cmd, r.cutover) {
		return nil, fmt.Errorf("unexpected command")
	}
	if r.during != nil {
		r.during()
	}
	r.seen = string(in)
	body := "complete " + r.cutover + "\n"
	if strings.HasSuffix(r.seen, "\nbox_1\n") {
		body = "history box_1 12\n" + body
	}
	if r.state != 0 {
		body = "PRIVATE SENTINEL"
	}
	return []byte(fmt.Sprintf("%sDYNA-END %020d %03d\n", body, len(body), r.state)), nil
}

// The inspection covers every open registration of the snapshot it is given, before the cutover begins and for the held
// cutover after, with the box history each host had; a finding is reported by its reason, never by what the host printed.
func TestVerifyAgyRetirementCoversEveryOpenRegistration(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &Boxes{Store: s, hosts: map[contract.HostName]*podman.Host{}}
	for _, name := range []contract.HostName{"a", "b"} {
		if err := s.AddHost(ctx, box.Host{Name: name, SSH: "ssh://" + string(name), State: box.HostReady, EngineHost: new(bool)}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordEvent(ctx, contract.Event{ID: contract.EventID(name), Body: contract.BoxChanged{Box: "box_1", Host: name, To: contract.BoxReady}}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := s.HostRegistrations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(ctx, "not-held", snapshot); err == nil {
		t.Fatal("verified without a hold")
	}
	probe := &inventoryRunner{}
	for _, r := range snapshot.Open() {
		h, err := podman.New(r.SSH, t.TempDir(), string(r.Host), probe, "/data")
		if err != nil {
			t.Fatal(err)
		}
		// Have the scripted master ready before read-only preflight.
		if _, err := h.MachineID(ctx); err != nil {
			t.Fatal(err)
		}
		b.hosts[r.Host] = h
	}
	inspect := func(ctx context.Context, snapshot store.HostRegistrationSnapshot) ([]store.AgyHostEvidence, error) {
		return b.Verify(ctx, "", snapshot)
	}
	refuse := func() {
		t.Helper()
		if _, err := s.PlanAgyCutover(ctx, inspect); err == nil {
			t.Fatal("began cutover with an unverified registration")
		}
		if _, begun, err := s.AgyCutover(ctx); err != nil || begun {
			t.Fatal("preflight changed dispatch", err)
		}
	}
	a := b.hosts["a"]
	b.hosts["a"] = b.hosts["b"]
	refuse() // stale cached route
	b.hosts["a"] = a
	calls := 0
	probe.during = func() {
		calls++
		if calls == 2 {
			delete(b.hosts, "a")
		}
	}
	refuse() // The first driver left while inspecting the second.
	probe.during = nil
	b.hosts["a"] = a
	probe.state = 35
	refuse() // retained state
	probe.state = 0
	plan, err := s.PlanAgyCutover(ctx, inspect)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := s.BeginAgyCutover(ctx, plan, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(ctx, "", snapshot); err == nil {
		t.Fatal("inspected as before the cutover once it began")
	}
	if _, err := b.Verify(ctx, "different", snapshot); err == nil {
		t.Fatal("verified a different cutover")
	}
	probe.cutover = hold.ID
	probe.during = func() {
		if err := s.RemoveHost(ctx, "a"); err == nil {
			t.Fatal("removed host during inspection")
		}
	}
	got, err := b.Verify(ctx, hold.ID, snapshot)
	if err != nil || len(got) != 2 || got[0].Host != "a" || got[0].Registration != 1 || !got[0].Verified || !got[1].Verified || !strings.HasSuffix(probe.seen, "\nbox_1\n") {
		t.Fatal(got, err, probe.seen)
	}
	probe.state = 35
	got, err = b.Verify(ctx, hold.ID, snapshot)
	if err != nil || len(got) != 2 || got[0].Verified || strings.Contains(got[0].Detail, "PRIVATE") || !strings.Contains(got[0].Detail, "legacy agy state") || got[1].Verified {
		t.Fatal(got, err)
	}
}
