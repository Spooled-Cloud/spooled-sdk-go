// Package httpx provides HTTP transport utilities for the Spooled SDK.
package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/version"
)

// Transport wraps an http.Client with retry, circuit breaker, and auth handling.
type Transport struct {
	client  *http.Client
	baseURL string
	apiKey  string
	// tokenMu guards accessToken, which is mutated by token refresh and read
	// concurrently by every request goroutine sharing this Transport.
	tokenMu          sync.RWMutex
	accessToken      string
	refreshToken     string
	adminKey         string
	userAgent        string
	headers          map[string]string
	retry            *RetryPolicy
	circuitBreaker   *CircuitBreaker
	logger           Logger
	tokenRefresher   *TokenRefresher
	autoRefreshToken bool
}

// Logger is an interface for debug logging.
type Logger interface {
	Debug(msg string, keysAndValues ...any)
}

// Config holds configuration for the transport.
type Config struct {
	BaseURL          string
	APIKey           string
	AccessToken      string
	RefreshToken     string
	AdminKey         string
	UserAgent        string
	Headers          map[string]string
	Timeout          time.Duration
	Retry            RetryConfig
	CircuitBreaker   CircuitBreakerConfig
	Logger           Logger
	AutoRefreshToken bool
}

// RetryConfig configures retry behavior.
type RetryConfig struct {
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	Factor     float64
	Jitter     bool
}

// CircuitBreakerConfig configures the circuit breaker.
type CircuitBreakerConfig struct {
	Enabled          bool
	FailureThreshold int
	SuccessThreshold int
	Timeout          time.Duration
}

// DefaultRetryConfig returns the default retry configuration.
func DefaultRetryConfig() RetryConfig {
	return RetryConfig{
		MaxRetries: 3,
		BaseDelay:  1 * time.Second,
		MaxDelay:   30 * time.Second,
		Factor:     2.0,
		Jitter:     true,
	}
}

// DefaultCircuitBreakerConfig returns the default circuit breaker configuration.
func DefaultCircuitBreakerConfig() CircuitBreakerConfig {
	return CircuitBreakerConfig{
		Enabled:          true,
		FailureThreshold: 5,
		SuccessThreshold: 3,
		Timeout:          30 * time.Second,
	}
}

// NewTransport creates a new Transport with the given configuration.
func NewTransport(cfg Config) *Transport {
	if cfg.UserAgent == "" {
		cfg.UserAgent = version.UserAgent()
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}

	httpClient := &http.Client{
		Timeout:       cfg.Timeout,
		CheckRedirect: RefuseRedirect,
	}

	t := &Transport{
		client:           httpClient,
		baseURL:          strings.TrimSuffix(cfg.BaseURL, "/"),
		apiKey:           cfg.APIKey,
		accessToken:      cfg.AccessToken,
		refreshToken:     cfg.RefreshToken,
		adminKey:         cfg.AdminKey,
		userAgent:        cfg.UserAgent,
		headers:          cfg.Headers,
		logger:           cfg.Logger,
		autoRefreshToken: cfg.AutoRefreshToken,
	}

	// Initialize retry policy. NewRetryPolicy defaults the delay fields
	// (BaseDelay, MaxDelay, Factor) individually, so we must NOT replace the
	// whole struct here: doing so would clobber a caller-provided MaxRetries
	// (e.g. WithRetry(RetryConfig{MaxRetries: 5})) back to the default. The
	// caller-provided MaxRetries is always preserved, including 0 (no retries).
	t.retry = NewRetryPolicy(cfg.Retry)

	// Initialize circuit breaker
	if cfg.CircuitBreaker.Enabled {
		t.circuitBreaker = NewCircuitBreaker(cfg.CircuitBreaker)
	}

	// Initialize token refresher if auto-refresh is enabled and we have an access token
	if cfg.AutoRefreshToken && (cfg.AccessToken != "" || cfg.RefreshToken != "") {
		t.tokenRefresher = NewTokenRefresher(
			cfg.BaseURL,
			cfg.APIKey,
			cfg.RefreshToken,
			cfg.AccessToken,
			cfg.Logger,
		)
	}

	return t
}

// SetAccessToken updates the access token (used for token refresh).
func (t *Transport) SetAccessToken(token string) {
	t.setAccessToken(token)
	if t.tokenRefresher != nil {
		t.tokenRefresher.SetAccessToken(token, 0)
	}
}

