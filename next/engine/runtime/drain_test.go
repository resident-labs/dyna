package runtime

import (
	"testing"
	"time"
)

func TestDrainDeadline(t *testing.T) {
	done := make(chan struct{})
	deadline := make(chan time.Time, 1)
	deadline <- time.Time{}
	if waitForDrain(done, deadline) {
		t.Fatal("deadline reported as delivery")
	}
	close(done)
	if !waitForDrain(done, deadline) {
		t.Fatal("delivery reported as timeout")
	}
}
