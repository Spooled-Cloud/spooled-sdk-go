package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// answers serves the given statuses one after the other, the last one forever.
// Status 0 leaves the request without an answer until the client goes away.
func answers(t *testing.T, headers map[string]string, statuses ...int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(requests.Add(1))
		status := statuses[min(n, len(statuses))-1]
		if status == 0 {
			select {
			case <-r.Context().Done():
			case <-stop:
			}
			return
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"code":"SOME_CODE","message":"told by the server"}`))
	}))
	t.Cleanup(func() { close(stop); server.Close() })
	return server, &requests
}

func get(path string) *Request  { return &Request{Method: http.MethodGet, Path: path} }
func post(path string) *Request { return &Request{Method: http.MethodPost, Path: path} }

func TestRetry_NegativeMaxRetriesMeansNoRetries(t *testing.T) {
	server, requests := answers(t, nil, http.StatusServiceUnavailable)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: RetryConfig{MaxRetries: -1, BaseDelay: -1, MaxDelay: -1, Factor: -1}})
	resp, err := transport.Do(context.Background(), &Request{Method: http.MethodDelete, Path: "/x"})
	if err == nil || resp != nil || requests.Load() != 1 {
		t.Errorf("response = %v, error = %v, requests = %d; want the 503 after one request", resp, err, requests.Load())
	}
}

func TestDeadline_KeepsTheServersAnswerAndCountsIt(t *testing.T) {
	server, _ := answers(t, nil, http.StatusServiceUnavailable)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k",
		Retry:          RetryConfig{MaxRetries: 3, BaseDelay: 10 * time.Second},
		CircuitBreaker: CircuitBreakerConfig{Enabled: true, FailureThreshold: 3, SuccessThreshold: 1, Timeout: time.Hour}})
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_, err := transport.Do(ctx, get("/x"))
		cancel()
		var serverErr *ServerError
		if !errors.As(err, &serverErr) || serverErr.Code != "SOME_CODE" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the server's 503 together with the deadline", err)
		}
	}
	if state := transport.circuitBreaker.State(); state != CircuitOpen {
		t.Errorf("breaker = %v after 3 calls that met a 503, want open", state)
	}
}

// The deadline a caller sets for itself, or its cancellation, says nothing about
// the server.
func TestCallerGivingUp_IsNoVerdictOnTheServer(t *testing.T) {
	server, _ := answers(t, nil, 0)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: RetryConfig{MaxRetries: 0},
		CircuitBreaker: CircuitBreakerConfig{Enabled: true, FailureThreshold: 2, SuccessThreshold: 1, Timeout: time.Millisecond}})
	short := func(end func() (context.Context, context.CancelFunc)) error {
		ctx, cancel := end()
		defer cancel()
		_, err := transport.Do(ctx, post("/x"))
		return err
	}
	deadline := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), 30*time.Millisecond)
	}
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		return ctx, cancel
	}
	for i := 0; i < 3; i++ {
		_ = short(deadline)
		_ = short(canceled)
	}
	if state := transport.circuitBreaker.State(); state != CircuitClosed {
		t.Errorf("breaker = %v, want closed: only callers gave up", state)
	}

	// Half-open, such a call gives its place back and closes nothing.
	transport.circuitBreaker.RecordFailure()
	transport.circuitBreaker.RecordFailure()
	time.Sleep(5 * time.Millisecond)
	for i := 0; i < 3; i++ {
		if err := short(canceled); errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("probe %d was refused: the canceled one before it still holds the place", i)
		}
		if state := transport.circuitBreaker.State(); state != CircuitHalfOpen {
			t.Fatalf("breaker = %v after a canceled probe, want half-open", state)
		}
	}
}

func TestRateLimit_IsNotAnOutage(t *testing.T) {
	server, requests := answers(t, nil, http.StatusTooManyRequests)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: RetryConfig{MaxRetries: 0},
		CircuitBreaker: CircuitBreakerConfig{Enabled: true, FailureThreshold: 2, SuccessThreshold: 1, Timeout: time.Hour}})
	for i := 0; i < 5; i++ {
		if _, err := transport.Do(context.Background(), get("/x")); !IsRateLimitError(err) {
			t.Fatalf("call %d: %v, want the 429", i, err)
		}
	}
	if requests.Load() != 5 {
		t.Errorf("requests = %d, want 5", requests.Load())
	}
}

func TestTimeout_AndCancellationHaveTheirOwnErrors(t *testing.T) {
	server, _ := answers(t, nil, 0)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Timeout: 80 * time.Millisecond, Retry: RetryConfig{MaxRetries: 0}})
	var timeoutErr *TimeoutError
	var networkErr *NetworkError

	// Programs look for the client's own timeout as a NetworkError, in a type switch
	// too. It says as well that it is a timeout.
	_, err := transport.Do(context.Background(), get("/x"))
	if _, ok := err.(*NetworkError); !ok || !errors.As(err, &timeoutErr) || !IsRetryable(err) || !strings.Contains(err.Error(), "80ms") {
		t.Errorf("client timeout: %T %v, want a retryable NetworkError that wraps a TimeoutError", err, err)
	}
	if apiErr, _ := AsAPIError(err); apiErr == nil || apiErr.Code != "network_error" {
		t.Errorf("client timeout: code of %+v, want network_error", apiErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = transport.Do(ctx, post("/x"))
	if !errors.As(err, &timeoutErr) || errors.As(err, &networkErr) || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "80ms") {
		t.Errorf("caller's deadline: %T %v, want a TimeoutError that does not blame the client timeout", err, err)
	}

	for _, req := range []*Request{get("/x"), post("/x")} {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancel)
		_, err = transport.Do(ctx, req)
		if !errors.Is(err, context.Canceled) || errors.As(err, &timeoutErr) || IsRetryable(err) {
			t.Errorf("canceled %s: %T %v, want context.Canceled, not retryable", req.Method, err, err)
		}
	}
}

// Followed, a redirect turned a POST or DELETE into a GET that looked like a
// success, and gave the admin key and the webhook token to the other host.
func TestRedirect_IsAnErrorAndNotFollowed(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path+"?token=secret", status)
		}))
		transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", AdminKey: "admin", Retry: fastRetry(2)})
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			_, err := transport.Do(context.Background(), &Request{Method: method, Path: "/x", UseAdminKey: true})
			apiErr, ok := AsAPIError(err)
			if !ok || apiErr.Code != "REDIRECT" || apiErr.StatusCode != status ||
				!strings.Contains(apiErr.Message, other.URL+"/x") || strings.Contains(apiErr.Message, "secret") {
				t.Errorf("%s answered with %d: %v, want an error that names %s/x", method, status, err, other.URL)
			}
		}
		server.Close()
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the other host got %d requests", n)
	}
}

func TestRetryAfter_IsHonoredOn429And503(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		server, requests := answers(t, map[string]string{"Retry-After": "1"}, status, http.StatusOK)
		transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond, MaxDelay: 500 * time.Millisecond}})
		started := time.Now()
		if _, err := transport.Do(context.Background(), get("/x")); err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		if waited := time.Since(started); waited < time.Second || requests.Load() != 2 {
			t.Errorf("%d: %d requests, the retry came after %v; the server asked for 1s", status, requests.Load(), waited)
		}
	}
}

func TestRetryAfter_TooLongEndsTheCallAtOnce(t *testing.T) {
	server, requests := answers(t, map[string]string{"Retry-After": "3600"}, http.StatusTooManyRequests)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: fastRetry(3)})
	_, err := transport.Do(context.Background(), get("/x"))
	var limited *RateLimitError
	if !errors.As(err, &limited) || limited.RetryAfter != time.Hour || requests.Load() != 1 {
		t.Errorf("error = %v after %d requests, want the 429 with its Retry-After after one", err, requests.Load())
	}
}

func TestParseRetryAfter(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, " 7 ": 7 * time.Second, "-5": 0, "soon": 0,
		"99999999999999": 365 * 24 * time.Hour, "Mon, 02 Jan 2006 15:04:05 GMT": 0,
	} {
		if got := parseRetryAfter(value); got != want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", value, got, want)
		}
	}
	soon := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
	if got := parseRetryAfter(soon); got < 50*time.Second || got > time.Minute {
		t.Errorf("parseRetryAfter(a date in one minute) = %v", got)
	}
}

func TestRetryPolicy_JitterStaysUnderMaxDelay(t *testing.T) {
	policy := NewRetryPolicy(RetryConfig{BaseDelay: time.Second, MaxDelay: 2 * time.Second, Factor: 2, Jitter: true})
	for i := 0; i < 1000; i++ {
		if delay := policy.Delay(i % 8); delay > 2*time.Second || delay <= 0 {
			t.Fatalf("delay = %v, over MaxDelay (2s)", delay)
		}
	}
}

func TestIsRetryable_LooksThroughWrappedErrors(t *testing.T) {
	quota := &RateLimitError{APIError: &APIError{StatusCode: 429}, Quota: &QuotaInfo{}}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"network", NewNetworkError(errors.New("reset")), true},
		{"timeout", NewTimeoutError(time.Second, context.DeadlineExceeded), true},
		{"server", &ServerError{APIError: &APIError{StatusCode: 503}}, true},
		{"rate limit", &RateLimitError{APIError: &APIError{StatusCode: 429}}, true},
		{"plan quota", quota, false},
		{"open breaker", NewCircuitBreakerOpenError(), false},
		{"not found", &NotFoundError{APIError: &APIError{StatusCode: 404}}, false},
	} {
		if got, wrapped := IsRetryable(tc.err), IsRetryable(fmt.Errorf("failed to register worker: %w", tc.err)); got != tc.want || wrapped != tc.want {
			t.Errorf("%s: %v, wrapped %v; want %v", tc.name, got, wrapped, tc.want)
		}
	}
}

func TestCircuitBreakerOpenError_MatchesTheSentinel(t *testing.T) {
	if !errors.Is(fmt.Errorf("wrapped: %w", NewCircuitBreakerOpenError()), ErrCircuitOpen) {
		t.Error("errors.Is(err, ErrCircuitOpen) = false")
	}
}

func TestRefresh_AFailureIsSharedByEveryoneWhoWaits(t *testing.T) {
	const callers = 10
	var gets, refreshes atomic.Int32
	all := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/refresh" {
			refreshes.Add(1)
			<-all
			time.Sleep(100 * time.Millisecond) // the others reach the refresh too
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if gets.Add(1) == callers {
			close(all)
		}
		<-all
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	transport := NewTransport(Config{BaseURL: server.URL, AccessToken: "old", RefreshToken: "r", AutoRefreshToken: true})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := transport.Do(context.Background(), get("/x")); !IsAuthenticationError(err) {
				t.Errorf("error = %v, want the 401", err)
			}
		}()
	}
	wg.Wait()
	if n := gets.Load(); n != callers {
		t.Errorf("%d requests for %d callers: the token that was refused was sent again", n, callers)
	}
}

func TestRefresh_AWaiterOutlivesACanceledRefresh(t *testing.T) {
	var refreshes atomic.Int32
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // or the server does not notice that the client left
		if refreshes.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"new","expires_in":3600}`))
	}))
	defer server.Close()
	tr := NewTokenRefresher(server.URL, "", "r", "old", nil)
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- tr.ForceRefresh(ctx) }()
	<-started
	second := make(chan error, 1)
	go func() { second <- tr.Renew(context.Background(), "old") }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("first = %v, want canceled", err)
	}
	if err := <-second; err != nil || tr.GetAccessToken() != "new" {
		t.Errorf("second = %v, token %q; want its own refresh", err, tr.GetAccessToken())
	}
}

