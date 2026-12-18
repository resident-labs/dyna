package agylogin

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

const sampleUsageJSON = `{
  "conversation_id": "",
  "status": "SUCCESS",
  "response": "",
  "command": {
    "name": "usage",
    "data": {
      "groups": [
        {
          "name": "Gemini Models",
          "buckets": [
            {
              "id": "gemini-weekly",
              "name": "Weekly Limit Remaining",
              "window": "weekly",
              "remaining_fraction": 0.4327886402606964,
              "reset_time": "2026-12-08T06:54:52Z"
            },
            {
              "id": "gemini-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 0,
              "reset_time": "2026-12-02T20:37:12Z"
            }
          ]
        },
        {
          "name": "Claude and GPT models",
          "buckets": [
            {
              "id": "3p-5h",
              "name": "Five Hour Limit Remaining",
              "window": "5h",
              "remaining_fraction": 1,
              "reset_time": "1970-01-01T00:00:00Z"
            }
          ]
        }
      ]
    }
  }
}`

func setupUsageRig(t *testing.T, script string, writeToken bool) (*Logins, box.Layout, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	layout := box.Layout{HostData: dir}
	if err := os.MkdirAll(filepath.Dir(layout.HostAgyBinary()), 0o700); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		if err := os.WriteFile(layout.HostAgyBinary(), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if writeToken {
		if err := os.MkdirAll(layout.HostAgyTokens(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(layout.HostAgyToken("agy_test"), []byte("opaque-instance-token"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	logins := New(Config{Layout: layout, Now: func() time.Time { return now }})
	return logins, layout, &now
}

func TestReadUsageRunsAgyInPrivateHomeWithOpaqueTokenCopy(t *testing.T) {
	script := `
[ "$1 $2" = "usage --json" ] || exit 11
[ -z "${GEMINI_HOME:-}" ] || exit 12
[ "${AGY_ACP_FORCE_FILE_STORAGE:-}" = "1" ] || exit 13
[ "${AGY_CLI_DISABLE_AUTO_UPDATE:-}" = "true" ] || exit 14
[ -n "${SSH_CONNECTION:-}" ] || exit 15
[ "${USERPROFILE:-}" = "$HOME" ] || exit 16
TOKEN="$HOME/.gemini/antigravity-cli/antigravity-oauth-token"
[ "$(cat "$TOKEN")" = "opaque-instance-token" ] || exit 17
PERM=$(stat -c '%a' "$TOKEN")
[ "$PERM" = "600" ] || exit 18
cat <<'EOF'
` + sampleUsageJSON + `
EOF
`
	logins, layout, now := setupUsageRig(t, script, true)
	usage, ok, fresh := logins.ReadUsage(context.Background(), "agy_test")
	if !ok || !fresh || usage.Cause != contract.UsageOK {
		t.Fatalf("ReadUsage = (%+v, ok=%v, fresh=%v)", usage, ok, fresh)
	}
	if len(usage.Windows) != 3 {
		t.Fatalf("windows = %+v, want 3", usage.Windows)
	}
	if usage.Windows[0].Name != "gemini-weekly" || usage.Windows[0].Kind != contract.UsageWindowWeekly || usage.Windows[0].Model != "" || math.Abs(usage.Windows[0].UsedPercent-56.7211) > 0.01 {
		t.Fatalf("window[0] = %+v", usage.Windows[0])
	}
	if usage.Windows[1].Name != "gemini-5h" || usage.Windows[1].Kind != contract.UsageWindowFiveHour || usage.Windows[1].Model != "" || usage.Windows[1].UsedPercent != 100 {
		t.Fatalf("window[1] = %+v", usage.Windows[1])
	}
	if usage.Windows[2].Name != "3p-5h" || usage.Windows[2].Model != "Claude and GPT models" || usage.Windows[2].UsedPercent != 0 || !usage.Windows[2].ResetsAt.IsZero() {
		t.Fatalf("window[2] = %+v (expected 3P model and zero reset for 1970-01-01)", usage.Windows[2])
	}
	// Scratch home must be deleted after the read.
	if left, _ := filepath.Glob(layout.HostAgyUsagePattern()); len(left) != 0 {
		t.Fatalf("leftover usage scratch dirs: %v", left)
	}
	// Cached within 5 minutes: removing the binary still serves the cached reading with fresh=false.
	if err := os.Remove(layout.HostAgyBinary()); err != nil {
		t.Fatal(err)
	}
	cached, ok, fresh := logins.ReadUsage(context.Background(), "agy_test")
	if !ok || fresh || len(cached.Windows) != 3 {
		t.Fatalf("expected cached reading with fresh=false, got (%+v, ok=%v, fresh=%v)", cached, ok, fresh)
	}
	// ClearUsageCache invalidates the cache immediately.
	logins.ClearUsageCache("agy_test")
	if _, ok, _ := logins.ReadUsage(context.Background(), "agy_test"); ok {
		t.Fatal("expected ok=false after ClearUsageCache with missing binary")
	}
	_ = now
}

func TestReadUsageSurvivesCallerCancellation(t *testing.T) {
	script := "sleep 0.1\ncat <<'EOF'\n" + sampleUsageJSON + "\nEOF\n"
	logins, _, _ := setupUsageRig(t, script, true)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	usage, ok, fresh := logins.ReadUsage(ctx, "agy_test")
	if !ok || !fresh || usage.Cause != contract.UsageOK || len(usage.Windows) != 3 {
		t.Fatalf("caller cancel poisoned probe: (%+v, ok=%v, fresh=%v)", usage, ok, fresh)
	}
}

func TestReadUsageHandlesErrorsAndUnsupportedCLI(t *testing.T) {
	t.Run("older CLI without usage subcommand", func(t *testing.T) {
		logins, _, _ := setupUsageRig(t, `echo 'Error: unexpected argument "usage".' >&2; exit 1`, true)
		if _, ok, _ := logins.ReadUsage(context.Background(), "agy_test"); ok {
			t.Fatal("expected ok=false for CLI without usage subcommand")
		}
	})
	t.Run("signed out CLI", func(t *testing.T) {
		logins, _, _ := setupUsageRig(t, `echo 'Error: Please sign in to view account usage.' >&2; exit 1`, true)
		usage, ok, _ := logins.ReadUsage(context.Background(), "agy_test")
		if !ok || usage.Cause != contract.UsageSignInExpired {
			t.Fatalf("got (%+v, %v), want sign_in_expired", usage, ok)
		}
	})
	t.Run("missing stored token", func(t *testing.T) {
		logins, _, _ := setupUsageRig(t, `exit 9`, false)
		usage, ok, _ := logins.ReadUsage(context.Background(), "agy_test")
		if !ok || usage.Cause != contract.UsageSignInExpired {
			t.Fatalf("got (%+v, %v), want sign_in_expired", usage, ok)
		}
	})
	t.Run("malformed JSON", func(t *testing.T) {
		logins, _, _ := setupUsageRig(t, `echo '{"status":"SUCCESS","command":{"name":"usage","data":{}}}'`, true)
		usage, ok, _ := logins.ReadUsage(context.Background(), "agy_test")
		if !ok || usage.Cause != contract.UsageUnreachable {
			t.Fatalf("got (%+v, %v), want unreachable", usage, ok)
		}
	})
}

func TestGeminiQuota(t *testing.T) {
	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	past := now.Add(-time.Minute)
	// Exhausted 3p-5h does not block Gemini headroom.
	if _, available := GeminiQuota([]contract.UsageWindow{
		{Name: "gemini-5h", UsedPercent: 40, ResetsAt: future},
		{Name: "3p-5h", UsedPercent: 100, ResetsAt: future},
	}, now); !available {
		t.Fatal("expected headroom when only 3p bucket is exhausted")
	}
	// Active exhausted gemini bucket means no headroom.
	if spent, available := GeminiQuota([]contract.UsageWindow{
		{Name: "gemini-5h", UsedPercent: 100, ResetsAt: future},
		{Name: "gemini-weekly", UsedPercent: 20, ResetsAt: future},
	}, now); !spent || available {
		t.Fatal("expected no headroom when gemini-5h is 100% with future reset")
	}
	for _, w := range []contract.UsageWindow{
		{Name: "3p-5h", UsedPercent: 100, ResetsAt: future},
		{Name: "gemini-model-only", UsedPercent: 100, ResetsAt: future},
		{Name: "gemini-weekly", UsedPercent: 100},
	} {
		if spent, available := GeminiQuota([]contract.UsageWindow{w}, now); spent || available {
			t.Errorf("ambiguous window: %+v", w)
		}
	}
	if spent, _ := GeminiQuota([]contract.UsageWindow{{Name: "gemini-5h", UsedPercent: 99.99, ResetsAt: future}}, now); spent {
		t.Error("rounded up")
	}
	// Neither elapsed time nor a different bucket proves this one recovered.
	if spent, available := GeminiQuota([]contract.UsageWindow{
		{Name: "gemini-5h", UsedPercent: 100, ResetsAt: past},
		{Name: "gemini-weekly", UsedPercent: 20, ResetsAt: future},
	}, now); spent || available {
		t.Fatal("counted elapsed exhaustion as current usage evidence")
	}
}

func TestReadUsageSinceRejectsProbeAlreadyInFlightAtDenial(t *testing.T) {
	// The dashboard starts the CLI before the denial and gets its answer after it.
	logins, layout, now := setupUsageRig(t, `touch "$0.finished"
cat <<'EOF'
`+sampleUsageJSON+`
EOF`, true)
	denied := now.Add(time.Second)
	logins.cfg.Now = func() time.Time {
		if _, err := os.Stat(layout.HostAgyBinary() + ".finished"); err == nil {
			return denied.Add(time.Second)
		}
		return *now
	}
	if _, ok, fresh := logins.ReadUsage(t.Context(), "agy_test"); !ok || !fresh {
		t.Fatal("missing dashboard reading")
	}
	if _, ok, fresh := logins.ReadUsageSince(t.Context(), "agy_test", denied); !ok || !fresh {
		t.Fatal("accepted a probe begun before the denial")
	}
	if _, ok, fresh := logins.ReadUsage(t.Context(), "agy_test"); !ok || fresh {
		t.Fatal("dashboard didn't reuse the newer reading")
	}
}
