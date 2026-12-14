package agy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
)

func TestModelQuotaEvidence(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const body = `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"reason":"QUOTA_EXHAUSTED","metadata":{"quotaResetDelay":"4m42s"}}]}}`
	const mapped = "Agent error:\nError 429, Message: out [reason:QUOTA_EXHAUSTED quotaResetDelay:4m42s ], Status: RESOURCE_EXHAUSTED"
	for _, input := range []string{body, mapped, strings.Replace(body, `"quotaResetDelay":"4m42s"`, `"quotaResetTimeStamp":"2026-01-02T03:08:47Z"`, 1)} {
		if got := modelQuotaUntil(input, now); got != now.Add(282*time.Second).UnixMilli() {
			t.Errorf("%q: %d", input, got)
		}
	}
	for _, input := range []string{
		"", "refusal", "QUOTA_EXHAUSTED",
		"Error 429, Message: quotaResetDelay:4m42s, Status: RESOURCE_EXHAUSTED",
		"chat: " + mapped,
		mapped + "\nError 403, Message: restricted, Status: PERMISSION_DENIED",
		body + body,
		strings.Replace(body, "429", "403", 1),
		strings.Replace(body, "429", `403,"code":429`, 1),
		strings.Replace(body, "RESOURCE_EXHAUSTED", "PERMISSION_DENIED", 1),
		strings.Replace(body, "QUOTA_EXHAUSTED", "RATE_LIMIT_EXCEEDED", 1),
		strings.Replace(body, `"reason"`, `"reason":"VALIDATION_REQUIRED","reason"`, 1),
		strings.Replace(body, `"status"`, `"message":"TOS_VIOLATION","status"`, 1),
		strings.Replace(mapped, "out", "verify your account", 1),
		strings.Replace(mapped, "4m42s", "0s", 1),
		strings.Replace(mapped, "4m42s", "9999h", 1),
		strings.Replace(body, "4m42s", "unknown", 1),
		strings.Replace(body, "quotaResetDelay", "retryDelay", 1),
	} {
		if got := modelQuotaUntil(input, now); got != 0 {
			t.Errorf("accepted %q", input)
		}
	}
}

func TestQuotaOnlyFromNativeErrorStep(t *testing.T) {
	h, _, _ := open(t, nil, nil)
	for i, inputText := range []string{"quota", "quota-chat", "quota-mixed", "quota-confirmed"} {
		before := time.Now()
		res, err := h.Start(context.Background(), contract.TurnID(inputText), []contract.TurnInput{input(int64(i+1), inputText)}, func() {})
		if err != nil {
			t.Fatal(err)
		}
		if inputText == "quota-confirmed" {
			if res.AgyModelQuotaUntil < before.Add(282*time.Second).UnixMilli() || res.AgyModelQuotaUntil > time.Now().Add(282*time.Second).UnixMilli() || res.ModelRetryAfterSeconds != 282 {
				t.Fatalf("missing reset: %+v", res)
			}
		} else if res.AgyModelQuotaUntil != 0 {
			t.Fatalf("%s: %+v", inputText, res)
		}
	}
}
