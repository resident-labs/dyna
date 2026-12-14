package agy

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// A retry hint is not evidence of exhaustion. Recognize only the two complete
// upstream error forms seen in a native error step. Unknown details, multiple
// reasons, additional errors and arbitrary message text fail closed. Neither
// form proves that any other model on the account has run out.
var (
	quotaMap = regexp.MustCompile(`^(?:Agent error:\n)?Error 429, Message: (?:out|You have exhausted your capacity on this model\.) \[reason:QUOTA_EXHAUSTED (quotaResetDelay|quotaResetTimeStamp):([^\s\]]+) *\], Status: RESOURCE_EXHAUSTED$`)
	quotaKey = regexp.MustCompile(`"([a-zA-Z]+)"\s*:`)
)

func modelQuotaUntil(text string, now time.Time) int64 {
	text = strings.TrimSpace(text)
	var key, value string
	if m := quotaMap.FindStringSubmatch(text); m != nil {
		key, value = m[1], m[2]
	} else {
		// This narrow shape has no repeated keys, escapes or free-form values.
		// encoding/json alone would merge duplicate fields and fold their case.
		if strings.Contains(text, `\`) {
			return 0
		}
		var envelope struct {
			Error struct {
				Code    int    `json:"code"`
				Status  string `json:"status"`
				Details []struct {
					Reason   string            `json:"reason"`
					Metadata map[string]string `json:"metadata"`
				} `json:"details"`
			} `json:"error"`
		}
		d := json.NewDecoder(strings.NewReader(text))
		d.DisallowUnknownFields()
		if !json.Valid([]byte(text)) || d.Decode(&envelope) != nil {
			return 0
		}
		e := envelope.Error
		if e.Code != 429 || e.Status != "RESOURCE_EXHAUSTED" || len(e.Details) != 1 || e.Details[0].Reason != "QUOTA_EXHAUSTED" || len(e.Details[0].Metadata) != 1 {
			return 0
		}
		keys := quotaKey.FindAllStringSubmatch(text, -1)
		if len(keys) != 7 {
			return 0
		}
		for k, v := range e.Details[0].Metadata {
			key, value = k, v
		}
		want := map[string]bool{"error": true, "code": true, "status": true, "details": true, "reason": true, "metadata": true, key: true}
		for _, field := range keys {
			if !want[field[1]] {
				return 0
			}
			delete(want, field[1])
		}
	}
	var until time.Time
	switch key {
	case "quotaResetDelay":
		delay, err := time.ParseDuration(value)
		if err != nil {
			return 0
		}
		until = now.Add(delay)
	case "quotaResetTimeStamp":
		at, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return 0
		}
		until = at
	default:
		return 0
	}
	if !until.After(now) || until.Sub(now) > contract.MaxModelQuotaResetSeconds*time.Second {
		return 0
	}
	return until.UnixMilli()
}
