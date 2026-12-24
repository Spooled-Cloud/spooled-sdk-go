package spooled

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
)

// The public error types below are aliases for the concrete error types that
// the transport actually returns. Because they are type aliases (not distinct
// wrapper types), errors.As / errors.Is and every Is*Error helper in this file
// match the values the client hands back from real API calls.
//
// Historically this package declared a parallel set of struct types that were
// never produced anywhere, so the helpers (and the documented
// errors.As(err, &spooled.RateLimitError{}) pattern) silently never matched.
// Aliasing collapses the two hierarchies into one, which is the fix.

// APIError is the base error type for all Spooled SDK errors.
//
// Every typed error below embeds *APIError, so errors.As(err, &apiErr) with an
// *APIError target succeeds for any Spooled API error. Use AsSpooledError for a
// convenient accessor.
type APIError = httpx.APIError

// AuthenticationError represents a 401 error.
type AuthenticationError = httpx.AuthenticationError

// AuthorizationError represents a 403 error.
type AuthorizationError = httpx.AuthorizationError

// NotFoundError represents a 404 error. A proxy in front of the API answers with one
// too, when it has no route while the backend restarts. That is an outage and does
// not say that the thing you asked for does not exist: IsRetryable is true for it.
type NotFoundError = httpx.NotFoundError

// ConflictError represents a 409 error.
type ConflictError = httpx.ConflictError

// ValidationError represents a 400/422 error.
type ValidationError = httpx.ValidationError

// RateLimitError represents a 429 error. It carries rate-limit metadata parsed
// from the response headers: RetryAfter from Retry-After, and Limit, Remaining,
// Reset (a Unix-seconds instant) and Scope from the X-RateLimit-* headers the
// API sends.
type RateLimitError = httpx.RateLimitError

// PayloadTooLargeError represents a 413 error.
type PayloadTooLargeError = httpx.PayloadTooLargeError

// ServerError represents a 5xx error. It is always retryable.
type ServerError = httpx.ServerError

// NetworkError represents a network-level error. It is always retryable.
type NetworkError = httpx.NetworkError

// TimeoutError says that no answer came in time. It is retryable. When the deadline
// of the context has passed, the error is a TimeoutError. When the client's own
// timeout (WithTimeout) has, it is a NetworkError that wraps one: errors.As finds
// both. A call whose context was canceled returns an error that wraps
// context.Canceled instead.
type TimeoutError = httpx.TimeoutError

// CircuitBreakerOpenError is returned when the circuit breaker is open.
type CircuitBreakerOpenError = httpx.CircuitBreakerOpenError

// QuotaInfo describes the plan limit behind a 429 QUOTA_EXCEEDED response. It is
// available as RateLimitError.Quota.
type QuotaInfo = httpx.QuotaInfo

// UnsupportedError is returned by a deprecated SDK method whose operation the
// Spooled API does not offer (job progress, GitHub/Stripe ingest, clearing the
// webhook token). It fails without a network call and matches ErrUnsupported.
type UnsupportedError = resources.UnsupportedError

// IsSpooledError returns true if the error is (or wraps) a Spooled SDK API error.
func IsSpooledError(err error) bool {
	var spErr *APIError
	return errors.As(err, &spErr)
}

// AsSpooledError attempts to extract the underlying Spooled APIError from err.
// It returns the *APIError and true if err is (or wraps) a Spooled API error.
func AsSpooledError(err error) (*APIError, bool) {
	var spErr *APIError
	if errors.As(err, &spErr) {
		return spErr, true
	}
	return nil, false
}

// IsRetryable returns true if the error is, or wraps, a retryable one (5xx, 408,
// a rate-limit 429, a 403 or 404 that does not come from the API but from a proxy in
// front of it, network, or timeout errors). A plan-quota 429 is not retryable, and neither is a call that was
// canceled.
func IsRetryable(err error) bool { return httpx.IsRetryable(err) }

// IsAuthenticationError returns true if the error is a 401 authentication error.
func IsAuthenticationError(err error) bool {
	var authErr *AuthenticationError
	return errors.As(err, &authErr)
}

