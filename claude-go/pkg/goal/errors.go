package goal

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// FailureKind classifies upstream failures (see §6 B group).
type FailureKind string

const (
	FailureRateLimited      FailureKind = "rate_limited"
	FailureUsageLimit       FailureKind = "usage_limit"
	FailureBilling          FailureKind = "billing"
	FailureAuth             FailureKind = "auth"
	FailureContextLimit     FailureKind = "context_limit"
	FailureModelUnavailable FailureKind = "model_unavailable"
	FailureOrgUsagePaused   FailureKind = "org_usage_paused"
	FailureOverloaded       FailureKind = "overloaded"
	FailureServerError      FailureKind = "server_error"
	FailureNetwork          FailureKind = "network"
	FailureInvalidRequest   FailureKind = "invalid_request"
	FailureUnknown          FailureKind = "unknown"
)

// UpstreamFailure is the structured failure carried from adapters/evaluator.
type UpstreamFailure struct {
	Kind          FailureKind `json:"kind"`
	HTTPStatus    int         `json:"http_status,omitempty"`
	RetryAfterSec int         `json:"retry_after_sec,omitempty"`
	ResetAt       *time.Time  `json:"reset_at,omitempty"`
	Message       string      `json:"message,omitempty"`
	Billing       bool        `json:"billing,omitempty"`
	IsTransient   bool        `json:"is_transient,omitempty"`
}

// Error implements error for convenience.
func (f *UpstreamFailure) Error() string {
	if f == nil {
		return ""
	}
	if f.Message != "" {
		return string(f.Kind) + ": " + f.Message
	}
	return string(f.Kind)
}

var (
	quotaResetRe    = regexp.MustCompile(`(?i)(?:reset|resets|reset_at|retry)[^0-9a-z]{0,4}(?:at|in|on)?[^0-9]{0,8}([0-9]{10,13})`)
	isoResetRe      = regexp.MustCompile(`(?i)(?:reset|resets|reset_at|retry_after)[^"]{0,20}"?([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.+-]+Z?)`)
	retryAfterRe    = regexp.MustCompile(`(?i)retry[-_ ]?after[^0-9]{0,4}([0-9]+)`)
	modelNotFoundRe = regexp.MustCompile(`(?i)(model[^\n]{0,40}(not found|does not exist|unavailable|unsupported)|no such model|model_not_found)`)
	orgPausedRe     = regexp.MustCompile(`(?i)usage is paused for your organization`)
	billingRe       = regexp.MustCompile(`(?i)(billing|balance|insufficient (credit|funds|quota balance)|payment|credit balance)`)
	contextRe       = regexp.MustCompile(`(?i)(context[ _-]?length|context window|prompt is too long|input is too long|too many tokens|maximum context|context_length_exceeded)`)
	authRe          = regexp.MustCompile(`(?i)(invalid api key|authentication|unauthorized|permission denied|token (expired|invalid))`)
	rateRe          = regexp.MustCompile(`(?i)(rate[ _-]?limit|too many requests|rpm|tpm)`)
	usageRe         = regexp.MustCompile(`(?i)(usage limit|quota exceeded|five hour|5-hour|5 hour)`)
	overloadRe      = regexp.MustCompile(`(?i)(overloaded|529|capacity)`)
	networkRe       = regexp.MustCompile(`(?i)(eof|connection reset|connection refused|timeout|temporarily unavailable|broken pipe)`)
)