// getAccessToken returns the current access token. The refresher holds the
// newest one; a copy of it could be older than what another goroutine just got.
func (t *Transport) getAccessToken() string {
	if t.tokenRefresher != nil {
		if token := t.tokenRefresher.GetAccessToken(); token != "" {
			return token
		}
	}
	t.tokenMu.RLock()
	defer t.tokenMu.RUnlock()
	return t.accessToken
}

// AccessToken returns the access token for a connection that Do does not make
// (the realtime clients), renewed when it has run out or when it is the one the
// server refused. If the API refuses to renew it, that is the error: there is no
// token any more. If it cannot be renewed now, the old one is returned.
func (t *Transport) AccessToken(ctx context.Context, refused string) (string, error) {
	if t.tokenRefresher != nil {
		var err error
		if token := t.getAccessToken(); token != "" && token == refused {
			err = t.tokenRefresher.Renew(ctx, refused)
		} else {
			err = t.tokenRefresher.RefreshIfNeeded(ctx)
		}
		if err != nil {
			t.log("token refresh failed", "error", err)
			if IsAuthenticationError(err) && FromAPI(err) {
				return "", err
			}
		}
	}
	return t.getAccessToken(), ctx.Err()
}

// setAccessToken stores the access token under a write lock.
func (t *Transport) setAccessToken(token string) {
	t.tokenMu.Lock()
	t.accessToken = token
	t.tokenMu.Unlock()
}

// SetRefreshToken updates the refresh token.
func (t *Transport) SetRefreshToken(token string) {
	t.tokenMu.Lock()
	t.refreshToken = token
	t.tokenMu.Unlock()
	if t.tokenRefresher != nil {
		t.tokenRefresher.SetRefreshToken(token)
	}
}

// GetRefreshToken returns the current refresh token, if any.
func (t *Transport) GetRefreshToken() string {
	if t.tokenRefresher != nil {
		if tok := t.tokenRefresher.GetRefreshToken(); tok != "" {
			return tok
		}
	}
	t.tokenMu.RLock()
	defer t.tokenMu.RUnlock()
	return t.refreshToken
}

// Request represents an HTTP request to be made.
type Request struct {
	Method string
	Path   string
	Body   any
	// RawBody, when set, is sent verbatim as the request body (skips JSON marshalling of Body).
	// Useful for webhook ingestion endpoints that require signature verification over the exact bytes.
	RawBody     []byte
	Query       map[string]string
	Headers     map[string]string
	UseAdminKey bool
	Idempotent  bool // If true, can be retried for POST
	// SkipCircuitBreaker sends the request even while the breaker is open and
	// keeps its outcome out of the breaker's accounting. It is for worker acks
	// (complete, fail, heartbeat): they are lease-fenced and idempotent, and
	// dropping a finished job's result because an unrelated call tripped the
	// breaker loses work the server would happily accept.
	SkipCircuitBreaker bool
	// NoRetry sends the request once: no retries or backoff whatever the
	// method and error. A 401 still triggers the single token refresh.
	NoRetry bool
}

// Response represents an HTTP response.
type Response struct {
	StatusCode int
	Body       []byte
	Headers    http.Header
	RequestID  string
}

// verdict is what a call says about the health of the server.
type verdict int

const (
	verdictNone    verdict = iota // nothing: the request was not sent or the caller gave up
	verdictHealthy                // the server answered, even if it refused (4xx, 429)
	verdictFailing                // 5xx, 408, no connection, no answer in time
)

// Do executes an HTTP request with retry and circuit breaker logic.
func (t *Transport) Do(ctx context.Context, req *Request) (*Response, error) {
	// Check circuit breaker
	breaker := t.circuitBreaker
	if req.SkipCircuitBreaker {
		breaker = nil
	}
	if breaker != nil && !breaker.Allow() {
		return nil, NewCircuitBreakerOpenError()
	}

	resp, health, err := t.send(ctx, req)

	// The breaker counts calls, not attempts.
	if breaker != nil {
		switch health {
		case verdictHealthy:
			breaker.RecordSuccess()
		case verdictFailing:
			breaker.RecordFailure()
		default:
			breaker.Release()
		}
	}
	return resp, err
}

