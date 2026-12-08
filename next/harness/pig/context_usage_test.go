package pig

import (
	"testing"

	"github.com/MichaelKinsy/PiG/coding"
)

func TestFormatContextUsage(t *testing.T) {
	if got := formatContextUsage(nil, 150000); got != "" {
		t.Fatalf("nil usage: got %q", got)
	}
	low := 14000 // < 10% of 150k
	if got := formatContextUsage(&coding.SessionContextUsage{Tokens: &low, ContextWindow: 200000}, 150000); got != "" {
		t.Fatalf("under 10%%: got %q", got)
	}
	n := 67500 // 45% of 150k -> rounds to 40%; 33% of 200k -> rounds to 30%
	if got := formatContextUsage(&coding.SessionContextUsage{Tokens: &n, ContextWindow: 200000}, 150000); got != "Context: 40% of 150k before compaction." {
		t.Fatalf("with compact trigger: got %q", got)
	}
	if got := formatContextUsage(&coding.SessionContextUsage{Tokens: &n, ContextWindow: 200000}, 0); got != "Context: 30% of 200k." {
		t.Fatalf("with context window: got %q", got)
	}
}
