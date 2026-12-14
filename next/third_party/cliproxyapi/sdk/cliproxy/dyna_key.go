package cliproxy

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// StageDynaCredential keeps a credential out of routing until it is bound.
func StageDynaCredential(_ context.Context, auth *coreauth.Auth) error {
	auth.Disabled = true
	if auth.Provider == "antigravity" {
		// Its models must not share a route with direct Anthropic or Gemini.
		auth.Prefix = antigravity.DynaModelPrefix
	}
	return nil
}

// RegisterDynaCredential persists and adopts a new credential without a file.
// Its caller provides a unique ID and a fixed provider catalog.
func (s *Service) RegisterDynaCredential(ctx context.Context, auth *coreauth.Auth) error {
	_ = StageDynaCredential(ctx, auth)
	_, err := s.coreManager.Register(coreauth.WithAuthCreationIntent(ctx), auth)
	return err
}

// ActivateDynaCredential publishes a credential only after its account is bound.
func (s *Service) ActivateDynaCredential(ctx context.Context, id, model string) error {
	auth, ok, err := s.coreManager.Modify(ctx, id, 0, func(auth *coreauth.Auth) error {
		auth.Disabled = false
		if auth.Status == coreauth.StatusDisabled {
			auth.Status = coreauth.StatusActive
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("credential unavailable")
	}
	s.ensureExecutorsForAuthWithContext(ctx, auth, false)
	s.completeModelRegistrationForAuth(ctx, auth)
	if model != "" && !GlobalModelRegistry().ClientSupportsModel(id, model) {
		return errors.New("credential model registration failed")
	}
	return nil
}

// DynaAuthState is the secret-free state of a durable credential.
type DynaAuthState string

const (
	DynaAuthMissing DynaAuthState = "missing"
	// DynaAuthSignInNeeded is a refused renewal whose access token still serves until SignInBy.
	DynaAuthSignInNeeded DynaAuthState = "sign_in_needed"
	DynaAuthExpired      DynaAuthState = "sign_in_expired"
	DynaAuthFailed       DynaAuthState = "failed"
	DynaAuthConnected    DynaAuthState = "connected"
	DynaAuthUnknown      DynaAuthState = "unknown"
)

// DynaCredential describes a credential without its secret or provider identity.
type DynaCredential struct {
	ID       string        `json:"id"`
	Index    string        `json:"auth_index"`
	Provider string        `json:"provider"`
	State    DynaAuthState `json:"state"`
	// DisplayName and BaseURL describe a provider the owner added. Models come
	// from the registry, so they name what the proxy routes for this credential.
	DisplayName string   `json:"display_name,omitempty"`
	BaseURL     string   `json:"base_url,omitempty"`
	Models      []string `json:"models,omitempty"`
	// SignInBy is when a sign_in_needed credential's access token ends.
	SignInBy *time.Time `json:"sign_in_by,omitempty"`
	// RenewalError is the last failed renewal, without secrets.
	RenewalError *DynaRenewalError `json:"renewal_error,omitempty"`
	// LimitedUntil and PauseReason report a live non-terminal cooldown or availability block.
	LimitedUntil *time.Time `json:"limited_until,omitempty"`
	PauseReason  string     `json:"pause_reason,omitempty"`
}

// DynaRenewalError is a credential's last failed renewal as the proxy classified and sanitized it.
type DynaRenewalError struct {
	Code       string `json:"code"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Message    string `json:"message,omitempty"`
	// At is when the provider first refused the current grant for good; a failure that is retried has none.
	At *time.Time `json:"at,omitempty"`
}

// DynaCredentials lists runtime credentials, including durable pathless records.
func (s *Service) DynaCredentials() []DynaCredential {
	auths := s.coreManager.List()
	now := time.Now()
	out := make([]DynaCredential, 0, len(auths))
	for _, auth := range auths {
		auth.EnsureIndex()
		credential := DynaCredential{ID: auth.ID, Index: auth.Index, Provider: auth.Provider, State: dynaCredentialState(auth, now)}
		if credential.State == DynaAuthSignInNeeded {
			if end, ok := auth.AccessTokenExpirationTime(); ok {
				credential.SignInBy = &end
			}
		}
		if failure := auth.RefreshError; failure != nil {
			credential.RenewalError = &DynaRenewalError{Code: failure.Code, HTTPStatus: failure.HTTPStatus, Message: failure.Message}
			if !auth.RenewalEventAt.IsZero() {
				credential.RenewalError.At = &auth.RenewalEventAt
			}
		}
		if credential.State != DynaAuthSignInNeeded && credential.State != DynaAuthExpired {
			if reason, until, paused := s.coreManager.DynaCredentialPause(auth, now); paused {
				credential.PauseReason = reason
				if !until.IsZero() {
					u := until.UTC()
					credential.LimitedUntil = &u
				}
			}
		}
		if name := auth.Attributes[DynaDisplayNameAttribute]; name != "" {
			credential.DisplayName, credential.BaseURL = name, auth.Attributes["base_url"]
		}
		for _, model := range GlobalModelRegistry().GetModelsForClient(auth.ID) {
			credential.Models = append(credential.Models, model.ID)
		}
		slices.Sort(credential.Models)
		out = append(out, credential)
	}
	return out
}

func dynaCredentialState(auth *coreauth.Auth, now time.Time) DynaAuthState {
	switch auth.RenewalStateAt(now) {
	case coreauth.RenewalStateSignInRequired:
		return DynaAuthSignInNeeded
	case coreauth.RenewalStateExpiredSignInRequired:
		return DynaAuthExpired
	}
	if auth.Status == coreauth.StatusError && (auth.RefreshError != nil || auth.Failed > 0) {
		return DynaAuthFailed
	}
	if auth.InferenceVerified || auth.RenewalVerified {
		return DynaAuthConnected
	}
	return DynaAuthUnknown
}

// ResetDynaCredential clears runtime quota/cooldown state and invalidates any cached
// usage reading for id, without altering tokens or terminal sign-in failures.
func (s *Service) ResetDynaCredential(ctx context.Context, id string) error {
	updated, _, err := s.coreManager.ResetQuota(ctx, id)
	if err != nil {
		return err
	}
	if updated == nil {
		return errors.New("credential unavailable")
	}
	s.coreManager.InvalidateQuotaReading(id)
	return nil
}

// DeleteDynaCredential removes a durable credential and its runtime registration.
func (s *Service) DeleteDynaCredential(ctx context.Context, id string) error {
	if err := sdkauth.GetTokenStore().Delete(ctx, id); err != nil {
		return err
	}
	s.coreManager.Remove(ctx, id)
	GlobalModelRegistry().UnregisterClient(id)
	return nil
}
