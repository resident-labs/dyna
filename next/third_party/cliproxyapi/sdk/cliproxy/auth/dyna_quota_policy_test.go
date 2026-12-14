package auth

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestDynaAccountCoolingOverrideBeatsConfig(t *testing.T) {
	for _, override := range []bool{true, false} {
		cfg := &config.Config{DisableCooling: !override}
		m := NewManager(nil, nil, nil)
		m.SetConfig(cfg)
		account := &Auth{Provider: "claude", Metadata: map[string]any{"disable_cooling": override}}
		if got := m.cooldownDisabledForAuth(account); got != override {
			t.Errorf("disable_cooling = %v with config %v: got %v", override, !override, got)
		}
	}
}

const dynaOpusModel = "claude-opus-5-5"

func newDynaQuotaManager(t *testing.T, ids ...string) (*Manager, *authFallbackExecutor) {
	t.Helper()
	selector := NewSessionAffinitySelector(&SoonestResetSelector{})
	t.Cleanup(selector.Stop)
	m := NewManager(nil, selector, nil)
	exec := &authFallbackExecutor{id: "claude", executeErrors: make(map[string]error)}
	m.RegisterExecutor(exec)
	for _, id := range ids {
		if _, err := m.Register(t.Context(), &Auth{ID: id, Provider: "claude", Metadata: map[string]any{DynaRequestQuotaOnly: true}}); err != nil {
			t.Fatal(err)
		}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: dynaOpusModel}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}
	return m, exec
}

func TestDynaOpusEarlyResetNeedsNoUsageRead(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		m, exec := newDynaQuotaManager(t, "early-reset")
		delay := 72 * time.Hour
		exec.executeErrors["early-reset"] = dynaTestQuotaError{hint: &delay, credential: scoped}
		req := cliproxyexecutor.Request{Model: dynaOpusModel}
		_, err := m.Execute(t.Context(), []string{"claude"}, req, resetSessionOptions("early-reset"))
		if statusCodeFromError(err) != http.StatusTooManyRequests || SafeResponseHeaders(err).Get("Retry-After") != "259200" {
			t.Fatalf("scope=%t: got error %v and headers %v", scoped, err, SafeResponseHeaders(err))
		}
		delete(exec.executeErrors, "early-reset") // The provider resets early. No reader publishes anything.
		if _, err := m.Execute(t.Context(), []string{"claude"}, req, resetSessionOptions("early-reset")); err != nil {
			t.Fatalf("scope=%t: Opus stayed down after early reset: %v", scoped, err)
		}
	}
}

type dynaTestQuotaError struct {
	hint       *time.Duration
	credential bool
}

func (e dynaTestQuotaError) Error() string              { return "weekly quota exhausted" }
func (e dynaTestQuotaError) StatusCode() int            { return http.StatusTooManyRequests }
func (e dynaTestQuotaError) RetryAfter() *time.Duration { return e.hint }
func (e dynaTestQuotaError) IsCredentialScoped() bool   { return e.credential }

func TestDynaFreshSpentAccountsNeverReachUpstream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, exec := newDynaQuotaManager(t, "spent-a", "spent-b", "spent-c", "healthy")
		req := cliproxyexecutor.Request{Model: dynaOpusModel}
		opts := resetSessionOptions("sticky-spent-account")
		resetPublish(m, "spent-a", resetFutureWeek(90, time.Hour))
		if _, err := m.Execute(t.Context(), []string{"claude"}, req, opts); err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"spent-a", "spent-b", "spent-c"} {
			week := resetFutureWeek(0, time.Duration(i+3)*24*time.Hour)
			resetPublish(m, id, week, QuotaResetWindow{UsedPercent: 100, Seconds: 18000, ResetAt: time.Now().Add(time.Hour)})
			exec.executeErrors[id] = dynaTestQuotaError{}
		}
		resetPublish(m, "healthy", resetFutureWeek(50, time.Hour))
		if _, err := m.Execute(t.Context(), []string{"claude"}, req, opts); err != nil {
			t.Fatal(err)
		}
		if got := exec.ExecuteCalls(); !slices.Equal(got, []string{"spent-a", "healthy"}) {
			t.Fatalf("fresh spent accounts were tried: %v", got)
		}
		resetPublish(m, "healthy", resetFutureWeek(0, 7*24*time.Hour))
		_, err := m.Execute(t.Context(), []string{"claude"}, req, opts)
		if statusCodeFromError(err) != http.StatusTooManyRequests || SafeResponseHeaders(err).Get("Retry-After") != "259200" || !strings.Contains(err.Error(), `"reset_seconds":259200`) {
			t.Fatalf("want the earliest credential recovery, got %v, %v", err, SafeResponseHeaders(err))
		}
		if len(exec.ExecuteCalls()) != 2 {
			t.Fatal("all-spent request reached upstream")
		}
	})
}

