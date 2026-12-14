package cliproxy

import (
	"context"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestDynaCredentialRefusedRenewalServesUntilItsTokenEnds(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: &config.Config{}, coreManager: manager}
	end := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	refused := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	auth := &coreauth.Auth{
		ID: "claude-refused", Provider: "claude", Status: coreauth.StatusActive,
		Metadata:       map[string]any{"access_token": "access", "refresh_token": "refresh", "expired": end.Format(time.RFC3339)},
		RequiresSignIn: true, RenewalEventAt: refused,
		RefreshError: &coreauth.Error{Code: "refresh_token_expired", HTTPStatus: 400, Message: "token refresh failed with status 400"},
	}
	if _, err := manager.Register(coreauth.WithSkipPersist(context.Background()), auth); err != nil {
		t.Fatal(err)
	}
	credentials := service.DynaCredentials()
	if len(credentials) != 1 {
		t.Fatalf("credentials = %#v", credentials)
	}
	got := credentials[0]
	if got.State != DynaAuthSignInNeeded || got.SignInBy == nil || !got.SignInBy.Equal(end) {
		t.Fatalf("state %q, sign in by %v; want sign_in_needed by %v", got.State, got.SignInBy, end)
	}
	failure := got.RenewalError
	if failure == nil || failure.Code != "refresh_token_expired" || failure.HTTPStatus != 400 || failure.Message == "" || failure.At == nil || !failure.At.Equal(refused) {
		t.Fatalf("renewal error = %#v", failure)
	}
}

func TestDynaCredentialStateFollowsTheAccessToken(t *testing.T) {
	now := time.Now()
	token := func(end time.Time) map[string]any {
		return map[string]any{"access_token": "access", "expired": end.Format(time.RFC3339)}
	}
	for _, c := range []struct {
		name string
		auth *coreauth.Auth
		want DynaAuthState
	}{
		{"refused, token works", &coreauth.Auth{RequiresSignIn: true, Metadata: token(now.Add(time.Hour))}, DynaAuthSignInNeeded},
		{"refused, token ended", &coreauth.Auth{RequiresSignIn: true, Metadata: token(now.Add(-time.Minute))}, DynaAuthExpired},
		{"renewed", &coreauth.Auth{RenewalVerified: true, Metadata: token(now.Add(time.Hour))}, DynaAuthConnected},
		{"retrying", &coreauth.Auth{Status: coreauth.StatusError, RefreshError: &coreauth.Error{Code: "refresh_failed"}, Metadata: token(now.Add(-time.Minute))}, DynaAuthFailed},
	} {
		if got := dynaCredentialState(c.auth, now); got != c.want {
			t.Errorf("%s: state %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDynaCredentialResumeForProviderDenial(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{coreManager: manager}
	for _, id := range []string{"denied", "other"} {
		if _, err := manager.Register(t.Context(), &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive, InferenceVerified: true, Metadata: map[string]any{coreauth.DynaRequestQuotaOnly: true}}); err != nil {
			t.Fatal(err)
		}
	}
	manager.MarkResult(t.Context(), coreauth.Result{AuthID: "denied", Provider: "codex", Model: "gpt", ExecutionSeq: 1, CredentialScope: true, Error: &coreauth.Error{HTTPStatus: 429}})
	check := func(denied bool) {
		t.Helper()
		credentials := service.DynaCredentials()
		if len(credentials) != 2 {
			t.Fatalf("credentials: %d", len(credentials))
		}
		for _, c := range credentials {
			want := denied && c.ID == "denied"
			if c.State != DynaAuthConnected || (c.PauseReason == "quota_reached") != want || (c.LimitedUntil != nil) != want {
				t.Fatalf("credential %s state=%s pause=%q until=%v", c.ID, c.State, c.PauseReason, c.LimitedUntil)
			}
		}
	}
	check(true)
	if err := service.ResetDynaCredential(t.Context(), "denied"); err != nil {
		t.Fatal(err)
	}
	check(false)
}
