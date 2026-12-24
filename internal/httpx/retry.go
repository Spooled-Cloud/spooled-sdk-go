package httpx

import (
	"math"
	"math/rand"
	"time"
)

// RetryPolicy implements exponential backoff with optional jitter.
type RetryPolicy struct {
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	Factor     float64
	Jitter     bool
}

// NewRetryPolicy creates a new retry policy.
//
// MaxRetries 0 means no retries. It cannot be told apart from "not set", so it is
// not replaced by the default. A negative value means no retries too: taken
// literally it meant no request at all. Delays and the factor fall back to their
// default when they are zero or negative.
func NewRetryPolicy(cfg RetryConfig) *RetryPolicy {
	defaults := DefaultRetryConfig()
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	}
	if cfg.BaseDelay <= 0 {
		cfg.BaseDelay = defaults.BaseDelay
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = defaults.MaxDelay
	}
	if cfg.Factor <= 0 {
		cfg.Factor = defaults.Factor
	}

	return &RetryPolicy{
		MaxRetries: cfg.MaxRetries,
		BaseDelay:  cfg.BaseDelay,
		MaxDelay:   cfg.MaxDelay,
		Factor:     cfg.Factor,
		Jitter:     cfg.Jitter,
	}
}

// Delay calculates the delay for a given retry attempt (0-indexed). With Jitter
// it is spread between half and one and a half times the exponential delay. It is
// never longer than MaxDelay.
func (p *RetryPolicy) Delay(attempt int) time.Duration {
	if !p.Jitter {
		return p.DelayWithJitter(attempt, 1)
	}
	// The package-level generator is safe for concurrent use. A per-policy
	// *rand.Rand is not, and one policy is shared by every goroutine using the
	// client (worker poll loop, job heartbeats, acks), which raced under -race.
	return p.DelayWithJitter(attempt, 0.5+rand.Float64()) // #nosec G404 -- spreads retries, protects nothing
}

// DelayWithJitter calculates the delay with a given jitter factor (0.5 to 1.5).
func (p *RetryPolicy) DelayWithJitter(attempt int, jitterFactor float64) time.Duration {
	delay := math.Min(float64(p.BaseDelay)*math.Pow(p.Factor, float64(attempt)), float64(p.MaxDelay))
	return time.Duration(math.Min(delay*jitterFactor, float64(p.MaxDelay)))
}

// ShouldRetry returns true if we haven't exhausted retry attempts.
func (p *RetryPolicy) ShouldRetry(attempt int) bool {
	return attempt < p.MaxRetries
}
