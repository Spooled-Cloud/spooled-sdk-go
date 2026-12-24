package realtime

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

func bearer(r *http.Request) string {
	if token := r.URL.Query().Get("token"); token != "" {
		return token
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func TestTokenSource_IsAskedForEveryConnection(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		var valid atomic.Value
		valid.Store("first")
		s := newStream(t, func(_ int, r *http.Request) int {
			if bearer(r) != valid.Load() {
				return http.StatusUnauthorized
			}
			return 0
		}, func(n int, r *http.Request, _ func(string)) {
			if n == 1 {
				valid.Store("second") // the first token has expired by the time of the reconnect
				return
			}
			<-r.Context().Done()
		})
		opts := s.options()
		opts.Token = "ignored"
		current := "first"
		var refusals atomic.Int32
		opts.TokenSource = func(_ context.Context, refused string) (string, error) {
			if refused == current {
				refusals.Add(1)
				current = valid.Load().(string)
			}
			return current, nil
		}
		c := create(opts)
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.Disconnect()
		eventually(t, "a connection with the renewed token", func() bool { return s.requests.Load() == 3 && c.State() == StateConnected })
		if refusals.Load() != 1 {
			t.Errorf("the token was renewed %d times, want 1", refusals.Load())
		}
	})
}

func TestToken_AnExpiredOneFallsBackToTheAPIKey(t *testing.T) {
	s := newStream(t, func(_ int, r *http.Request) int {
		if bearer(r) != "sp_live_key" {
			return http.StatusUnauthorized
		}
		return 0
	}, holdOpen)
	opts := s.options()
	opts.Token, opts.APIKey = "expired", "sp_live_key"
	c := NewSSEClient(opts)
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	if n := s.requests.Load(); n != 2 {
		t.Errorf("requests = %d, want 2", n)
	}
}

func TestToken_ARefusedCredentialIsNotSentTwice(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(int, *http.Request) int { return http.StatusUnauthorized }, holdOpen)
		opts := s.options()
		opts.DisableAutoReconnect = true
		c := create(opts)
		if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "401") {
			t.Errorf("Connect = %v, want the 401", err)
		}
		if n := s.requests.Load(); n != 1 {
			t.Errorf("requests = %d, want 1", n)
		}
	})
}

// A token that cannot be renewed because the login is away for a moment is no reason
// to give up. One that the API refuses to renew is.
func TestTokenSource_ThatIsRefusedEndsTheClient(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, func(int, *http.Request, func(string)) {})
		opts := s.options()
		var calls atomic.Int32
		opts.TokenSource = func(context.Context, string) (string, error) {
			switch n := calls.Add(1); {
			case n == 1:
				return "first", nil
			case n <= 5:
				return "", httpx.ParseErrorFromResponse(502, []byte("<html>"), nil)
			default:
				return "", httpx.ParseErrorFromResponse(401, []byte(`{"code":"UNAUTHORIZED","message":"revoked"}`), nil)
			}
		}
		c := create(opts)
		failures := make(chan *Event, 10)
		c.OnEvent(func(e *Event) { failures <- e })
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		eventually(t, "the client to give up", func() bool { return c.State() == StateDisconnected })
		if e := <-failures; e.Type != EventError || !strings.Contains(string(e.Data), "revoked") {
			t.Errorf("event = %s %s, want the reason", e.Type, e.Data)
		}
		if n := calls.Load(); n != 6 {
			t.Errorf("the source was asked %d times, want 6", n)
		}
	})
}

// A proxy whose backend restarts refuses everything. A login for each of these
// answers would use up the budget for logins.
func TestWebSocket_AProxysRefusalCausesNoLogin(t *testing.T) {
	var logins, dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/auth/login") {
			logins.Add(1)
			fmt.Fprintf(w, `{"access_token":"token-%d"}`, logins.Load())
			return
		}
		dials.Add(1)
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	c := NewWebSocketClient(ConnectionOptions{BaseURL: server.URL, WSURL: "ws" + strings.TrimPrefix(server.URL, "http"), APIKey: "k"})
	for range 3 {
		if err := c.Connect(); err == nil {
			t.Fatal("Connect succeeded")
		}
	}
	if logins.Load() != 1 || dials.Load() != 3 {
		t.Errorf("logins = %d, dials = %d; want 1, 3", logins.Load(), dials.Load())
	}
}