func TestDynaStaleReadingAllowsOneRefusalAndRequestsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, exec := newDynaQuotaManager(t, "stale", "backup")
		req := cliproxyexecutor.Request{Model: dynaOpusModel}
		opts := resetSessionOptions("stale-reading")
		resetPublish(m, "stale", resetFutureWeek(90, time.Hour))
		resetPublish(m, "backup", resetFutureWeek(50, 48*time.Hour))
		if _, err := m.Execute(t.Context(), []string{"claude"}, req, opts); err != nil {
			t.Fatal(err)
		}
		resetPublish(m, "stale", resetFutureWeek(0, time.Hour))
		time.Sleep(SoonestResetRefreshInterval) // Advance synctest's clock, not wall time.
		resetPublish(m, "backup", resetFutureWeek(50, 48*time.Hour))
		refreshes := make(chan string, 4)
		m.SetQuotaRefresher(func(provider string, ids []string) bool {
			refreshes <- provider + ":" + strings.Join(ids, ",")
			return false
		}, nil)
		exec.executeErrors["stale"] = dynaTestQuotaError{}
		if _, err := m.Execute(t.Context(), []string{"claude"}, req, opts); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := exec.ExecuteCalls(); !slices.Equal(got, []string{"stale", "stale", "backup"}) {
			t.Fatalf("stale observation suppressed a request or caused duplicate calls: %v", got)
		}
		if len(refreshes) != 1 || <-refreshes != "claude:stale" {
			t.Fatal("quota refusal did not ask for one targeted usage refresh")
		}
	})
}

func TestDynaRefusalsQueueOneReadPerCredentialBehindProviderBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newDynaQuotaManager(t, "queued-a", "queued-b")
		reads := make(chan []string, 4)
		m.SetQuotaRefresher(func(_ string, ids []string) bool {
			reads <- ids
			return len(ids) == 0 // The first provider sweep hits its usage-endpoint rate limit.
		}, nil)
		m.quotaBoard.requestRefresh(m.List(), time.Now())
		synctest.Wait()
		if len(reads) != 1 || len(<-reads) != 0 {
			t.Fatal("expected one initial provider sweep")
		}
		resetPublish(m, "queued-a", resetFutureWeek(50, 3*time.Hour))
		for _, id := range []string{"queued-a", "queued-b", "queued-a"} {
			m.MarkResult(t.Context(), Result{AuthID: id, Provider: "claude", Model: dynaOpusModel, Error: &Error{HTTPStatus: 429, Message: "weekly quota exhausted"}})
		}
		account, _ := m.GetByID("queued-a")
		if _, ok := m.quotaBoard.hint(account); ok {
			t.Fatal("refusal left the prior usage observation eligible for ranking")
		}
		time.Sleep(2*SoonestResetRefreshInterval - time.Second)
		synctest.Wait()
		if len(reads) != 0 {
			t.Fatal("refusal bypassed the usage-endpoint backoff")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(reads) != 1 {
			t.Fatalf("queued reads after backoff: %d; want 1", len(reads))
		}
		ids := <-reads
		slices.Sort(ids)
		if !slices.Equal(ids, []string{"queued-a", "queued-b"}) {
			t.Fatalf("refusing credentials to refresh: %v", ids)
		}
	})
}

