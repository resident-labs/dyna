package management

import (
	"net/http"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const fireworksList = `{"accounts":[{"name":"accounts/team-a"}],"nextPageToken":"","totalSize":1}`
const fireworksEmpty = `{"lineItems":[],"usageBuckets":[]}`

func fireworksAuth() *coreauth.Auth {
	return &coreauth.Auth{ID: "fixture", Provider: "openai-compatible-custom-fireworks", Attributes: map[string]string{"api_key": "fixture-key", "base_url": "https://api.fireworks.ai/inference/v1", "auth_kind": "apikey"}}
}

func TestDynaUsageFireworksCalendarMonth(t *testing.T) {
	now := time.Date(2028, 2, 29, 23, 59, 59, 0, time.UTC)
	fake := &dynaFakeUsage{respond: func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "api.fireworks.ai" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("unexpected billing request %s %s", r.Method, r.URL)
		}
		if r.URL.Path == "/v1/accounts" {
			if r.URL.RawQuery != "readMask=name&pageSize=2" {
				t.Errorf("account query: %s", r.URL.RawQuery)
			}
			return dynaResponse(200, fireworksList), nil
		}
		q := r.URL.Query()
		if r.URL.Path != "/v1/accounts/team-a/billing/summary" || q.Get("startTime") != "2028-02-01T00:00:00Z" || q.Get("endTime") != "2028-03-01T00:00:00Z" {
			t.Errorf("billing query: %s", r.URL)
		}
		return dynaResponse(200, `{"lineItems":[
 {"category":"Text Completion","unitAmount":{"currencyCode":"USD","units":"99"},"totalCost":{"currencyCode":"USD","units":"1","nanos":999999999}},
 {"totalCost":{"currencyCode":"USD","nanos":2}},
 {"totalCost":{"currencyCode":"USD","units":"-2"}}],
 "usageBuckets":[{"lineItems":[{"totalCost":{"currencyCode":"USD","units":"1000"}}]}]}`), nil
	}}
	dynaUseTransport(t, fake)
	got := new(Handler).fireworksSpend(t.Context(), fireworksAuth(), now)
	if len(fake.requests) != 2 || got == nil || *got != (dynaMonthlySpend{Month: "2028-02", USD: "0.000000001"}) {
		t.Fatalf("requests=%d spend=%+v", len(fake.requests), got)
	}
}

func TestDynaUsageFireworksZeroIsNotAQuota(t *testing.T) {
	fake := &dynaFakeUsage{respond: func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/accounts" {
			return dynaResponse(200, fireworksList), nil
		}
		return dynaResponse(200, fireworksEmpty), nil
	}}
	dynaUseTransport(t, fake)
	h := dynaUsageHandler(t, fireworksAuth())
	entry := dynaOneEntry(t, h)
	if entry.State != dynaUsageOK || entry.MonthlySpend == nil || entry.MonthlySpend.USD != "0.00" || len(entry.Windows)+len(entry.Balances) != 0 {
		t.Fatalf("entry: %+v", entry)
	}
	if _, ok := dynaQuotaHint(entry); ok {
		t.Fatal("published a billing total to routing")
	}
	dynaOneEntry(t, h)
	if len(fake.requests) != 2 {
		t.Fatalf("cache missed: %d calls", len(fake.requests))
	}
}

func TestDynaUsageFireworksNewMonthDropsCachedSpend(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	read := &dynaSharedUsage{at: at}
	read.entry.MonthlySpend = &dynaMonthlySpend{Month: "2026-12", USD: "42.01"}
	share := dynaUsageShare{entries: map[string]*dynaSharedUsage{"billing": read}}
	if share.recent("billing", at) != read || share.recent("billing", at.Add(time.Minute)) != nil {
		t.Fatal("a cached total must expire at the UTC month boundary")
	}
}

func TestDynaUsageFireworksOnlyOfficialEndpoint(t *testing.T) {
	fake := dynaFixedUsage(t, 200, fireworksList)
	for _, base := range []string{"", "https://other.invalid/inference/v1", "http://api.fireworks.ai/inference/v1", "https://api.fireworks.ai/inference/v1/", "https://api.fireworks.ai/inference/v1?x", "https://api.fireworks.ai@other.invalid/inference/v1"} {
		auth := fireworksAuth()
		auth.Attributes["base_url"] = base
		if got := dynaOneEntry(t, dynaUsageHandler(t, auth)); got.State != dynaUsageUnknown {
			t.Fatalf("unexpected reading: %+v", got)
		}
	}
	auth := fireworksAuth()
	auth.Provider = "openai-compatible-custom-other"
	dynaOneEntry(t, dynaUsageHandler(t, auth))
	if len(fake.requests) != 0 {
		t.Fatal("sent an unrelated key")
	}
}

func TestDynaUsageFireworksFailuresStayUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, list, summary string
		status, wantCalls   int
	}{
		{"no accounts", `{"accounts":[],"totalSize":0}`, fireworksEmpty, 200, 1},
		{"multiple", `{"accounts":[{"name":"accounts/a"},{"name":"accounts/b"}],"totalSize":2}`, fireworksEmpty, 200, 1},
		{"truncated", `{"accounts":[{"name":"accounts/a"}],"totalSize":2}`, fireworksEmpty, 200, 1},
		{"another page", `{"accounts":[{"name":"accounts/a"}],"totalSize":1,"nextPageToken":"next"}`, fireworksEmpty, 200, 1},
		{"bad name", `{"accounts":[{"name":"accounts/../other"}],"totalSize":1}`, fireworksEmpty, 200, 1},
		{"missing items", fireworksList, `{"usageBuckets":[]}`, 200, 2},
		{"missing cost", fireworksList, `{"lineItems":[{}]}`, 200, 2},
		{"mixed currencies", fireworksList, `{"lineItems":[{"totalCost":{"currencyCode":"USD","units":"1"}},{"totalCost":{"currencyCode":"EUR","units":"2"}}]}`, 200, 2},
		{"bad nanos", fireworksList, `{"lineItems":[{"totalCost":{"currencyCode":"USD","nanos":1000000000}}]}`, 200, 2},
		{"bad sign", fireworksList, `{"lineItems":[{"totalCost":{"currencyCode":"USD","units":"1","nanos":-1}}]}`, 200, 2},
		{"bad amount", fireworksList, `{"lineItems":[{"totalCost":{"currencyCode":"USD","units":"nan"}}]}`, 200, 2},
		{"billing forbidden", fireworksList, fireworksEmpty, 403, 2},
		{"rate limited", fireworksList, fireworksEmpty, 429, 2},
		{"redirect", fireworksList, fireworksEmpty, 302, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &dynaFakeUsage{respond: func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/accounts" {
					return dynaResponse(200, tc.list), nil
				}
				res := dynaResponse(tc.status, tc.summary)
				res.Header.Set("Location", "https://other.invalid/")
				return res, nil
			}}
			dynaUseTransport(t, fake)
			entry := dynaOneEntry(t, dynaUsageHandler(t, fireworksAuth()))
			if entry.State != dynaUsageUnknown || entry.MonthlySpend != nil || entry.StatusCode != 0 || len(fake.requests) != tc.wantCalls {
				t.Fatalf("entry=%+v requests=%d", entry, len(fake.requests))
			}
		})
	}
}
