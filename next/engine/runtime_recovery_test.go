package engine

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/engine/providerhost"
)

func TestRuntimeReconnectPacesTransientFailuresOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var retry runtimeLinkRetry
		for _, ms := range []time.Duration{250, 500, 1000, 2000, 4000, 8000, 16000, 30000, 30000} {
			delay := ms * time.Millisecond
			start := time.Now()
			if !retry.wait(t.Context(), providerhost.ErrDisconnected) || time.Since(start) != delay {
				t.Fatalf("reconnect delay %v, want %v", time.Since(start), delay)
			}
		}
		start := time.Now()
		if retry.wait(t.Context(), providerhost.ErrRuntimeLost) || time.Since(start) != 0 {
			t.Fatal("attempted to reconnect to a known-dead runtime")
		}
	})
}
