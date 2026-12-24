package realtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// patience is generous on purpose: these tests also run on busy machines.
const patience = 30 * time.Second

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func within(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); call() }()
	select {
	case <-done:
	case <-time.After(patience):
		t.Fatalf("%s did not return", what)
	}
}

// stream is a test server that speaks SSE on /api/v1/events and WebSocket on /ws.
type stream struct {
	*httptest.Server
	requests atomic.Int32 // connection attempts
	open     atomic.Int32 // connections open now
	mostOpen atomic.Int32
	// before runs ahead of the answer; a status other than 0 is sent instead of a
	// stream.
	before func(n int, r *http.Request) int
	// proxied makes the refusals those of a proxy; the API's have a code.
	proxied bool
	// serve sends events; the connection ends when it returns.
	serve func(n int, r *http.Request, send func(event string))
	mu    sync.Mutex
	urls  []string
	auth  []string
}

func holdOpen(_ int, r *http.Request, _ func(string)) { <-r.Context().Done() }

func newStream(t *testing.T, before func(n int, r *http.Request) int, serve func(n int, r *http.Request, send func(string))) *stream {
	t.Helper()
	s := &stream{before: before, serve: serve}
	stop := make(chan struct{})
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(s.requests.Add(1))
		s.mu.Lock()
		s.urls = append(s.urls, r.URL.String())
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		if s.before != nil {
			if status := s.before(n, r); status != 0 {
				w.WriteHeader(status)
				if !s.proxied {
					_, _ = w.Write([]byte(`{"code":"SOME_CODE","message":"told by the API"}`))
				}
				return
			}
		}
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		var send func(string)
		if strings.HasSuffix(r.URL.Path, "/ws") {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()
			go func() { // a hijacked request's context does not notice the client leaving
				defer cancel()
				for {
					if _, _, err := conn.Read(ctx); err != nil {
						return
					}
				}
			}()
			send = func(event string) { _ = conn.Write(ctx, websocket.MessageText, []byte(event)) }
		} else {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			send = func(event string) {
				fmt.Fprintf(w, "data: %s\n\n", event)
				w.(http.Flusher).Flush()
			}
		}
		now := s.open.Add(1)
		defer s.open.Add(-1)
		for most := s.mostOpen.Load(); now > most && !s.mostOpen.CompareAndSwap(most, now); most = s.mostOpen.Load() {
		}
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		s.serve(n, r.WithContext(ctx), send)
	}))
	t.Cleanup(func() { close(stop); s.Close() })
	return s
}

func jobCreated(id, queue string) string {
	return fmt.Sprintf(`{"type":"JobCreated","data":{"job_id":%q,"queue_name":%q}}`, id, queue)
}

func (s *stream) options() ConnectionOptions {
	return ConnectionOptions{
		BaseURL: s.URL, WSURL: "ws" + strings.TrimPrefix(s.URL, "http") + "/ws", Token: "token",
		ReconnectDelay: 5 * time.Millisecond, MaxReconnectDelay: 20 * time.Millisecond,
	}
}

// bothClients runs a test against the SSE and the WebSocket client.
func bothClients(t *testing.T, test func(t *testing.T, create func(ConnectionOptions) RealtimeClient)) {
	t.Run("sse", func(t *testing.T) {
		test(t, func(o ConnectionOptions) RealtimeClient { return NewSSEClient(o) })
	})
	t.Run("websocket", func(t *testing.T) {
		test(t, func(o ConnectionOptions) RealtimeClient { return NewWebSocketClient(o) })
	})
}

// The server ends every stream after a while. When the attempts right after that
// meet an error, as during a deploy, the client has to go on.
func TestReconnect_GoesOnAfterFailedAttempts(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n >= 2 && n <= 15 {
				return http.StatusServiceUnavailable
			}
			return 0
		}, func(n int, r *http.Request, send func(string)) {
			if n > 1 {
				send(jobCreated("after", "q"))
				<-r.Context().Done()
			}
		})
		c := create(s.options())
		var got atomic.Bool
		c.OnJobEvent(EventJobCreated, func(e *JobEvent) { got.Store(e.JobID == "after") })
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.Disconnect()
		eventually(t, "an event after 14 failed reconnects", got.Load)
		if state := c.State(); state != StateConnected {
			t.Errorf("state = %s, want connected", state)
		}
	})
}

