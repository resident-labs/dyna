package vibe

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/harness/acp"
)

func TestPromptFailureOnlyReportsAllowlistedCategories(t *testing.T) {
	for _, tc := range []struct {
		code               int
		prefix, data, want string
	}{
		{-32000, "", "", "authentication required"},
		{-32601, "", "", "method unavailable"},
		{-32602, "Session not found: ", `{"session_id":"private"}`, "parameters or session"},
		{-32603, "[SSL: CERTIFICATE_VERIFY_FAILED] ", "", "TLS certificate verification failed"},
		{-32603, "Timed out waiting for the model to send its response ", "", "model request timed out"},
		{-32603, "All connection attempts failed ", "", "connection failed"},
		{-31002, "The model provider refused this request: ", "", "provider access denied"},
		{-31002, "The model provider refused this request: This model is unavailable on your subscription. ", "", "selected model is unavailable on this subscription (HTTP 403)"},
		{-31002, "The model provider refused this request: Subscription does not include this feature. ", "", "subscription does not allow this request"},
		{-32603, "", `{"reason":"usage_limit"}`, "internal or provider error"},
		{-31001, "", `{"reason":"usage_limit","resetAt":"private"}`, "usage allowance exhausted"},
		{-31001, "", `{"reason":"private"}`, "rate limit reached"},
		{-31002, "Invalid API key (from ", "", "credential rejected"},
		{-31002, "", "", "configuration rejected"},
		{-31003, "", "", "response limit reached"},
		{-31004, "", "", "context too long"},
		{-31005, "", `{"category":"private","explanation":"private"}`, "model declined"},
		{-31006, "", "", "compaction failed"},
		{-31007, "", "", "invalid image attachment"},
		{-31008, "", "", "images not supported"},
		{1234567, "", `{"message":"private"}`, "unrecognized ACP error"},
	} {
		got, _ := promptFailure(&acp.Error{Code: tc.code, Message: tc.prefix + "private", Data: json.RawMessage(tc.data)}, time.Now())
		if !strings.Contains(got, tc.want) || strings.Contains(got, "private") || strings.Contains(got, "1234567") {
			t.Errorf("code %d: %s", tc.code, got)
		}
	}
}

func TestPromptFailureTransport(t *testing.T) {
	for message, want := range map[string]string{
		"Server disconnected without sending a response.": "connection closed before response headers",
		"403 Forbidden":   "access forbidden (HTTP 403)",
		"502 Bad Gateway": "bad gateway (HTTP 502)",
		"Server disconnected without sending a response. private": "internal or provider error",
	} {
		if got, _ := promptFailure(&acp.Error{Code: -32603, Message: message}, time.Now()); got != "Vibe prompt failed (ACP -32603): "+want {
			t.Error(got)
		}
	}
}

func TestVibeQuotaRequiresFutureAllowanceReset(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	const budget = `{"reason":"usage_limit","resetAt":"2026-12-15T12:01:00.123456+00:00"}`
	for _, tc := range []struct {
		code    int
		data    string
		seconds int64
	}{
		{-31001, budget, 61},
		{-31002, budget, 0},
		{-31001, `{"resetAt":"2026-12-15T12:01:00Z"}`, 0},
		{-31001, `{"reason":"usage_limit"}`, 0},
		{-31001, `{"reason":"usage_limit","resetAt":"tomorrow"}`, 0},
		{-31001, `{"reason":"usage_limit","resetAt":"2026-12-15T12:00:00Z"}`, 0},
		{-31001, `{"reason":"usage_limit","resetAt":"2027-02-15T12:00:00Z"}`, 0},
	} {
		_, seconds := promptFailure(&acp.Error{Code: tc.code, Data: json.RawMessage(tc.data)}, now)
		if seconds != tc.seconds {
			t.Errorf("%+v: got %d", tc, seconds)
		}
	}
}