// send makes the attempts of one call. The verdict is that of the last attempt
// the server had a chance to answer.
func (t *Transport) send(ctx context.Context, req *Request) (*Response, verdict, error) {
	refreshes := t.tokenRefresher != nil && t.autoRefreshToken && (!req.UseAdminKey || t.adminKey == "")

	// Refresh token proactively if needed
	if refreshes {
		if err := t.tokenRefresher.RefreshIfNeeded(ctx); err != nil {
			t.log("proactive token refresh failed", "error", err)
		}
	}

	var (
		lastErr   error // of the last attempt that was not cut short by the caller
		health    verdict
		refreshed bool
		landed    bool // an attempt may have been carried out although no answer came
		waited    time.Duration
	)
	for attempt := 0; ; {
		token := t.getAccessToken()
		resp, err := t.doOnce(ctx, req, token)
		if err == nil {
			return resp, verdictHealthy, nil
		}

		apiErr, isAPIErr := AsAPIError(err)
		answered := isAPIErr && apiErr.StatusCode > 0
		switch {
		case answered && apiErr.foreign && !isServerTrouble(apiErr.StatusCode):
			health = verdictNone // a proxy, whose backend may be away or not
		case answered && !isServerTrouble(apiErr.StatusCode):
			health = verdictHealthy
		case answered:
			health = verdictFailing
			landed = true
		case ctx.Err() != nil:
			// The caller's own deadline or cancellation says nothing about the
			// server. What an earlier attempt was told is worth more than that.
			return nil, health, gaveUp(lastErr, err)
		case isAPIErr && IsRetryable(err): // no connection, or no answer in time
			health = verdictFailing
			landed = landed || !apiErr.unsent
		default: // the request could not be built
			return nil, health, err
		}
		apiErr.mayHaveLanded = landed
		lastErr = err

		// Check for 401 and try to refresh token (only once)
		if IsAuthenticationError(err) && refreshes && !refreshed {
			refreshed = true
			t.log("received 401, attempting token refresh")
			if refreshErr := t.tokenRefresher.Renew(ctx, token); refreshErr != nil {
				t.log("token refresh failed", "error", refreshErr)
			} else if t.getAccessToken() != "" {
				continue // at once, and not counted as a retry
			}
		}

		if !t.shouldRetry(req, err, attempt) {
			return nil, health, err
		}
		attempt++
		delay, inTime := t.nextRetryDelay(attempt, err, waited)
		if !inTime {
			t.log("not retrying: the server asks for a longer wait", "path", req.Path, "error", err)
			return nil, health, err
		}
		waited += delay
		t.log("retrying request", "attempt", attempt, "delay", delay, "path", req.Path)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, health, gaveUp(lastErr, ctx.Err())
		case <-timer.C:
		}
	}
}

// isServerTrouble reports whether a status says that the server, or something in
// front of it, is failing. 429 does not: a server that counts requests works.
func isServerTrouble(status int) bool {
	return status >= 500 || status == http.StatusRequestTimeout
}

// gaveUp is the error of a call that ended because ctx was done: the last answer
// of the server, if there was one, together with the reason.
func gaveUp(lastErr, reason error) error {
	if lastErr == nil {
		return reason
	}
	return fmt.Errorf("%w (gave up retrying: %w)", lastErr, reason)
}