// A program that makes a new client after each failed Connect, as many do, would
// otherwise end up with several connections and handle every event several times.
func TestConnect_AFailedFirstTryStops(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n <= 2 {
				return http.StatusBadGateway
			}
			return 0
		}, holdOpen)
		for range 2 {
			c := create(s.options())
			if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "502") {
				t.Fatalf("Connect = %v, want the error of the first attempt", err)
			}
			if state := c.State(); state != StateDisconnected {
				t.Errorf("state = %s after a failed Connect, want disconnected", state)
			}
		}
		c := create(s.options())
		if err := c.Connect(); err != nil {
			t.Fatalf("the third client: %v", err)
		}
		defer c.Disconnect()
		time.Sleep(100 * time.Millisecond) // time for a stray attempt
		if n := s.requests.Load(); n != 3 || s.open.Load() != 1 {
			t.Errorf("attempts = %d, open connections = %d; want 3, 1", n, s.open.Load())
		}
	})
}

// While the backend restarts, the proxy in front of it answers a reconnect with a
// 404. The API's own answers have a header that says so, also those without a body.
func TestReconnect_GoesOnAfterAProxysNotFound(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n >= 2 && n <= 6 {
				return http.StatusNotFound
			}
			return 0
		}, func(n int, r *http.Request, send func(string)) {
			if n > 1 {
				send(jobCreated("after", "q"))
				<-r.Context().Done()
			}
		})
		s.proxied = true
		c := create(s.options())
		var got atomic.Bool
		c.OnJobEvent(EventJobCreated, func(e *JobEvent) { got.Store(e.JobID == "after") })
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.Disconnect()
		eventually(t, "an event after five answers of the proxy", got.Load)
	})
}

func TestReconnect_TheVersionHeaderMarksTheAPIsAnswer(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Api-Version", "v1")
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()
		c := create(ConnectionOptions{BaseURL: server.URL, WSURL: "ws" + strings.TrimPrefix(server.URL, "http"), Token: "t",
			RetryFirstConnect: true, ReconnectDelay: time.Millisecond})
		if err := c.Connect(); err == nil {
			t.Fatal("Connect succeeded")
		}
		if state := c.State(); state != StateDisconnected {
			t.Errorf("state = %s, want disconnected: the API has refused the token", state)
		}
		_ = c.Disconnect()
	})
}

// When the API refuses the credential itself, no reconnect can succeed. The program
// has to learn that, and why.
func TestReconnect_EndsWithAnErrorWhenTheAPIRefusesForGood(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		for _, proxied := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d by a proxy: %v", status, proxied), func(t *testing.T) {
				bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
					s := newStream(t, func(n int, _ *http.Request) int {
						if n > 1 {
							return status
						}
						return 0
					}, func(int, *http.Request, func(string)) {})
					s.proxied = proxied
					c := create(s.options())
					failures := make(chan *Event, 10)
					c.OnEvent(func(e *Event) { failures <- e })
					if err := c.Connect(); err != nil {
						t.Fatalf("connect: %v", err)
					}
					defer c.Disconnect()
					if proxied {
						eventually(t, "further attempts", func() bool { return s.requests.Load() > 5 })
						return
					}
					eventually(t, "the client to give up", func() bool { return c.State() == StateDisconnected })
					select {
					case e := <-failures:
						if e.Type != EventError || !strings.Contains(string(e.Data), fmt.Sprint(status)) || e.Timestamp.IsZero() {
							t.Errorf("event = %s %s, want an error that names the %d", e.Type, e.Data, status)
						}
					case <-time.After(patience):
						t.Fatal("no error event")
					}
					if n := s.requests.Load(); n > 3 {
						t.Errorf("%d attempts with a credential the API refuses", n)
					}
				})
			})
		}
	}
}

func TestDisconnect_IsFinalAlsoForTheErrorEvent(t *testing.T) {
	s := newStream(t, func(n int, _ *http.Request) int {
		if n > 2 {
			return http.StatusUnauthorized
		}
		return 0
	}, func(n int, r *http.Request, send func(string)) {
		if n == 1 {
			send(jobCreated("j", "q"))
			<-r.Context().Done()
		}
	})
	c := NewSSEClient(s.options())
	busy, release := make(chan struct{}), make(chan struct{})
	var events atomic.Int32
	c.OnEvent(func(*Event) {
		if events.Add(1) == 1 {
			close(busy)
			<-release // the handler of the first connection is still at work when the second one is given up
		}
	})
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	<-busy
	_ = c.Disconnect()
	if err := c.Connect(); err != nil {
		t.Fatalf("second connect: %v", err)
	}
	eventually(t, "the client to give up", func() bool { return c.State() == StateDisconnected })
	within(t, "Disconnect", func() { _ = c.Disconnect() })
	close(release)
	time.Sleep(50 * time.Millisecond)
	if n := events.Load(); n != 1 {
		t.Errorf("%d events after Disconnect", n-1)
	}
}

