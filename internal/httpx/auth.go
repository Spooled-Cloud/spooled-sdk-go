package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// TokenRefresher handles automatic token refresh.
type TokenRefresher struct {
	mu         sync.Mutex
	inProgress *refresh // nil when no refresh is running

	baseURL      string
	apiKey       string
	refreshToken string
	accessToken  string
	expiresAt    time.Time

	client *http.Client
	logger Logger
}

// refresh is one refresh in progress. err may be read once done is closed.
type refresh struct {
	done chan struct{}
	err  error
}

// NewTokenRefresher creates a new token refresher.
func NewTokenRefresher(baseURL, apiKey, refreshToken, accessToken string, logger Logger) *TokenRefresher {
	return &TokenRefresher{
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		apiKey:       apiKey,
		refreshToken: refreshToken,
		accessToken:  accessToken,
		client:       &http.Client{Timeout: 30 * time.Second, CheckRedirect: RefuseRedirect},
		logger:       logger,
	}
}

// SetAccessToken updates the access token.
func (tr *TokenRefresher) SetAccessToken(token string, expiresIn int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.accessToken = token
	if expiresIn > 0 {
		// Set expiry with some buffer (refresh 1 minute before actual expiry)
		tr.expiresAt = time.Now().Add(time.Duration(expiresIn-60) * time.Second)
	} else {
		tr.expiresAt = time.Time{} // unknown; the old token's expiry says nothing about this one
	}
}

// SetRefreshToken updates the refresh token.
func (tr *TokenRefresher) SetRefreshToken(token string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.refreshToken = token
}

// GetRefreshToken returns the current refresh token.
func (tr *TokenRefresher) GetRefreshToken() string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.refreshToken
}

// GetAccessToken returns the current access token.
func (tr *TokenRefresher) GetAccessToken() string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.accessToken
}

// NeedsRefresh returns true if the token needs to be refreshed.
func (tr *TokenRefresher) NeedsRefresh() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.accessToken == "" {
		return false
	}
	if tr.expiresAt.IsZero() {
		return false
	}
	return time.Now().After(tr.expiresAt)
}

// RefreshIfNeeded refreshes the token if it's expired or about to expire.
// Uses single-flight to prevent multiple concurrent refreshes.
func (tr *TokenRefresher) RefreshIfNeeded(ctx context.Context) error {
	if !tr.NeedsRefresh() {
		return nil
	}
	return tr.Refresh(ctx)
}

// Refresh performs a token refresh with single-flight coordination.
// Only one goroutine will actually perform the refresh; others will wait for it.
func (tr *TokenRefresher) Refresh(ctx context.Context) error {
	return tr.refreshUnless(ctx, func() bool { return !tr.needsRefreshLocked() && tr.accessToken != "" })
}

// ForceRefresh performs a token refresh regardless of expiry status.
func (tr *TokenRefresher) ForceRefresh(ctx context.Context) error {
	return tr.refreshUnless(ctx, func() bool { return false })
}

// Renew replaces an access token the server refused. If it was replaced in the
// meantime, there is nothing to do.
func (tr *TokenRefresher) Renew(ctx context.Context, refused string) error {
	return tr.refreshUnless(ctx, func() bool { return tr.accessToken != "" && tr.accessToken != refused })
}

// refreshUnless refreshes the token unless fresh (called with the lock held)
// says that there is no need to. Callers that arrive during a refresh wait for
// it and share its result, the error included: one that was told nil after a
// failed refresh repeated its request with the token that had just been refused.
func (tr *TokenRefresher) refreshUnless(ctx context.Context, fresh func() bool) error {
	for {
		tr.mu.Lock()
		if running := tr.inProgress; running != nil {
			tr.mu.Unlock()
			select {
			case <-running.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			// The goroutine that refreshed may have been canceled. That is its
			// caller's business, not ours.
			if errors.Is(running.err, context.Canceled) || errors.Is(running.err, context.DeadlineExceeded) {
				if ctx.Err() == nil {
					continue
				}
			}
			return running.err
		}
		if fresh() {
			tr.mu.Unlock()
			return nil
		}
		mine := &refresh{done: make(chan struct{})}
		tr.inProgress = mine
		refreshToken, apiKey := tr.refreshToken, tr.apiKey
		tr.mu.Unlock()

		var err error
		switch {
		case refreshToken != "":
			err = tr.refreshWithToken(ctx, refreshToken)
		case apiKey != "":
			err = tr.refreshWithAPIKey(ctx, apiKey)
		default:
			err = fmt.Errorf("no refresh token or API key available")
		}

		tr.mu.Lock()
		mine.err = err
		tr.inProgress = nil
		tr.mu.Unlock()
		close(mine.done)
		return err
	}
}

// needsRefreshLocked returns true if the token needs refresh (must be called with lock held).
func (tr *TokenRefresher) needsRefreshLocked() bool {
	if tr.accessToken == "" {
		return false
	}
	if tr.expiresAt.IsZero() {
		return false
	}
	return time.Now().After(tr.expiresAt)
}

// refreshWithToken refreshes using a refresh token.
func (tr *TokenRefresher) refreshWithToken(ctx context.Context, refreshToken string) error {
	tr.log("refreshing token using refresh_token")

	body, err := json.Marshal(map[string]string{"refresh_token": refreshToken})
	if err != nil {
		return fmt.Errorf("failed to encode refresh request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		tr.baseURL+"/api/v1/auth/refresh",
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create refresh request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := tr.client.Do(req)
	if err != nil {
		return fmt.Errorf("refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// If refresh token is invalid, try API key if available
		if resp.StatusCode == http.StatusUnauthorized && tr.apiKey != "" {
			return tr.refreshWithAPIKey(ctx, tr.apiKey)
		}
		return fmt.Errorf("refresh failed with status %d: %w", resp.StatusCode, answerError(resp))
	}

	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("failed to decode refresh response: %w", err)
	}

	tr.SetAccessToken(result.AccessToken, result.ExpiresIn)
	tr.log("token refreshed successfully", "expires_in", result.ExpiresIn)

	return nil
}

// refreshWithAPIKey performs a fresh login using the API key.
func (tr *TokenRefresher) refreshWithAPIKey(ctx context.Context, apiKey string) error {
	tr.log("refreshing token using api_key (re-login)")

	body, err := json.Marshal(map[string]string{"api_key": apiKey})
	if err != nil {
		return fmt.Errorf("failed to encode login request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		tr.baseURL+"/api/v1/auth/login",
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create login request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := tr.client.Do(req)
	if err != nil {
		return fmt.Errorf("login request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login failed with status %d: %w", resp.StatusCode, answerError(resp))
	}

	var result struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("failed to decode login response: %w", err)
	}

	tr.SetAccessToken(result.AccessToken, result.ExpiresIn)
	tr.SetRefreshToken(result.RefreshToken)
	tr.log("re-login successful", "expires_in", result.ExpiresIn)

	return nil
}

func answerError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return ParseErrorFromResponse(resp.StatusCode, body, resp.Header)
}

// log logs a debug message.
func (tr *TokenRefresher) log(msg string, keysAndValues ...any) {
	if tr.logger != nil {
		tr.logger.Debug(msg, keysAndValues...)
	}
}