func TestDynaQuotaOnlyStreamBootstrapMarksTerminalFailure(t *testing.T) {
	for _, status := range []int{429, 503} {
		m, exec := newDynaQuotaManager(t, "bootstrap-a", "bootstrap-b")
		exec.streamFirstErrors = map[string]error{
			"bootstrap-a": &Error{HTTPStatus: status, Message: "first account failed"},
			"bootstrap-b": dynaTestQuotaError{},
		}
		ids := []string{base64.RawURLEncoding.EncodeToString([]byte("bootstrap-a")), base64.RawURLEncoding.EncodeToString([]byte("bootstrap-b"))}
		ctx := WithDynaEligibleAuth(t.Context(), ids)
		resetPublish(m, "bootstrap-a", resetFutureWeek(50, time.Hour))
		resetPublish(m, "bootstrap-b", resetFutureWeek(50, 2*time.Hour))
		stream, err := m.ExecuteStream(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: dynaOpusModel}, cliproxyexecutor.Options{})
		if err == nil {
			for chunk := range stream.Chunks {
				err = chunk.Err
			}
		}
		if err == nil || IsDynaTerminalQuota(err) != (status == 429) || !slices.Equal(exec.StreamCalls(), []string{"bootstrap-a", "bootstrap-b"}) {
			t.Fatalf("first status=%d: err=%v, calls=%v", status, err, exec.StreamCalls())
		}
	}
}

func TestDynaClaudeForbiddenStillQuarantines(t *testing.T) {
	m, exec := newDynaQuotaManager(t, "forbidden")
	exec.executeErrors["forbidden"] = &Error{HTTPStatus: http.StatusForbidden, Message: "forbidden"}
	req := cliproxyexecutor.Request{Model: dynaOpusModel}
	if _, err := m.Execute(t.Context(), []string{"claude"}, req, cliproxyexecutor.Options{}); statusCodeFromError(err) != http.StatusForbidden {
		t.Fatalf("first request: %v", err)
	}
	if _, err := m.Execute(t.Context(), []string{"claude"}, req, cliproxyexecutor.Options{}); err == nil || len(exec.ExecuteCalls()) != 1 {
		t.Fatalf("403 quarantine was weakened: error=%v, calls=%v", err, exec.ExecuteCalls())
	}
}

func TestDynaCredentialPauseAndInvalidateQuotaReading(t *testing.T) {
	m, _ := newDynaQuotaManager(t, "spent")
	now := time.Now()
	until := now.Add(30 * time.Minute)
	auth := &Auth{
		ID:             "cred-1",
		Provider:       "claude",
		Status:         StatusActive,
		Unavailable:    true,
		NextRetryAfter: until,
		Quota:          QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: until},
	}
	reason, gotUntil, paused := m.DynaCredentialPause(auth, now)
	if !paused || reason != "cooldown" || !gotUntil.Equal(until) {
		t.Fatalf("DynaCredentialPause = (%q, %v, %v)", reason, gotUntil, paused)
	}
	auth.Disabled = true
	if _, _, paused := m.DynaCredentialPause(auth, now); paused {
		t.Fatal("disabled auth should not report paused")
	}
	expiredAccessToken := &Auth{
		ID:       "cred-oauth-idle",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"auth_kind":     "oauth",
			"access_token":  "sk-ant-oat-expired",
			"refresh_token": "refresh-still-valid",
			"expired":       now.Add(-time.Hour).UTC().Format(time.RFC3339),
		},
	}
	if exp, ok := expiredAccessToken.AccessTokenExpirationTime(); !ok || exp.After(now) {
		t.Fatalf("expected expired access token test fixture, got (%v, %v)", exp, ok)
	}
	if reason, gotUntil, paused := m.DynaCredentialPause(expiredAccessToken, now); paused {
		t.Fatalf("idle OAuth auth with expired access token reported paused: (%q, %v)", reason, gotUntil)
	}

	var invalidated string
	m.SetQuotaRefresher(nil, func(authID string, _ uint64) { invalidated = authID })
	m.PublishQuotaReading("spent", QuotaResetHint{
		ObservedAt: now,
		Windows:    []QuotaResetWindow{{Seconds: 604800, UsedPercent: 100, ResetAt: now.Add(24 * time.Hour)}},
	})
	if spent, _ := m.quotaBoard.hints["spent"].dynaSpent(dynaOpusModel, now); !spent {
		t.Fatal("expected spent reading before invalidate")
	}
	m.InvalidateQuotaReading("spent")
	if invalidated != "spent" {
		t.Fatalf("invalidated = %q, want spent", invalidated)
	}
	if spent, _ := m.quotaBoard.hints["spent"].dynaSpent(dynaOpusModel, now); spent {
		t.Fatal("expected spent reading to be cleared after InvalidateQuotaReading")
	}
}