func TestConnect_KeepsTryingWhenAskedTo(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n <= 3 {
				return http.StatusBadGateway
			}
			return 0
		}, holdOpen)
		opts := s.options()
		opts.RetryFirstConnect = true
		c := create(opts)
		if err := c.Connect(); err == nil || !strings.Contains(err.Error(), "502") {
			t.Fatalf("Connect = %v, want the error of the first attempt", err)
		}
		eventually(t, "the connection", func() bool { return c.State() == StateConnected })
		_ = c.Disconnect()
		eventually(t, "the server to see it closed", func() bool { return s.open.Load() == 0 })
	})
}

func TestReconnect_AnExplicitLimitCountsFailedAttempts(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n > 1 {
				return http.StatusServiceUnavailable
			}
			return 0
		}, func(int, *http.Request, func(string)) {})
		opts := s.options()
		opts.MaxReconnectAttempts = 3
		c := create(opts)
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		eventually(t, "the client to give up", func() bool { return c.State() == StateDisconnected })
		if n := s.requests.Load(); n != 4 {
			t.Errorf("connection attempts = %d, want 1 + 3 reconnects", n)
		}
	})
}

func TestReconnect_DisabledAlsoAfterAFailedFirstTry(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(int, *http.Request) int { return http.StatusServiceUnavailable }, holdOpen)
		opts := s.options()
		opts.DisableAutoReconnect = true
		c := create(opts)
		if err := c.Connect(); err == nil {
			t.Fatal("Connect succeeded")
		}
		time.Sleep(100 * time.Millisecond)
		if n := s.requests.Load(); n != 1 || c.State() != StateDisconnected {
			t.Errorf("attempts = %d, state = %s; want 1, disconnected", n, c.State())
		}
	})
}

// Changing the filter of an SSE client means Disconnect and ConnectWithFilter.
// The old reader used to wake up afterwards and take the new connection for its
// own: extra connections, or a panic that ended the process.
func TestDisconnectThenConnect_LeavesNothingBehind(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, holdOpen)
		c := create(s.options())
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		const cycles = 30
		for i := 0; i < cycles; i++ {
			time.Sleep(10 * time.Millisecond) // let the reader settle, as in an application
			_ = c.Disconnect()
			if err := c.Connect(); err != nil {
				t.Fatalf("cycle %d: %v", i, err)
			}
		}
		time.Sleep(50 * time.Millisecond) // time for a stray reconnect
		if n := s.requests.Load(); n != cycles+1 {
			t.Errorf("connection attempts = %d, want %d: one per Connect", n, cycles+1)
		}
		eventually(t, "a single open connection", func() bool { return s.open.Load() == 1 })
		_ = c.Disconnect()
		eventually(t, "no open connection", func() bool { return s.open.Load() == 0 })
	})
}

func TestDisconnect_EndsAConnectInProgress(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		arrived := make(chan struct{}, 10)
		release := make(chan struct{})
		s := newStream(t, func(_ int, r *http.Request) int {
			arrived <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return 0
		}, func(_ int, r *http.Request, send func(string)) {
			send(jobCreated("late", "q"))
			<-r.Context().Done()
		})
		c := create(s.options())
		var events atomic.Int32
		c.OnEvent(func(*Event) { events.Add(1) })
		result := make(chan error, 1)
		go func() { result <- c.Connect() }()
		<-arrived
		within(t, "Disconnect", func() { _ = c.Disconnect() })
		close(release)
		select {
		case err := <-result:
			if err == nil {
				t.Error("Connect reported success although Disconnect had ended it")
			}
		case <-time.After(patience):
			t.Fatal("Connect did not return")
		}
		time.Sleep(100 * time.Millisecond)
		if c.State() != StateDisconnected || events.Load() != 0 || s.requests.Load() != 1 {
			t.Errorf("state = %s, events = %d, attempts = %d; want disconnected, 0, 1", c.State(), events.Load(), s.requests.Load())
		}
	})
}

