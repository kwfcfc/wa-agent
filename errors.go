// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"errors"
	"fmt"
	"time"
)

// Documented error.code values.
const (
	CodeInternal      = 2
	CodeInvalidParam  = 100 // also an invalid token, unknown media, length caps
	CodeAuthHeader    = 190
	CodeRateLimited   = 130429
	CodeNotCreator    = 131005
	CodeBadField      = 131009
	CodeNotAccepted   = 131016
	CodeMediaRejected = 131053
	CodePollReplaced  = 1752041
)

// APIError is a non-2xx response decoded from the {"error": {...}} envelope.
// It never contains the API key.
type APIError struct {
	Op         string // "updates", "send", "statuses", "media"
	HTTPStatus int
	Code       int
	Message    string
	Details    string
	FBTraceID  string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	s := fmt.Sprintf("waagent: %s: HTTP %d code=%d", e.Op, e.HTTPStatus, e.Code)
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Details != "" {
		s += " (" + e.Details + ")"
	}
	if e.FBTraceID != "" {
		s += " fbtrace_id=" + e.FBTraceID
	}
	return s
}

// AmbiguousError means the request may or may not have taken effect
// (HTTP 500, or the connection broke after the body was written).
// Sends that fail this way are not retried, to avoid duplicate messages.
type AmbiguousError struct {
	Op  string
	Err error
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("waagent: %s: outcome unknown: %v", e.Op, e.Err)
}
func (e *AmbiguousError) Unwrap() error { return e.Err }

var (
	// ErrCreatorUnknown is returned by proactive sends before the agent's
	// creator has messaged the agent at least once.
	ErrCreatorUnknown = errors.New(
		"waagent: creator not known yet; send the agent a message first",
	)
	// ErrPollConflict is returned by Run when another process keeps
	// polling the same key.
	ErrPollConflict = errors.New(
		"waagent: another poller is using this API key (HTTP 409)",
	)
)

func apiErr(err error) *APIError {
	var e *APIError
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// IsAuth: the API key is missing, malformed, invalid or was regenerated.
func IsAuth(err error) bool {
	e := apiErr(err)
	if e == nil {
		return false
	}
	return e.HTTPStatus == 401 || e.Code == CodeAuthHeader ||
		(e.Op == "updates" && e.HTTPStatus == 400 && e.Code == CodeInvalidParam)
}

// IsNotCreator: the recipient or the message author is not the agent's creator.
func IsNotCreator(err error) bool {
	e := apiErr(err)
	return e != nil && (e.HTTPStatus == 403 || e.Code == CodeNotCreator)
}

// IsPollConflict: a newer GET /updates for this key replaced ours.
func IsPollConflict(err error) bool {
	e := apiErr(err)
	return e != nil && (e.HTTPStatus == 409 || e.Code == CodePollReplaced)
}

// IsRateLimited: the per-endpoint 60-second budget is exhausted.
func IsRateLimited(err error) bool {
	e := apiErr(err)
	return e != nil && (e.HTTPStatus == 429 || e.Code == CodeRateLimited)
}

// IsAmbiguous: the request may have taken effect.
func IsAmbiguous(err error) bool {
	var a *AmbiguousError
	return errors.As(err, &a)
}

// isRetryableSend: definitely not sent and safe to resend after a pause.
func isRetryableSend(err error) bool {
	e := apiErr(err)
	return e != nil && (e.HTTPStatus == 429 || e.HTTPStatus == 503 ||
		e.Code == CodeRateLimited || e.Code == CodeNotAccepted)
}