func TestDynaProviderDenialFromGeneration(t *testing.T) {
	for _, path := range []string{"execute", "bootstrap", "tail"} {
		t.Run(path, func(t *testing.T) {
			const id = "denied"
			m, exec := newDynaQuotaManager(t, id)
			req := cliproxyexecutor.Request{Model: dynaOpusModel}
			denied := dynaTestQuotaError{credential: true}
			before := time.Now()
			if path == "execute" {
				exec.executeErrors[id] = denied
				_, _ = m.Execute(t.Context(), []string{"claude"}, req, cliproxyexecutor.Options{})
			} else {
				if path == "bootstrap" {
					exec.streamFirstErrors = map[string]error{id: denied}
				} else {
					exec.streamTailErrors = map[string]error{id: denied}
				}
				stream, err := m.ExecuteStream(t.Context(), []string{"claude"}, req, cliproxyexecutor.Options{})
				if err == nil {
					for range stream.Chunks {
					}
				}
			}
			a, _ := m.GetByID(id)
			reason, until, ok := m.DynaCredentialPause(a, time.Now())
			if !ok || reason != "quota_reached" || until.Before(before.Add(dynaMaxAdmissionCooldown)) || until.After(time.Now().Add(dynaMaxAdmissionCooldown)) || a.Unavailable || a.Quota.Exceeded {
				t.Fatalf("reason=%q until=%v, paused=%v unavailable=%v quota=%v", reason, until, ok, a.Unavailable, a.Quota.Exceeded)
			}
			if _, _, ok := m.DynaCredentialPause(a, until); ok {
				t.Fatal("no-reset evidence did not expire")
			}
		})
	}
}

