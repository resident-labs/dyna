package runtime

import (
	"context"
	"fmt"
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
}

func (r *inventoryRunner) Run(_ context.Context, in []byte, args ...string) ([]byte, error) {
	cmd := args[len(args)-1]
	if !strings.Contains(cmd, "dyna-agy-inventory") || !strings.Contains(cmd, r.cutover) {
		return nil, fmt.Errorf("unexpected command")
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

func TestVerifyAgyRetirementIncludesRemovedHosts(t *testing.T) {
	ctx := t.Context()
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := &Boxes{Store: s, hosts: map[contract.HostName]*podman.Host{}}
	if _, err := b.Verify(ctx, "not-held"); err == nil {
		t.Fatal("verified without a hold")
	}
	for _, name := range []contract.HostName{"a", "b"} {
		if err := s.AddHost(ctx, box.Host{Name: name, State: box.HostReady}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordEvent(ctx, contract.Event{ID: contract.EventID(name), Body: contract.BoxChanged{Box: "box_1", Host: name, To: contract.BoxReady}}); err != nil {
			t.Fatal(err)
		}
	}
	hold, err := s.BeginAgyCutover(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Verify(ctx, "different"); err == nil {
		t.Fatal("verified a different cutover")
	}
	probe := &inventoryRunner{cutover: hold.ID}
	h, err := podman.New("host", t.TempDir(), "host", probe, "/data")
	if err != nil {
		t.Fatal(err)
	}
	b.hosts["a"], b.hosts["b"] = h, h
	if err := s.RemoveHost(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	got, err := b.Verify(ctx, hold.ID)
	if err != nil || len(got) != 2 || got[0].Host != "a" || !got[0].Verified || got[1].Host != "b" || got[1].Verified || !strings.HasSuffix(probe.seen, "\nbox_1\n") {
		t.Fatal(got, err, probe.seen)
	}
	probe.state = 35
	got, err = b.Verify(ctx, hold.ID)
	if err != nil || len(got) != 2 || got[0].Verified || strings.Contains(got[0].Detail, "PRIVATE") || !strings.Contains(got[0].Detail, "legacy agy state") {
		t.Fatal(got, err)
	}
}
