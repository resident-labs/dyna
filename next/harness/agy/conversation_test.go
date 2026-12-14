package agy

import (
	"context"
	"strings"
	"testing"

	"github.com/resident-labs/dyna/contract"
)

// Each bound generation is a fresh agy session and mirror that starts from the binding's recovery, once; the same generation again, in
// this process or after a restart, is that session.
func TestBindOpensAFreshSessionPerGeneration(t *testing.T) {
	h, r, c := open(t, nil, nil)
	ctx := context.Background()
	start(t, h, "t1", input(1, "PRIVATE_ONE"))
	first := h.SessionFile()
	if err := h.Bind(ctx, contract.ConversationStart{Generation: "g1", Recovery: "RECOVERY_ONE", Summary: "SUMMARY_ONE"}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.calls(t, "session/new")); n != 2 || h.SessionFile() == first || h.Generation() != "g1" {
		t.Fatalf("sessions %d, mirror %s, generation %q", n, h.SessionFile(), h.Generation())
	}
	if ok, _ := h.Delivered(ctx, 1); ok {
		t.Fatal("the new conversation counts what the earlier one took")
	}
	start(t, h, "t2", input(2, "after"))
	if got := lastPrompt(t, r); !strings.Contains(got, "RECOVERY_ONE\n\nSUMMARY_ONE\n\nUser message:\nafter") {
		t.Fatalf("prompt = %s", got)
	}
	if err := h.Bind(ctx, contract.ConversationStart{Generation: "g1", Recovery: "RECOVERY_ONE"}); err != nil {
		t.Fatal(err)
	}
	start(t, h, "t3", input(3, "again"))
	if n := len(r.calls(t, "session/new")); n != 2 || strings.Contains(lastPrompt(t, r), "RECOVERY_ONE") {
		t.Fatalf("sessions %d, prompt = %s", n, lastPrompt(t, r))
	}
	h.Close()
	c.New = false
	h2, err := Open(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if err := h2.Bind(ctx, contract.ConversationStart{Generation: "g1", Recovery: "RECOVERY_ONE"}); err != nil {
		t.Fatal(err)
	}
	if n := len(r.calls(t, "session/new")); n != 2 || h2.Generation() != "g1" {
		t.Fatalf("a restart in the same generation opened session %d", n)
	}
	// A new generation with nothing to carry is still a fresh session of its own.
	if err := h2.Bind(ctx, contract.ConversationStart{Generation: "g2"}); err != nil {
		t.Fatal(err)
	}
	meta, _ := readMeta(c.SessionDir)
	if n := len(r.calls(t, "session/new")); n != 3 || meta.Gen != "g2" || meta.Status != handoffAccepted || len(meta.Sections) != 0 || meta.Runtime != "" {
		t.Fatalf("sessions %d, meta %+v", n, meta)
	}
}
