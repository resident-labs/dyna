package runtime

import (
	"errors"
	"os"
	"testing"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/engine/lifecycle"
)

func TestRetainedBoxCannotBeTouchedEvenWithAStaleCleanupDebt(t *testing.T) {
	f := newRestartFixture(t)
	ctx := t.Context()
	old, err := f.st.Box(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO retained_boxes(host,registration,box,room,session,slice,replacement,retired_at) SELECT host,id,'b','r','s','','new',1 FROM host_registrations WHERE host='old'`)
	if rows, err := f.st.LifecycleBoxes(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("retained box selected: %v %v", rows, err)
	}
	if ok, err := f.st.CanRestartSession(ctx, old); ok || err != nil {
		t.Fatalf("restart %v: %v", ok, err)
	}
	if _, err := f.runtime.RemoveLeftoverBox(ctx, "old", "b", ""); !errors.Is(err, box.ErrRetained) {
		t.Fatalf("debt removal: %v", err)
	}
	spec := lifecycle.BoxSpec{Host: old.Host, Box: old.ID}
	_, create := f.runtime.Create(ctx, spec)
	for _, err := range []error{create, f.runtime.Recreate(ctx, spec, "image"), f.runtime.Start(ctx, old.ID), f.runtime.Remove(ctx, old.ID), f.runtime.DiscardHostBox(ctx, old)} {
		if !errors.Is(err, box.ErrRetained) {
			t.Errorf("expected retention refusal, got %v", err)
		}
	}
	if _, err := os.Stat(f.log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("host touched: %v", err)
	}
}