func TestRefresh_EncodesCredentials(t *testing.T) {
	const token = `a"b\c`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["refresh_token"] != token {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"new","expires_in":3600}`))
	}))
	defer server.Close()
	if err := NewTokenRefresher(server.URL, "", token, "old", nil).ForceRefresh(context.Background()); err != nil {
		t.Error(err)
	}
}

func TestErrorAnswer_CountsAlsoWhenItsBodyBreaksOff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"code":`))
	}))
	defer server.Close()
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: fastRetry(2)})
	_, err := transport.Do(context.Background(), get("/x"))
	var forbidden *AuthorizationError
	if !errors.As(err, &forbidden) {
		t.Errorf("error = %T %v, want the 403", err, err)
	}
}

func TestMayHaveLanded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		want     bool
	}{
		{"first attempt", []int{404}, false},
		{"after a bad gateway", []int{502, 404}, true},
		{"after no answer", []int{0, 409}, true},
		{"after a rate limit", []int{429, 404}, false},
		{"an outage", []int{503}, true},
		{"a rate limit", []int{429}, false},
	} {
		server, _ := answers(t, nil, tc.statuses...)
		transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Timeout: 200 * time.Millisecond, Retry: fastRetry(3)})
		_, err := transport.Do(context.Background(), &Request{Method: http.MethodPost, Path: "/x", Idempotent: true})
		if got := MayHaveLanded(fmt.Errorf("wrapped: %w", err)); got != tc.want {
			t.Errorf("%s: MayHaveLanded = %v, want %v (%v)", tc.name, got, tc.want, err)
		}
	}
}

