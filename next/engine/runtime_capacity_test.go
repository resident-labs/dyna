package engine

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestRuntimeCapacityRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var retry runtimeCapacityRetry
		for _, seconds := range []time.Duration{1, 2, 4, 8, 15, 15} {
			start := time.Now()
			if !retry.wait(t.Context()) {
				t.Fatal("unexpected cancellation")
			}
			if elapsed, limit := time.Since(start), seconds*time.Second; elapsed < 3*limit/4 || elapsed > limit {
				t.Fatalf("waited %v with a %v limit", elapsed, limit)
			}
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if retry.wait(ctx) || time.Since(start) != time.Millisecond {
			t.Fatal("cancellation did not interrupt retry")
		}
	})
}
