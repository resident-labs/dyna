package vibe

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness/acp"
)

// Vibe 3.2.0's vibe/acp/exceptions.py maps turn failures onto these ACP
// codes. Messages, data and provider bodies may contain credentials, URLs,
// prompt text or account identifiers. Only emit our own fixed descriptions
// and recognized codes.
func promptFailure(rpc *acp.Error, now time.Time) (string, int64) {
	var seconds int64
	var reason string
	switch rpc.Code {
	case -32000:
		reason = "authentication required"
	case -32601:
		reason = "prompt method unavailable"
	case -32602:
		reason = "invalid prompt parameters or session"
	case -32603:
		// The CLI folds transport failures into InternalError and drops the
		// structured cause. Match only known transport and SDK signatures.
		switch {
		// httpcore2 uses this EOF for both CONNECT and the tunneled request.
		case rpc.Message == "Server disconnected without sending a response.":
			reason = "connection closed before response headers"
		case rpc.Message == "403 Forbidden":
			reason = "access forbidden (HTTP 403)"
		case rpc.Message == "502 Bad Gateway":
			reason = "bad gateway (HTTP 502)"
		case strings.Contains(rpc.Message, "CERTIFICATE_VERIFY_FAILED"):
			reason = "TLS certificate verification failed"
		case strings.HasPrefix(rpc.Message, "Timed out connecting to the model provider"), strings.HasPrefix(rpc.Message, "Timed out waiting for the model"), strings.HasPrefix(rpc.Message, "The model request timed out"):
			reason = "model request timed out"
		case strings.HasPrefix(rpc.Message, "All connection attempts failed"), strings.HasPrefix(rpc.Message, "[Errno 111] Connection refused"):
			reason = "connection failed"
		default:
			reason = "internal or provider error"
		}
	case -31001:
		var data struct{ Reason, ResetAt string }
		if json.Unmarshal(rpc.Data, &data) == nil && data.Reason == "usage_limit" {
			reason = "usage allowance exhausted"
			// The same code covers rate limits and billing refusals. Only
			// the structured allowance reset comes from account.budget.
			if reset, err := time.Parse(time.RFC3339, data.ResetAt); err == nil {
				if d := reset.Sub(now); d > 0 && d <= contract.MaxModelQuotaResetSeconds*time.Second {
					seconds = int64((d + time.Second - 1) / time.Second)
				}
			}
		} else {
			reason = "rate limit reached"
		}
	case -31002:
		// _completion.py uses model_unauthorized for both 401 and 403.
		switch {
		case strings.HasPrefix(rpc.Message, "Invalid API key."), strings.HasPrefix(rpc.Message, "Invalid API key (from "):
			reason = "credential rejected"
		case strings.HasPrefix(rpc.Message, "The model provider refused this request"):
			reason = "provider access denied (HTTP 403)"
			// Match only on the provider explanation, not the word "model" in
			// Vibe's own prefix. The explanation itself is never returned.
			_, detail, _ := strings.Cut(rpc.Message, ": ")
			detail = strings.ToLower(detail)
			if strings.Contains(detail, "subscription") {
				reason = "subscription does not allow this request (HTTP 403)"
				if strings.Contains(detail, "model") {
					reason = "selected model is unavailable on this subscription (HTTP 403)"
				}
			}
		default:
			reason = "model or credential configuration rejected"
		}
	case -31003:
		reason = "response limit reached"
	case -31004:
		reason = "context too long"
	case -31005:
		reason = "model declined the request"
	case -31006:
		reason = "compaction failed"
	case -31007:
		reason = "invalid image attachment"
	case -31008:
		reason = "images not supported by the selected model"
	default:
		return "Vibe prompt failed (unrecognized ACP error)", 0
	}
	return fmt.Sprintf("Vibe prompt failed (ACP %d): %s", rpc.Code, reason), seconds
}