// IsAuthorizationError returns true if the error is a 403 authorization error.
func IsAuthorizationError(err error) bool {
	var authzErr *AuthorizationError
	return errors.As(err, &authzErr)
}

// IsNotFoundError returns true if the error is a 404 not-found error.
func IsNotFoundError(err error) bool {
	var notFoundErr *NotFoundError
	return errors.As(err, &notFoundErr)
}

// IsConflictError returns true if the error is a 409 conflict error.
func IsConflictError(err error) bool {
	var conflictErr *ConflictError
	return errors.As(err, &conflictErr)
}

// IsRateLimitError returns true if the error is a 429 rate-limit error.
func IsRateLimitError(err error) bool {
	var rateLimitErr *RateLimitError
	return errors.As(err, &rateLimitErr)
}

// IsValidationError returns true if the error is a 400/422 validation error.
func IsValidationError(err error) bool {
	var validationErr *ValidationError
	return errors.As(err, &validationErr)
}

// IsPayloadTooLargeError returns true if the error is a 413 payload-too-large error.
func IsPayloadTooLargeError(err error) bool {
	var payloadErr *PayloadTooLargeError
	return errors.As(err, &payloadErr)
}

// IsQuotaExceeded returns true if the error is a 429 QUOTA_EXCEEDED plan-limit
// rejection. Unlike a rate limit it is never retried: waiting does not free
// capacity. The details are in the RateLimitError's Quota field.
func IsQuotaExceeded(err error) bool {
	var rateLimitErr *RateLimitError
	return errors.As(err, &rateLimitErr) && rateLimitErr.IsQuotaExceeded()
}

// IsUnsupportedError returns true if the error comes from an SDK method whose
// operation the Spooled API does not offer.
func IsUnsupportedError(err error) bool {
	return resources.IsUnsupportedError(err)
}

// IsServerError returns true if the error is a 5xx server error.
func IsServerError(err error) bool {
	var serverErr *ServerError
	return errors.As(err, &serverErr)
}

// Sentinel errors for common conditions
var (
	// ErrNoAuth is returned when no authentication is configured.
	ErrNoAuth = errors.New("no authentication configured: set APIKey or AccessToken, or the SPOOLED_API_KEY environment variable")

	// ErrInvalidAPIKey is returned when the API key format is invalid.
	ErrInvalidAPIKey = errors.New("invalid API key format: must start with sk_live_, sk_test_, sp_live_, or sp_test_")

	// ErrCircuitOpen is matched (errors.Is) by the CircuitBreakerOpenError that a
	// call returns when the circuit breaker is open.
	ErrCircuitOpen = httpx.ErrCircuitOpen

	// ErrClientClosed is returned by Client.GRPC after Client.Close.
	ErrClientClosed = errors.New("the client is closed")

	// ErrUnsupported is matched (errors.Is) by every error from an SDK method
	// whose operation the Spooled API does not offer.
	ErrUnsupported = resources.ErrUnsupported
)

// ValidateAPIKey validates the format of an API key.
// Spooled Cloud issues sp_live_ and sp_test_ keys; the older sk_live_ and
// sk_test_ prefixes are accepted too.
//
// The key is trimmed of surrounding whitespace (including trailing newlines)
// before validation so callers reading keys from files or environment
// variables do not need to normalize input themselves. This mirrors the
// trimming performed by `resolveConfig` so `ValidateAPIKey` and the
// eventual `Authorization` header agree on what a "valid" key is.
func ValidateAPIKey(key string) error {
	key = strings.TrimSpace(key)
	if key == "" {
		return ErrNoAuth
	}
	// sp_ is what the API issues; sk_ is accepted for older keys.
	validPrefixes := []string{"sk_live_", "sk_test_", "sp_live_", "sp_test_"}
	hasValidPrefix := false
	for _, prefix := range validPrefixes {
		if strings.HasPrefix(key, prefix) {
			hasValidPrefix = true
			break
		}
	}
	if !hasValidPrefix {
		return ErrInvalidAPIKey
	}
	if len(key) < 20 {
		return fmt.Errorf("API key is too short: expected at least 20 characters")
	}
	return nil
}