func TestDisconnect_EndsAReconnectInProgress(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		second := make(chan struct{})
		release := make(chan struct{})
		s := newStream(t, func(n int, r *http.Request) int {
			if n == 2 {
				close(second)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
			return 0
		}, func(n int, r *http.Request, _ func(string)) {
			if n > 1 {
				<-r.Context().Done()
			}
		})
		c := create(s.options())
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		<-second
		within(t, "Disconnect", func() { _ = c.Disconnect() })
		close(release)
		time.Sleep(100 * time.Millisecond)
		if c.State() != StateDisconnected || s.requests.Load() != 2 {
			t.Errorf("state = %s, attempts = %d; want disconnected, 2", c.State(), s.requests.Load())
		}
		eventually(t, "no open connection", func() bool { return s.open.Load() == 0 })
	})
}

// A watchdog that calls Connect on a client that is waiting to reconnect gets the
// connection now, and gets one connection, not two.
func TestConnect_WhileReconnectingTriesAtOnce(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, func(n int, r *http.Request, _ func(string)) {
			if n > 1 {
				<-r.Context().Done()
			}
		})
		for _, delay := range []time.Duration{time.Hour, 150 * time.Millisecond} {
			s.requests.Store(0)
			opts := s.options()
			opts.ReconnectDelay, opts.MaxReconnectDelay = delay, delay
			c := create(opts)
			if err := c.Connect(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			eventually(t, "the drop", func() bool { return c.State() == StateReconnecting })
			within(t, "Connect", func() {
				if err := c.Connect(); err != nil {
					t.Errorf("second Connect: %v", err)
				}
			})
			time.Sleep(300 * time.Millisecond) // past the shorter delay
			if c.State() != StateConnected || s.requests.Load() != 2 {
				t.Errorf("state = %s, attempts = %d; want connected, 2", c.State(), s.requests.Load())
			}
			_ = c.Disconnect()
			eventually(t, "no open connection", func() bool { return s.open.Load() == 0 })
		}
	})
}

// A Disconnect during the back-off must not wait for it.
func TestDisconnect_CancelsAPendingReconnect(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, func(int, *http.Request, func(string)) {})
		opts := s.options()
		opts.ReconnectDelay, opts.MaxReconnectDelay = time.Hour, time.Hour
		c := create(opts)
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		eventually(t, "the drop", func() bool { return c.State() == StateReconnecting })
		within(t, "Disconnect", func() { _ = c.Disconnect() })
		if c.State() != StateDisconnected {
			t.Errorf("state = %s, want disconnected", c.State())
		}
	})
}

func TestLifecycle_MayBeCalledFromHandlers(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, nil, func(n int, r *http.Request, send func(string)) {
			send(jobCreated(fmt.Sprint(n), "q"))
			<-r.Context().Done()
		})
		c := create(s.options())
		seen := make(chan string, 10)
		c.OnJobEvent(EventJobCreated, func(e *JobEvent) {
			_ = c.Disconnect()
			if e.JobID != "3" {
				if err := c.Connect(); err != nil {
					t.Errorf("Connect from a handler: %v", err)
				}
			}
			seen <- e.JobID
		})
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		for _, want := range []string{"1", "2", "3"} {
			select {
			case got := <-seen:
				if got != want {
					t.Fatalf("event %s, want %s", got, want)
				}
			case <-time.After(patience):
				t.Fatalf("event %s never arrived: a call from the handler blocks", want)
			}
		}
		if c.State() != StateDisconnected {
			t.Errorf("state = %s, want disconnected", c.State())
		}

		// The same from a state handler.
		c2 := create(s.options())
		stopped := make(chan struct{})
		c2.OnStateChange(func(state ConnectionState) {
			if state == StateConnected {
				_ = c2.Disconnect()
				close(stopped)
			}
		})
		_ = c2.Connect()
		select {
		case <-stopped:
		case <-time.After(patience):
			t.Fatal("Disconnect from a state handler blocks")
		}
		eventually(t, "no open connection", func() bool { return s.open.Load() == 0 })
	})
}

