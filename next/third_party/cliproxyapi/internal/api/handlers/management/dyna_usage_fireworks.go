package management

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const fireworksOrigin = "https://api.fireworks.ai"

var fireworksAccount = regexp.MustCompile(`^accounts/[A-Za-z0-9_-]+$`)

// A custom provider's name is owner-chosen. Only a key configured for the
// official inference endpoint can be sent to the Fireworks billing API.
func (h *Handler) fireworksSpend(ctx context.Context, auth *coreauth.Auth, now time.Time) *dynaMonthlySpend {
	key := dynaAPIKey(auth)
	if key == "" || auth.AuthKind() != coreauth.AuthKindAPIKey || auth.Attributes["base_url"] != fireworksOrigin+"/inference/v1" {
		return nil
	}
	get := func(path string, result any) bool {
		status, body, err := h.fetchDynaUsage(ctx, auth, http.MethodGet, fireworksOrigin+"/v1/"+path, dynaBearer(key), nil)
		return err == nil && status == http.StatusOK && json.Unmarshal(body, result) == nil
	}
	// A model path names the publisher, not the account paying for inference.
	var list struct {
		Accounts []struct {
			Name string `json:"name"`
		} `json:"accounts"`
		NextPageToken string `json:"nextPageToken"`
		TotalSize     int    `json:"totalSize"`
	}
	if !get("accounts?readMask=name&pageSize=2", &list) || len(list.Accounts) != 1 || list.TotalSize != 1 || list.NextPageToken != "" {
		return nil
	}
	account := list.Accounts[0].Name
	if !fireworksAccount.MatchString(account) {
		return nil
	}

	// Fireworks bills whole UTC days. The end date is exclusive.
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	query := url.Values{"startTime": {start.Format(time.RFC3339)}, "endTime": {end.Format(time.RFC3339)}}
	var summary struct {
		LineItems []struct {
			TotalCost struct {
				Currency string `json:"currencyCode"`
				Units    *int64 `json:"units,string"`
				Nanos    *int32 `json:"nanos"`
			} `json:"totalCost"`
		} `json:"lineItems"`
	}
	if !get(account+"/billing/summary?"+query.Encode(), &summary) || summary.LineItems == nil {
		return nil
	}

	// Sum Money values exactly, including sub-cent charges and signed credits.
	// usageBuckets (if returned) breaks down those same costs, not extra charges.
	total := new(big.Rat)
	for _, item := range summary.LineItems {
		cost := item.TotalCost
		if cost.Currency != "USD" || cost.Units == nil && cost.Nanos == nil {
			return nil
		}
		var units, nanos int64
		if cost.Units != nil {
			units = *cost.Units
		}
		if cost.Nanos != nil {
			nanos = int64(*cost.Nanos)
		}
		if nanos <= -1_000_000_000 || nanos >= 1_000_000_000 || units > 0 && nanos < 0 || units < 0 && nanos > 0 {
			return nil
		}
		total.Add(total, big.NewRat(units, 1))
		total.Add(total, big.NewRat(nanos, 1_000_000_000))
	}
	amount := total.FloatString(9)
	// Keep at least cents and every significant digit after them.
	whole, fraction, _ := strings.Cut(amount, ".")
	return &dynaMonthlySpend{Month: now.Format("2006-01"), USD: whole + "." + fraction[:2] + strings.TrimRight(fraction[2:], "0")}
}