func TestDynaDenialOrderingAndResume(t *testing.T) {
	const id = "codex-account"
	m := NewManager(nil, nil, nil)
	a, err := m.Register(t.Context(), &Auth{ID: id, Provider: "codex", Metadata: map[string]any{DynaRequestQuotaOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	delay := 3 * time.Hour
	denial := Result{AuthID: id, Provider: a.Provider, Model: "gpt", RegistrationEpoch: a.RegistrationEpoch, CredentialVersion: a.CredentialVersion, CredentialScope: true, Error: &Error{HTTPStatus: 429}, RetryAfter: &delay}
	mark := func(r Result) { r.ExecutionSeq = m.nextExecutionSeq(); m.MarkResult(t.Context(), r) }
	check := func(want bool) {
		t.Helper()
		current, _ := m.GetByID(id)
		reason, until, _ := m.DynaCredentialPause(current, time.Now())
		if (reason == "quota_reached") != want || want && !until.After(time.Now().Add(2*time.Hour)) {
			t.Fatalf("reason=%q until=%v, want denial=%v", reason, until, want)
		}
	}
	resetPublish(m, id, resetFutureWeek(0, time.Hour))
	check(false)
	denial.ExecutionSeq = m.nextExecutionSeq()
	success := Result{AuthID: id, Provider: a.Provider, Model: "gpt", Success: true, CompletedResponse: true, ExecutionSeq: m.nextExecutionSeq()}
	m.MarkResult(t.Context(), denial)
	m.MarkResult(t.Context(), success)
	check(true)
	mark(success)
	check(false)
	mark(denial)
	check(true)
	denial.ExecutionSeq = m.nextExecutionSeq()
	if _, _, err := m.ResetQuota(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	m.MarkResult(t.Context(), denial)
	check(false)
	mark(denial)
	check(true)
	mark(Result{AuthID: id, Provider: a.Provider, Model: "gpt", Error: &Error{HTTPStatus: 403}})
	check(false)
}

func TestDynaDenialRequiresAccountScope(t *testing.T) {
	m := NewManager(nil, nil, nil)
	now := time.Now()
	for _, tc := range []struct {
		name, provider, code string
		status               int
		scoped, count        bool
	}{
		{"generic", "codex", "", 429, false, false},
		{"model", "claude", "", 429, false, false},
		{"capacity", "codex", transientRateLimitErrorCode, 429, true, false},
		{"auth", "codex", "", 401, true, false},
		{"credits", "claude", "", 402, true, false},
		{"count", "claude", "", 429, true, true},
		{"ambiguous", "meta", "", 429, true, false},
	} {
		a := &Auth{Provider: tc.provider, Metadata: map[string]any{DynaRequestQuotaOnly: true}}
		a.observeDynaDenial(Result{Provider: tc.provider, ExecutionSeq: 1, CredentialScope: tc.scoped, SkipQuotaObservation: tc.count, Error: &Error{HTTPStatus: tc.status, Code: tc.code, Message: "usage_limit_reached"}}, now, 1)
		if reason, _, _ := m.DynaCredentialPause(a, now); reason == "quota_reached" {
			t.Errorf("%s was evidence", tc.name)
		}
	}
}

func TestDynaAdmissionDenialRequiresGenerationAndCurrentAccountWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "admission"
		m, exec := newDynaQuotaManager(t, id)
		auth, _ := m.GetByID(id)
		ids := []string{base64.RawURLEncoding.EncodeToString([]byte(id))}
		ctx := WithDynaEligibleAuth(t.Context(), ids)
		req := cliproxyexecutor.Request{Model: dynaOpusModel}
		opts := cliproxyexecutor.Options{}
		denied := func(want bool) {
			t.Helper()
			reason, until, _ := m.DynaCredentialPause(auth, time.Now())
			if (reason == "quota_reached") != want || want && !until.After(time.Now()) {
				t.Fatalf("got %q until %v, want denial %v", reason, until, want)
			}
		}
		now := time.Now()
		week := QuotaResetWindow{Seconds: 604800, UsedPercent: 100, ResetAt: now.Add(456313 * time.Second)}
		hint := QuotaResetHint{ObservedAt: now, Windows: []QuotaResetWindow{week}}
		m.PublishQuotaReading(id, hint)
		denied(false)
		if _, err := m.ExecuteCount(ctx, []string{"claude"}, req, opts); !IsDynaTerminalQuota(err) {
			t.Fatalf("count: %v", err)
		}
		denied(false)
		pool := WithDynaEligibleAuth(t.Context(), append(ids, base64.RawURLEncoding.EncodeToString([]byte("other"))))
		if _, err := m.Execute(pool, []string{"claude"}, req, opts); !IsDynaTerminalQuota(err) {
			t.Fatalf("pool: %v", err)
		}
		denied(false)
		_, err := m.ExecuteStream(ctx, []string{"claude"}, req, opts)
		if !IsDynaTerminalQuota(err) || err.Error() != `{"error":{"code":"dyna_quota_spent","message":"Quota exceeded on all eligible accounts","reset_seconds":456313}}` || len(exec.StreamCalls()) != 0 {
			t.Fatalf("stream: %v calls %v", err, exec.StreamCalls())
		}
		denied(true)
		replaced := auth.Clone()
		replaced.RegistrationEpoch++
		if _, _, paused := m.DynaCredentialPause(replaced, now); paused {
			t.Fatal("another registration inherited the refusal")
		}
		m.InvalidateQuotaReading(id)
		m.PublishQuotaReading(id, hint)
		dynaGenerationQuota(ctx, err)                                           // an old refusal cannot mark the replacement reading
		dynaGenerationQuota(ctx, &Error{HTTPStatus: 429, Message: err.Error()}) // same text, no typed evidence
		denied(false)
		if _, err := m.Execute(ctx, []string{"claude"}, req, opts); !IsDynaTerminalQuota(err) {
			t.Fatal(err)
		}
		denied(true)
		m.PublishQuotaReading(id, hint)
		denied(false)
		for _, limited := range []QuotaResetHint{
			{ObservedAt: now, Empty: true, Prepaid: true},
			{ObservedAt: now, Windows: []QuotaResetWindow{{Model: "opus", UsedPercent: 100}}},
		} {
			m.PublishQuotaReading(id, limited)
			if _, err := m.Execute(ctx, []string{"claude"}, req, opts); !IsDynaTerminalQuota(err) {
				t.Fatal(err)
			}
			denied(false)
		}
		m.PublishQuotaReading(id, hint)
		_, _ = m.Execute(ctx, []string{"claude"}, req, opts)
		denied(true)
		time.Sleep(SoonestResetRefreshInterval)
		denied(false)
	})
}