func TestLifecycle_ConcurrentCalls(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		before := runtime.NumGoroutine()
		s := newStream(t, func(n int, _ *http.Request) int {
			if n%5 == 0 {
				return http.StatusServiceUnavailable
			}
			return 0
		}, func(n int, r *http.Request, send func(string)) {
			send(jobCreated("x", "q"))
			if n%3 != 0 {
				<-r.Context().Done()
			}
		})
		// Counted in the client: the server can notice a request late that the client
		// sent and gave up before Disconnect returned.
		var attempts atomic.Int32
		opts := s.options()
		opts.Logger = func(msg string, _ ...any) {
			if strings.HasPrefix(msg, "Connecting to ") {
				attempts.Add(1)
			}
		}
		c := create(opts)
		c.OnEvent(func(*Event) {})
		c.OnStateChange(func(ConnectionState) {})
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for n := 0; n < 15; n++ {
					switch (i + n) % 3 {
					case 0:
						_ = c.Disconnect()
					default:
						_ = c.Connect()
					}
					_ = c.Subscribe(SubscriptionFilter{QueueName: "q"})
					_ = c.State()
				}
			}()
		}
		within(t, "the callers", wg.Wait)
		_ = c.Disconnect()
		made := attempts.Load()
		if c.State() != StateDisconnected {
			t.Errorf("state = %s, want disconnected", c.State())
		}
		eventually(t, "no open connection", func() bool { return s.open.Load() == 0 })
		time.Sleep(60 * time.Millisecond)
		if n := attempts.Load(); n != made || n == 0 {
			t.Errorf("%d connection attempts, %d of them after the last Disconnect", n, n-made)
		}
		s.CloseClientConnections()
		http.DefaultClient.CloseIdleConnections()
		eventually(t, "the goroutines to end", func() bool { return runtime.NumGoroutine() <= before+8 })
	})
}

func TestStateChanges_ArriveInOrder(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		s := newStream(t, func(n int, _ *http.Request) int {
			if n%2 == 0 {
				return http.StatusServiceUnavailable
			}
			return 0
		}, func(n int, r *http.Request, _ func(string)) {
			if n >= 9 {
				<-r.Context().Done()
			}
		})
		c := create(s.options())
		var mu sync.Mutex
		var states []ConnectionState
		c.OnStateChange(func(state ConnectionState) {
			mu.Lock()
			defer mu.Unlock()
			states = append(states, state)
		})
		if err := c.Connect(); err != nil {
			t.Fatalf("connect: %v", err)
		}
		eventually(t, "the fifth connection", func() bool { return s.requests.Load() == 9 && c.State() == StateConnected })
		_ = c.Disconnect()
		want := []ConnectionState{StateConnecting, StateConnected}
		for i := 0; i < 4; i++ {
			want = append(want, StateReconnecting, StateConnected)
		}
		want = append(want, StateDisconnected)
		eventually(t, "all state changes", func() bool { mu.Lock(); defer mu.Unlock(); return len(states) >= len(want) })
		mu.Lock()
		defer mu.Unlock()
		if fmt.Sprint(states) != fmt.Sprint(want) {
			t.Errorf("states = %v\nwant     %v", states, want)
		}
	})
}

// --- filters ----------------------------------------------------------------