func TestSSE_AProxysAnswerDoesNotEndAJobStream(t *testing.T) {
	s := newStream(t, func(n int, _ *http.Request) int {
		if n > 1 && n < 5 {
			return []int{http.StatusNotFound, http.StatusBadRequest, http.StatusBadGateway}[n-2]
		}
		return 0
	}, func(n int, _ *http.Request, send func(string)) {
		if n > 1 {
			send(`{"type":"JobStatusChange","data":{"job_id":"j1","queue_name":"q","old_status":"","new_status":"completed"}}`)
		}
	})
	s.proxied = true
	c := NewSSEClient(s.options())
	done := make(chan string, 1)
	c.OnJobEvent(EventJobStatusChanged, func(e *JobEvent) { done <- e.Status })
	var failures atomic.Int32
	c.OnEvent(func(e *Event) {
		if e.Type == EventError {
			failures.Add(1)
		}
	})
	if err := c.ConnectToJob("j1"); err != nil {
		t.Fatalf("connect: %v", err)
	}
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatalf("the stream ended after %d attempts, although only a proxy had answered", s.requests.Load())
	}
	eventually(t, "the end of the stream", func() bool { return c.State() == StateDisconnected })
	time.Sleep(20 * time.Millisecond)
	if n := failures.Load(); n != 0 {
		t.Errorf("%d error events for a job that reached its end", n)
	}
}

func TestSSE_AWebPageIsNoStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>We will be back soon</html>")
	}))
	defer server.Close()
	c := NewSSEClient(ConnectionOptions{BaseURL: server.URL, Token: "t"})
	if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "web page") {
		t.Errorf("Connect = %v, want an error", err)
	}
}

func TestSSE_ConnectToJobEndsWithTheJob(t *testing.T) {
	s := newStream(t, nil, func(n int, _ *http.Request, send func(string)) {
		if n == 1 { // the connection drops while the job runs
			send(`{"type":"JobStatusChange","data":{"job_id":"j1","queue_name":"q","old_status":"","new_status":"processing"}}`)
			return
		}
		send(`{"type":"JobStatusChange","data":{"job_id":"j1","queue_name":"q","old_status":"","new_status":"completed"}}`)
	})
	c := NewSSEClient(s.options())
	statuses := make(chan string, 10)
	c.OnJobEvent(EventJobStatusChanged, func(e *JobEvent) { statuses <- e.Status })
	if err := c.ConnectToJob("j1"); err != nil {
		t.Fatalf("connect: %v", err)
	}
	eventually(t, "the end of the stream", func() bool { return c.State() == StateDisconnected })
	if s.urls[0] != "/api/v1/events/jobs/j1" || s.requests.Load() != 2 {
		t.Errorf("requests = %v", s.urls)
	}
	if first, second := <-statuses, <-statuses; first != "processing" || second != "completed" {
		t.Errorf("statuses = %s, %s", first, second)
	}
}

func TestSSE_ConnectToJobRefusesWhatIsNotAJob(t *testing.T) {
	s := newStream(t, func(int, *http.Request) int { return http.StatusNotFound }, holdOpen)
	c := NewSSEClient(s.options())
	if err := c.ConnectToJob("../queues/q"); !httpx.IsValidationError(err) {
		t.Errorf("error = %v, want a ValidationError", err)
	}
	if n := s.requests.Load(); n != 0 {
		t.Errorf("%d requests for a bad id", n)
	}
	if err := c.ConnectToJob("gone"); err == nil || c.State() != StateDisconnected {
		t.Errorf("error = %v, state = %s; want the 404 and disconnected", err, c.State())
	}
}

func TestSSE_ConnectToQueueDeliversItsCounts(t *testing.T) {
	s := newStream(t, nil, func(_ int, r *http.Request, send func(string)) {
		send(`{"type":"QueueStats","data":{"queue_name":"a b","pending":3,"processing":2,"completed":7,"failed":1,"timestamp":"2026-12-24T10:00:00Z"}}`)
		<-r.Context().Done()
	})
	c := NewSSEClient(s.options())
	got := make(chan QueueEvent, 1)
	c.OnQueueEvent(EventQueueStats, func(e *QueueEvent) { got <- *e })
	if err := c.ConnectToQueue("a b"); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	if e := <-got; e.Pending != 3 || e.Processing != 2 || e.Completed != 7 || e.Failed != 1 || e.Timestamp.IsZero() {
		t.Errorf("event = %+v", e)
	}
	if s.urls[0] != "/api/v1/events/queues/a%20b" {
		t.Errorf("request = %s", s.urls[0])
	}
}

func TestSSE_WorkerFilter(t *testing.T) {
	s := newStream(t, nil, func(_ int, r *http.Request, send func(string)) {
		send(`{"type":"WorkerHeartbeat","data":{"worker_id":"w2","status":"healthy"}}`)
		send(`{"type":"WorkerHeartbeat","data":{"worker_id":"w1","status":"draining","current_job_id":"j9"}}`)
		<-r.Context().Done()
	})
	c := NewSSEClient(s.options())
	got := make(chan WorkerEvent, 2)
	c.OnWorkerEvent(EventWorkerHeartbeat, func(e *WorkerEvent) { got <- *e })
	if err := c.ConnectWithFilter(&SubscriptionFilter{WorkerID: "w1"}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	if e := <-got; e.WorkerID != "w1" || e.Status != "draining" || e.CurrentJobID != "j9" {
		t.Errorf("event = %+v, want the one of w1", e)
	}
}