// doOnce executes a single HTTP request.
func (t *Transport) doOnce(ctx context.Context, req *Request, accessToken string) (*Response, error) {
	// Query parameters travel in req.Query. A "?" or "#" in the path is an id or a
	// name that was not escaped, and would change what the request means.
	if strings.ContainsAny(req.Path, "?#") {
		return nil, invalidPathParameter("path", req.Path, `it may not contain "?" or "#"`)
	}
	// Build URL
	fullURL := t.baseURL + req.Path
	if len(req.Query) > 0 {
		// Properly URL-encode query parameters (important for commas, unicode, spaces, etc.)
		q := url.Values{}
		for k, v := range req.Query {
			q.Set(k, v)
		}
		encoded := q.Encode()
		if encoded != "" {
			fullURL += "?" + encoded
		}
	}

	// Prepare body
	var bodyReader io.Reader
	if req.RawBody != nil {
		bodyReader = bytes.NewReader(req.RawBody)
	} else if req.Body != nil {
		bodyBytes, err := json.Marshal(req.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		bodyReader = bytes.NewReader(bodyBytes)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, fullURL, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	httpReq.Header.Set("User-Agent", t.userAgent)
	httpReq.Header.Set("Accept", "application/json")
	if req.Body != nil || req.RawBody != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	// Set auth header
	if req.UseAdminKey && t.adminKey != "" {
		httpReq.Header.Set("X-Admin-Key", t.adminKey)
	} else if accessToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	} else if t.apiKey != "" {
		// API keys are sent via Bearer token, not X-API-Key header
		httpReq.Header.Set("Authorization", "Bearer "+t.apiKey)
	}

	// Add custom headers from transport config
	for k, v := range t.headers {
		httpReq.Header.Set(k, v)
	}

	// Add request-specific headers
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}

	// Execute request
	t.log("executing request", "method", req.Method, "url", fullURL)
	started := time.Now()
	var connected atomic.Bool
	httpReq = httpReq.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}))
	httpResp, err := t.client.Do(httpReq)
	if err != nil {
		err = t.transportError(ctx, err, started)
		if apiErr, ok := AsAPIError(err); ok {
			apiErr.unsent = !connected.Load()
		}
		return nil, err
	}
	defer httpResp.Body.Close()

	// Read body. If it breaks off, the status of an error answer still counts.
	body, err := io.ReadAll(httpResp.Body)
	if err != nil && httpResp.StatusCode < 400 {
		return nil, t.transportError(ctx, fmt.Errorf("failed to read response body: %w", err), started)
	}

	resp := &Response{
		StatusCode: httpResp.StatusCode,
		Body:       body,
		Headers:    httpResp.Header,
		RequestID:  httpResp.Header.Get("X-Request-ID"),
	}

	t.log("received response", "status", resp.StatusCode, "request_id", resp.RequestID)

	// Check for errors
	if target := RedirectTarget(httpResp); target != "" {
		return nil, &APIError{
			StatusCode: resp.StatusCode,
			Code:       CodeRedirect,
			Message:    fmt.Sprintf("the server redirects to %s; redirects are not followed, correct the base URL", target),
			RequestID:  resp.RequestID,
			RawBody:    body,
			foreign:    !isFromAPI(httpResp.Header, body),
		}
	}
	if httpResp.StatusCode >= 400 {
		return nil, ParseErrorFromResponse(httpResp.StatusCode, body, httpResp.Header)
	}
	if strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/html") {
		// The API has no web pages: this is a proxy's maintenance page, or a base URL
		// that points to a website. Nobody has done what was asked.
		return nil, NewNetworkError(fmt.Errorf("status %d with a web page instead of an answer of the API; "+
			"check the base URL if it stays that way", resp.StatusCode))
	}

	return resp, nil
}

// transportError says why no complete answer arrived: the caller canceled, a
// deadline passed (the caller's or the client's own timeout), or the network
// failed.
func (t *Transport) transportError(ctx context.Context, err error, started time.Time) error {
	elapsed := time.Since(started).Round(time.Millisecond)
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.Canceled) {
			return fmt.Errorf("request canceled: %w", ctxErr)
		}
		return NewTimeoutError(elapsed, ctxErr)
	}
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		if t.client.Timeout > 0 && elapsed > t.client.Timeout {
			elapsed = t.client.Timeout
		}
		// The client's own timeout is a NetworkError by type, for the programs that
		// look for one, and a TimeoutError for errors.As.
		return NewNetworkError(NewTimeoutError(elapsed, err))
	}
	return NewNetworkError(err)
}

// nextRetryDelay computes the wait before the given retry attempt (1-based):
// exponential backoff, or as long as the server asked for with Retry-After if
// that is longer. All waits of a call together stay under MaxRetries * MaxDelay.
// A server that asks for more gets no early retry it said it would refuse:
// inTime is false and the caller gets the error now.
func (t *Transport) nextRetryDelay(attempt int, lastErr error, waited time.Duration) (delay time.Duration, inTime bool) {
	delay = t.retry.Delay(attempt - 1)
	apiErr, ok := AsAPIError(lastErr)
	if !ok || apiErr.RetryAfter <= delay {
		return delay, true
	}
	budget := time.Duration(t.retry.MaxRetries)*t.retry.MaxDelay - waited
	return apiErr.RetryAfter, apiErr.RetryAfter <= budget
}

// shouldRetry determines if a request should be retried.
func (t *Transport) shouldRetry(req *Request, err error, attempt int) bool {
	if req.NoRetry || attempt >= t.retry.MaxRetries {
		return false
	}

	// Don't retry non-idempotent requests unless explicitly marked
	if req.Method == http.MethodPost && !req.Idempotent {
		return false
	}

	// Retry based on error type
	return IsRetryable(err)
}

// log logs a debug message.
func (t *Transport) log(msg string, keysAndValues ...any) {
	if t.logger != nil {
		t.logger.Debug(msg, keysAndValues...)
	}
}

// JSON decodes a response body into a target value.
func JSON[T any](resp *Response) (*T, error) {
	if len(resp.Body) == 0 {
		return nil, nil
	}
	var result T
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return &result, nil
}

// JSONArray decodes a response body into a slice.
func JSONArray[T any](resp *Response) ([]T, error) {
	if len(resp.Body) == 0 {
		return nil, nil
	}
	var result []T
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	return result, nil
}