func TestSSE_FilterUsesTheServersEventNames(t *testing.T) {
	s := newStream(t, nil, holdOpen)
	c := NewSSEClient(s.options())
	if err := c.ConnectWithFilter(&SubscriptionFilter{Events: []string{string(EventJobStatusChanged), "job.created", "JobFailed"}}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	if want := "/api/v1/events?events=job.status%2Cjob.created%2Cjob.failed"; s.urls[0] != want {
		t.Errorf("request = %s, want %s", s.urls[0], want)
	}
}

func TestSSE_ConnectKeepsTheFilterWhileReconnecting(t *testing.T) {
	s := newStream(t, nil, func(n int, r *http.Request, _ func(string)) {
		if n > 1 {
			<-r.Context().Done()
		}
	})
	opts := s.options()
	opts.ReconnectDelay, opts.MaxReconnectDelay = time.Hour, time.Hour
	c := NewSSEClient(opts)
	if err := c.ConnectWithFilter(&SubscriptionFilter{QueueName: "emails"}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	eventually(t, "the drop", func() bool { return c.State() == StateReconnecting })
	if err := c.Connect(); err != nil {
		t.Fatalf("second connect: %v", err)
	}
	if want := "/api/v1/events?queue=emails"; s.urls[1] != want {
		t.Errorf("the reconnect asked for %s, want %s", s.urls[1], want)
	}
}

// wsServer behaves like the API: a subscribe or unsubscribe without queue and job
// is ignored, an unsubscribe removes every filter its fields match, and a socket
// without a filter gets everything. An event sent to emit reaches every socket
// whose filters let it pass.
type wsServer struct {
	*httptest.Server
	mu       sync.Mutex
	sockets  map[*websocket.Conn]*[]wsCommand
	accepted int
	commands []wsCommand
}

func newWSServer(t *testing.T) *wsServer {
	t.Helper()
	s := &wsServer{sockets: map[*websocket.Conn]*[]wsCommand{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		filters := &[]wsCommand{}
		s.mu.Lock()
		s.accepted++
		s.sockets[conn] = filters
		s.mu.Unlock()
		defer func() { s.mu.Lock(); delete(s.sockets, conn); s.mu.Unlock() }()
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var cmd wsCommand
			_ = json.Unmarshal(data, &cmd)
			s.mu.Lock()
			s.commands = append(s.commands, cmd)
			switch {
			case cmd.Queue == "" && cmd.JobID == "":
			case cmd.Cmd == "subscribe":
				*filters = append(*filters, cmd)
			default:
				kept := []wsCommand{}
				for _, f := range *filters {
					if (cmd.Queue == "" || cmd.Queue == f.Queue) && (cmd.JobID == "" || cmd.JobID == f.JobID) {
						continue
					}
					kept = append(kept, f)
				}
				*filters = kept
			}
			s.mu.Unlock()
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *wsServer) emit(t *testing.T, id, queue string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn, filters := range s.sockets {
		pass := len(*filters) == 0
		for _, f := range *filters {
			pass = pass || ((f.Queue == "" || f.Queue == queue) && (f.JobID == "" || f.JobID == id))
		}
		if pass {
			_ = conn.Write(context.Background(), websocket.MessageText, []byte(jobCreated(id, queue)))
		}
	}
}

func (s *wsServer) sawCommands(n int) func() bool {
	return func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.commands) >= n }
}

func (s *wsServer) client(t *testing.T) (*WebSocketClient, func() string) {
	t.Helper()
	c := NewWebSocketClient(ConnectionOptions{WSURL: "ws" + strings.TrimPrefix(s.URL, "http") + "/ws", Token: "token",
		ReconnectDelay: 5 * time.Millisecond})
	var mu sync.Mutex
	var ids []string
	c.OnJobEvent(EventJobCreated, func(e *JobEvent) { mu.Lock(); defer mu.Unlock(); ids = append(ids, e.JobID) })
	return c, func() string { mu.Lock(); defer mu.Unlock(); return strings.Join(ids, " ") }
}

// settle sends a ping event and waits for it, so that everything sent earlier has
// been handled.
func (s *wsServer) settle(t *testing.T, c *WebSocketClient) {
	t.Helper()
	var seen atomic.Bool
	c.OnEvent(func(e *Event) {
		if e.Type == EventPing {
			seen.Store(true)
		}
	})
	s.mu.Lock()
	for conn := range s.sockets {
		_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"Ping","data":{}}`))
	}
	s.mu.Unlock()
	eventually(t, "the ping", seen.Load)
}

func TestWebSocket_SubscribeBeforeConnectIsRemembered(t *testing.T) {
	s := newWSServer(t)
	c, ids := s.client(t)
	if err := c.Subscribe(SubscriptionFilter{QueueName: "a"}); err != nil {
		t.Fatalf("Subscribe before Connect: %v", err)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	eventually(t, "the subscription", s.sawCommands(1))
	s.emit(t, "1", "a")
	s.emit(t, "2", "b")
	s.settle(t, c)
	if got := ids(); got != "1" {
		t.Errorf("events = %q, want only 1", got)
	}
}

func TestWebSocket_UnsubscribingTheLastFilterMeansNothing(t *testing.T) {
	s := newWSServer(t)
	c, ids := s.client(t)
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	_ = c.Subscribe(SubscriptionFilter{QueueName: "a"})
	eventually(t, "the subscription", s.sawCommands(1))
	s.emit(t, "1", "a")
	s.settle(t, c)
	_ = c.Unsubscribe(SubscriptionFilter{QueueName: "a"})
	eventually(t, "the unsubscription", s.sawCommands(2))
	s.emit(t, "2", "a")
	s.emit(t, "3", "b")
	s.settle(t, c)
	if got := ids(); got != "1" {
		t.Errorf("events = %q, want only 1: without a subscription nothing is wanted", got)
	}
	_ = c.Subscribe(SubscriptionFilter{})
	eventually(t, "a connection without filters", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.accepted == 2 && len(s.sockets) == 1 })
	s.emit(t, "4", "c")
	s.settle(t, c)
	if got := ids(); got != "1 4" {
		t.Errorf("events = %q, want 1 4: an empty filter asks for everything", got)
	}
}

func TestWebSocket_UnsubscribeKeepsNarrowerFilters(t *testing.T) {
	s := newWSServer(t)
	c, ids := s.client(t)
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	_ = c.Subscribe(SubscriptionFilter{QueueName: "a"})
	_ = c.Subscribe(SubscriptionFilter{QueueName: "b"})
	_ = c.Subscribe(SubscriptionFilter{QueueName: "b", JobID: "x"})
	_ = c.Unsubscribe(SubscriptionFilter{QueueName: "b"})
	_ = c.Subscribe(SubscriptionFilter{QueueName: "marker"})
	eventually(t, "the commands", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.commands) > 0 && s.commands[len(s.commands)-1].Queue == "marker"
	})
	s.emit(t, "x", "b")
	s.emit(t, "y", "b")
	s.settle(t, c)
	if got := ids(); got != "x" {
		t.Errorf("events = %q, want only x, the job that is still subscribed", got)
	}
}

func TestWebSocket_FiltersTheServerDoesNotKnow(t *testing.T) {
	s := newWSServer(t)
	c, ids := s.client(t)
	if err := c.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c.Disconnect()
	eventually(t, "the socket", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.sockets) == 1 })
	_ = c.Subscribe(SubscriptionFilter{Events: []string{string(EventJobCompleted)}})
	s.emit(t, "1", "a")
	s.settle(t, c)
	if got := ids(); got != "" {
		t.Errorf("events = %q, want none: only job.completed was asked for", got)
	}

	// A queue filter narrows what the server sends; a filter for an event of any
	// queue then needs a connection that is not narrowed.
	c2, ids2 := s.client(t)
	if err := c2.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer c2.Disconnect()
	n := len(s.commands)
	_ = c2.Subscribe(SubscriptionFilter{QueueName: "a"})
	eventually(t, "the subscription", s.sawCommands(n+1))
	_ = c2.Subscribe(SubscriptionFilter{Events: []string{string(EventJobCreated)}})
	eventually(t, "a fresh connection", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.accepted == 3 && len(s.sockets) == 2 })
	eventually(t, "the event of another queue", func() bool {
		s.emit(t, "2", "b")
		return strings.Contains(ids2(), "2")
	})
}

// --- redirects and credentials ----------------------------------------------

func TestRedirect_IsNotFollowedAndTheTokenStaysOut(t *testing.T) {
	bothClients(t, func(t *testing.T, create func(ConnectionOptions) RealtimeClient) {
		other := newStream(t, nil, holdOpen)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.String(), http.StatusTemporaryRedirect)
		}))
		defer s.Close()
		opts := ConnectionOptions{BaseURL: s.URL, WSURL: "ws" + strings.TrimPrefix(s.URL, "http") + "/ws",
			Token: "secret-token", DisableAutoReconnect: true}
		c := create(opts)
		err := c.Connect()
		defer c.Disconnect()
		if err == nil || !strings.Contains(err.Error(), other.URL) {
			t.Errorf("Connect = %v, want an error that names %s", err, other.URL)
		}
		if err != nil && strings.Contains(err.Error(), "secret-token") {
			t.Errorf("the error repeats the token: %v", err)
		}
		if n := other.requests.Load(); n != 0 {
			t.Errorf("the other host got %d requests", n)
		}
	})
}

func TestWebSocket_ErrorsDoNotRepeatTheToken(t *testing.T) {
	c := NewWebSocketClient(ConnectionOptions{WSURL: "ws://127.0.0.1:1/ws", Token: "secret-token", DisableAutoReconnect: true})
	err := c.Connect()
	if err == nil {
		t.Fatal("Connect succeeded")
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Errorf("the error repeats the token: %v", err)
	}
}