// ClassifyTurnFailure builds an UpstreamFailure from HTTP status/headers/body
// or a raw error. Retry-After and ResetAt are preserved verbatim (no 30s cap).
func ClassifyTurnFailure(status int, headers http.Header, body string, err error) *UpstreamFailure {
	f := &UpstreamFailure{Kind: FailureUnknown, HTTPStatus: status, Message: strings.TrimSpace(truncateRunes(body, 500))}
	if err != nil && f.Message == "" {
		f.Message = err.Error()
	}
	if headers != nil {
		if ra := strings.TrimSpace(headers.Get("Retry-After")); ra != "" {
			if n, perr := strconv.Atoi(ra); perr == nil && n > 0 {
				f.RetryAfterSec = n
			} else if t, terr := http.ParseTime(ra); terr == nil {
				if d := time.Until(t); d > 0 {
					f.RetryAfterSec = int(d.Seconds())
				}
			}
		}
	}
	text := strings.ToLower(f.Message)
	if status == 0 && err != nil {
		text = strings.ToLower(err.Error())
	}
	if m := retryAfterRe.FindStringSubmatch(f.Message); len(m) == 2 {
		if n, perr := strconv.Atoi(m[1]); perr == nil && f.RetryAfterSec == 0 {
			f.RetryAfterSec = n
		}
	}
	f.ResetAt = parseResetAt(f.Message)

	switch {
	case orgPausedRe.MatchString(text) || orgPausedRe.MatchString(body):
		f.Kind = FailureOrgUsagePaused
	case billingRe.MatchString(text) || billingRe.MatchString(body) || status == http.StatusPaymentRequired:
		f.Kind = FailureBilling
		f.Billing = true
	case modelNotFoundRe.MatchString(text) || modelNotFoundRe.MatchString(body):
		f.Kind = FailureModelUnavailable
	case status == 413 || contextRe.MatchString(text) || contextRe.MatchString(body):
		f.Kind = FailureContextLimit
	case status == 401 || status == 403 || authRe.MatchString(text):
		f.Kind = FailureAuth
	case orgPausedRe.MatchString(body) || orgPausedRe.MatchString(text):
		f.Kind = FailureOrgUsagePaused
	case (usageRe.MatchString(text) || usageRe.MatchString(body)) && f.ResetAt != nil:
		f.Kind = FailureUsageLimit
	case status == 429 || rateRe.MatchString(text) || rateRe.MatchString(body):
		f.Kind = FailureRateLimited
	case status == 529 || overloadRe.MatchString(text):
		f.Kind = FailureOverloaded
	case status >= 500:
		f.Kind = FailureServerError
	case status == 400:
		if billingRe.MatchString(body) {
			f.Kind = FailureBilling
		} else if contextRe.MatchString(body) {
			f.Kind = FailureContextLimit
		} else {
			f.Kind = FailureInvalidRequest
		}
	case networkRe.MatchString(text):
		f.Kind = FailureNetwork
	}
	switch f.Kind {
	case FailureRateLimited, FailureOverloaded, FailureServerError, FailureNetwork, FailureUnknown:
		f.IsTransient = true
	case FailureUsageLimit:
		f.IsTransient = false // handled by quota_waiting, not retry loop
	}
	return f
}

func parseResetAt(body string) *time.Time {
	if m := isoResetRe.FindStringSubmatch(body); len(m) == 2 {
		if t, err := time.Parse(time.RFC3339, m[1]); err == nil {
			return &t
		}
	}
	if m := quotaResetRe.FindStringSubmatch(body); len(m) == 2 {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			if n > 1e12 {
				t := time.UnixMilli(n)
				return &t
			}
			t := time.Unix(n, 0)
			return &t
		}
	}
	return nil
}

// IsRetryable reports whether a failure should enter the turn retry loop.
func (f *UpstreamFailure) IsRetryable() bool {
	if f == nil {
		return false
	}
	return f.IsTransient
}

// IsFatalPauseKind maps non-retry protections to their PauseKind.
func (f *UpstreamFailure) FatalPauseKind() (PauseKind, bool) {
	if f == nil {
		return "", false
	}
	switch f.Kind {
	case FailureBilling:
		return PauseBilling, true
	case FailureAuth:
		return PauseAuth, true
	case FailureContextLimit:
		return PauseContextLimit, true
	case FailureModelUnavailable:
		return PauseModelUnavailable, true
	case FailureOrgUsagePaused:
		return PauseOrgUsagePaused, true
	}
	return "", false
}

// ErrUserInterrupted is returned by SubmitGoalTurn when the session has a
// pending user_interrupt marker that must not be cleared by a goal turn.
var ErrUserInterrupted = errors.New("goal: user interrupted")

var (
	ErrGoalPlaneConflict   = errors.New("goal_plane_conflict")
	ErrStaleEpoch          = errors.New("stale_epoch")
	ErrNoActiveGoal        = errors.New("no active goal")
	ErrNotPaused           = errors.New("goal is not paused")
	ErrVersionConflict     = errors.New("goal version conflict")
	ErrControllerOff       = errors.New("goal controller disabled")
	ErrInvalidCondition    = errors.New("invalid condition")
	ErrHandoffInProgress   = errors.New("handoff in progress")
	ErrSessionNotFound     = errors.New("session not found")
	ErrPlanMode            = errors.New("plan mode")
	ErrGateUntrusted       = errors.New("untrusted workspace")
	ErrGateHooksRestricted = errors.New("hooks restricted")
	ErrMemStore            = errors.New("goal: persistent store required")
	ErrWorkersActive       = errors.New("workers_active")
)

var errWorkersActive = ErrWorkersActive

var mediaCacheErrRe = regexp.MustCompile(`(?i)(image|media|audio|video|attachment|cache_control|cache breakpoint|invalid image|unsupported media|corrupt)`)

// isMediaOrCacheError reports 400 media/cache subclasses (B9) that may succeed
// after one input downgrade retry.
func isMediaOrCacheError(msg string) bool {
	return mediaCacheErrRe.MatchString(msg)
}