// A request that found no connection was not carried out, whatever comes next.
func TestMayHaveLanded_NotAfterARefusedConnection(t *testing.T) {
	server, _ := answers(t, nil, http.StatusConflict)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: fastRetry(3)})
	var dials atomic.Int32
	transport.client.Transport = &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) <= 2 {
			address = "127.0.0.1:1" // nobody listens there
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	_, err := transport.Do(context.Background(), &Request{Method: http.MethodPost, Path: "/x", Idempotent: true})
	if apiErr, ok := AsAPIError(err); !ok || apiErr.StatusCode != http.StatusConflict || dials.Load() != 3 {
		t.Fatalf("error = %v after %d dials, want the 409 of the third", err, dials.Load())
	}
	if MayHaveLanded(err) {
		t.Error("a refused connection was taken for a request that may have been carried out")
	}
}

func TestPath_AnUnescapedQueryIsRefused(t *testing.T) {
	server, requests := answers(t, nil, http.StatusOK)
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k"})
	if _, err := transport.Do(context.Background(), get("/api/v1/jobs/x?y=1")); !IsValidationError(err) || requests.Load() != 0 {
		t.Errorf("error = %v, requests = %d; want a ValidationError and none", err, requests.Load())
	}
}

// A connection that is about to be opened with an access token has to know whether
// the token cannot be renewed now, or never again.
func TestAccessToken_ARefusedRenewalIsAnError(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		refused bool
	}{
		"revoked":        {401, `{"code":"UNAUTHORIZED","message":"Session is revoked"}`, true},
		"away":           {502, "<html>", false},
		"a proxy's 401":  {401, "<html>", false},
		"asked to often": {429, `{"code":"RATE_LIMIT_EXCEEDED","message":"slow down"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			transport := NewTransport(Config{BaseURL: server.URL, AccessToken: "old", RefreshToken: "r", AutoRefreshToken: true})
			token, err := transport.AccessToken(context.Background(), "old")
			if tc.refused {
				if !IsAuthenticationError(err) || !strings.Contains(err.Error(), "revoked") {
					t.Errorf("token = %q, error = %v; want the server's refusal", token, err)
				}
			} else if err != nil || token != "old" {
				t.Errorf("token = %q, error = %v; want the old one: the next attempt may renew it", token, err)
			}
		})
	}
}

// While the backend restarts, the proxy in front of it answers for it: with a 404
// or a web page. That says nothing about the job or the id that was asked for.
func TestProxyAnswer_IsAnOutage(t *testing.T) {
	type reply struct {
		status      int
		contentType string
		body        string
		version     string // the X-Api-Version header
	}
	noRoute := reply{404, "text/plain", "404 page not found\n", ""}
	forbidden := reply{403, "text/html", "<html>Forbidden</html>", ""}
	gateway := reply{404, "application/json", `{"code":404,"message":"no Route matched with those values"}`, ""}
	page := reply{200, "text/html; charset=utf-8", "<html>We will be back soon</html>", ""}
	job := reply{200, "application/json", `{"id":"j"}`, ""}
	unknown := reply{404, "application/json", `{"code":"NOT_FOUND","message":"Resource not found"}`, ""}
	older := reply{404, "text/plain", "Schedule not found", "v1"}
	ack := &Request{Method: http.MethodPost, Path: "/x", Idempotent: true}
	for name, tc := range map[string]struct {
		req      *Request
		replies  []reply
		requests int32
		notFound bool // the error at the end
		retry    bool // what IsRetryable says about it
	}{
		"no route, then the job":   {get("/x"), []reply{noRoute, noRoute, job}, 3, false, false},
		"a page, then the job":     {ack, []reply{page, page, job}, 3, false, false},
		"no route for long":        {get("/x"), []reply{noRoute}, 4, true, true},
		"no route for a create":    {post("/x"), []reply{noRoute}, 1, true, true},
		"forbidden, then the job":  {get("/x"), []reply{forbidden, gateway, job}, 3, false, false},
		"the API knows no such id": {get("/x"), []reply{unknown}, 1, true, false},
		"an older API's bare text": {get("/x"), []reply{older}, 1, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				r := tc.replies[min(int(requests.Add(1)), len(tc.replies))-1]
				w.Header().Set("Content-Type", r.contentType)
				if r.version != "" {
					w.Header().Set("X-Api-Version", r.version)
				}
				w.WriteHeader(r.status)
				_, _ = w.Write([]byte(r.body))
			}))
			defer server.Close()
			transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k", Retry: RetryConfig{MaxRetries: 3, BaseDelay: time.Millisecond}})
			resp, err := transport.Do(context.Background(), tc.req)
			if requests.Load() != tc.requests {
				t.Errorf("%d requests, want %d", requests.Load(), tc.requests)
			}
			if !tc.notFound {
				if err != nil || string(resp.Body) != job.body {
					t.Errorf("response = %+v, error = %v; want the job", resp, err)
				}
				return
			}
			if !IsNotFoundError(err) || IsRetryable(err) != tc.retry {
				t.Errorf("error = %v (retryable: %v), want a NotFoundError (retryable: %v)", err, IsRetryable(err), tc.retry)
			}
		})
	}
}

// Older servers answer some lookups with a bare 404. Asking for things that do not
// exist must not cut a program off from the API.
func TestCircuitBreaker_ABareNotFoundIsNoFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	transport := NewTransport(Config{BaseURL: server.URL, APIKey: "k",
		CircuitBreaker: CircuitBreakerConfig{Enabled: true, FailureThreshold: 2, SuccessThreshold: 1, Timeout: time.Hour}})
	for i := range 5 {
		if _, err := transport.Do(context.Background(), get("/x")); !IsNotFoundError(err) {
			t.Fatalf("call %d: %v, want the 404", i+1, err)
		}
	}
}
