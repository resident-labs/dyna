package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// DynaRequestQuotaOnly marks a managed credential with a usage reader. Quota
// refusals for that credential affect this request only; other cooling stays on.
const DynaRequestQuotaOnly = "dyna_request_quota_only"

func dynaQuotaRefusal(auth *Auth, err *Error) bool {
	if auth.Metadata[DynaRequestQuotaOnly] != true || err == nil || err.Code == ErrorCodeForceCooldown || shouldSkipCredentialCooldown(err) || isCloudflareChallengeResultError(err) {
		return false
	}
	switch statusCodeFromResult(err) {
	case http.StatusTooManyRequests:
		return !isTransientRateLimitResultError(err)
	case http.StatusPaymentRequired:
		return err.Code == ErrorCodeInsufficientBalance || strings.Contains(strings.ToLower(err.Message), "insufficient balance")
	case http.StatusBadRequest:
		return isCreditBalanceTooLowResultError(err)
	default:
		return false
	}
}

// dynaRecordQuotaRefusal asks for a reading without recording a denial or
// changing a previous non-quota block (e.g. a concurrent 403).
func (m *Manager) dynaRecordQuotaRefusal(ctx context.Context, auth *Auth, err *Error, now time.Time) bool {
	quota := dynaQuotaRefusal(auth, err)
	if attempts, ok := ctx.Value(dynaQuotaAttemptsKey{}).(*atomic.Uint32); ok {
		if quota {
			attempts.Or(dynaAttemptQuota)
		} else {
			attempts.Or(dynaAttemptOther)
		}
	}
	if quota {
		m.quotaBoard.requestRefusalRefresh(auth, now)
	}
	return quota
}

type dynaQuotaAttemptsKey struct{}

const (
	dynaAttemptQuota = 1 << iota
	dynaAttemptOther
)

func withDynaQuotaAttempts(ctx context.Context) context.Context {
	if ctx.Value(dynaEligibleContextKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, dynaQuotaAttemptsKey{}, new(atomic.Uint32))
}

// A single credential selected by Dyna was refused before dispatch. Keep
// proof on that exact reading, not on count requests or pool failures.
func dynaGenerationQuota(ctx context.Context, err error) error {
	var spent *dynaQuotaSpentError
	if errors.As(err, &spent) && spent.denied != nil {
		ids, _ := ctx.Value(dynaEligibleContextKey{}).(map[string]struct{})
		if _, ok := ids[spent.id]; ok && len(ids) == 1 {
			spent.denied.Store(true)
		}
	}
	return dynaTerminalQuota(ctx, err)
}

// dynaTerminalQuota marks only a terminal failure from a pool that reported
// quota refusals, not one with an independent transient failure to retry.
func dynaTerminalQuota(ctx context.Context, err error) error {
	attempts, ok := ctx.Value(dynaQuotaAttemptsKey{}).(*atomic.Uint32)
	if !ok || attempts.Load() != dynaAttemptQuota {
		return err
	}
	switch statusCodeFromError(err) {
	case http.StatusTooManyRequests, http.StatusPaymentRequired, http.StatusBadRequest:
		return &dynaQuotaExhaustedError{cause: err}
	}
	return err
}

type dynaQuotaExhaustedError struct{ cause error }

func (e *dynaQuotaExhaustedError) Error() string {
	return "Quota exceeded: " + ExtractUpstreamErrorSummary(e.cause.Error())
}

func (e *dynaQuotaExhaustedError) Unwrap() error { return e.cause }

// IsDynaTerminalQuota reports a quota failure that should wake at its reset
// rather than immediately replaying the whole pool through client retries.
func IsDynaTerminalQuota(err error) bool {
	var exhausted *dynaQuotaExhaustedError
	var spent *dynaQuotaSpentError
	return errors.As(err, &exhausted) || errors.As(err, &spent)
}

// Evidence for Dyna, not a proxy routing veto: managed accounts can still
// recover early. Only the Codex usage-limit and Claude unified-window
// classifiers give a credential-scoped 429 an unambiguous meaning.
type dynaQuotaDenial struct {
	until   time.Time
	through uint64 // dispatch watermark at denial or explicit resume
}

func (auth *Auth) observeDynaDenial(result Result, now time.Time, dispatched uint64) {
	if result.ExecutionSeq == 0 || result.SkipQuotaObservation || auth.Metadata[DynaRequestQuotaOnly] != true ||
		(auth.Provider != "codex" && auth.Provider != "claude") || result.Provider != auth.Provider {
		return
	}
	if result.Success {
		if result.CompletedResponse && result.ExecutionSeq > auth.dynaDenial.through {
			auth.dynaDenial = dynaQuotaDenial{through: result.ExecutionSeq}
		}
		return
	}
	if !result.CredentialScope || statusCodeFromResult(result.Error) != http.StatusTooManyRequests || !dynaQuotaRefusal(auth, result.Error) {
		// A restriction or other failure must not masquerade as quota.
		auth.dynaDenial = dynaQuotaDenial{through: dispatched}
		return
	}
	if result.ExecutionSeq <= auth.dynaDenial.through {
		return
	}
	ttl := dynaMaxAdmissionCooldown
	if result.RetryAfter != nil && *result.RetryAfter > 0 {
		ttl = *result.RetryAfter
	}
	auth.dynaDenial = dynaQuotaDenial{until: now.Add(ttl), through: dispatched}
}

// DynaCredentialPause reports a provider or local admission denial or a
// non-terminal cooldown or availability block (not disabled, signed out, or
// merely awaiting a normal OAuth access-token refresh).
func (m *Manager) DynaCredentialPause(auth *Auth, now time.Time) (reason string, until time.Time, paused bool) {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || hasUnauthorizedAuthFailure(auth) {
		return "", time.Time{}, false
	}
	if auth.dynaDenial.until.After(now) && auth.RefreshError == nil {
		return "quota_reached", auth.dynaDenial.until, true
	}
	// An empty model matches only account-wide windows. An exhausted
	// balance, a model limit or a meter without a refusal cannot transfer.
	if hint, ok := m.quotaBoard.hint(auth); ok && hint.denied != nil && hint.denied.Load() && auth.RefreshError == nil {
		if spent, reset := hint.dynaSpent("", now); spent {
			expiry := hint.ObservedAt.Add(SoonestResetRefreshInterval)
			if reset.IsZero() || reset.After(expiry) {
				reset = expiry
			}
			return "quota_reached", reset, true
		}
	}
	var blocked bool
	var block blockReason
	var next time.Time
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		blocked, block, next = true, blockReasonCooldown, auth.Quota.NextRecoverAt
	} else {
		quotaExceeded := auth.Quota.Exceeded
		if len(auth.ModelStates) > 0 && auth.Quota.Reason != "credential_quota" && !auth.Unavailable {
			quotaExceeded = false
		}
		blocked, block, next = availabilityBlock(auth.Unavailable, quotaExceeded, auth.NextRetryAfter, auth.Quota.NextRecoverAt, now)
	}
	if !blocked {
		return "", time.Time{}, false
	}
	switch {
	case auth.LastError != nil && auth.LastError.Code == ErrorCodeInsufficientBalance:
		reason = ErrorCodeInsufficientBalance
	case block == blockReasonCooldown:
		reason = "cooldown"
	default:
		reason = "unavailable"
	}
	return reason, next, true
}

// InvalidateQuotaReading drops the cached usage hint and read cache for authID
// so the next pick or usage read checks the provider fresh.
func (m *Manager) InvalidateQuotaReading(authID string) {
	if m == nil {
		return
	}
	m.mu.RLock()
	auth := m.auths[authID]
	if auth == nil {
		m.mu.RUnlock()
		return
	}
	epoch := auth.RegistrationEpoch
	m.mu.RUnlock()
	board := &m.quotaBoard
	board.mu.Lock()
	if hint, ok := board.hints[authID]; ok && hint.registrationEpoch == epoch {
		delete(board.hints, authID)
	}
	if board.invalidate != nil {
		board.invalidate(authID, epoch)
	}
	board.mu.Unlock()
}
