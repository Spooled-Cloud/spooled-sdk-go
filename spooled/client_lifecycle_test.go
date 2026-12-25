package spooled

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/spooled-cloud/spooled-sdk-go/spooled/grpc"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/grpc/pb"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/realtime"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/worker"
)

// workerAPI registers workers and hands out one job per registration.
func workerAPI(t *testing.T) (*httptest.Server, *sync.Map) {
	t.Helper()
	var calls sync.Map // path -> *atomic.Int32
	var jobs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := calls.LoadOrStore(r.URL.Path, new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
		switch r.URL.Path {
		case "/api/v1/workers/register":
			jobs.Store(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			id, _ := body["worker_id"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "w-" + id, "queue_name": "q", "heartbeat_interval_secs": 10})
		case "/api/v1/jobs/claim":
			if jobs.Add(-1) == 0 {
				_, _ = w.Write([]byte(`{"jobs":[{"id":"j","queue_name":"q","payload":{"a":1},"retry_count":0,"max_retries":3,"timeout_seconds":77,"lease_id":"l"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		default:
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func count(calls *sync.Map, path string) int32 {
	if n, ok := calls.Load(path); ok {
		return n.(*atomic.Int32).Load()
	}
	return 0
}

func soon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSpooledWorker_StartsAgainAfterStop(t *testing.T) {
	server, calls := workerAPI(t)
	client, err := NewClient(WithAPIKey(testAPIKey), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	w := NewSpooledWorker(client, SpooledWorkerOptions{QueueName: "q", PollInterval: 10 * time.Millisecond})
	var runs atomic.Int32
	w.Process(func(context.Context, *resources.Job) (any, error) { runs.Add(1); return nil, nil })
	for round := int32(1); round <= 2; round++ {
		if err := w.Start(); err != nil {
			t.Fatalf("Start %d: %v", round, err)
		}
		soon(t, "a job after Start", func() bool { return runs.Load() == round })
		if err := w.Stop(); err != nil {
			t.Fatalf("Stop %d: %v", round, err)
		}
	}
	if n := count(calls, "/api/v1/workers/register"); n != 2 {
		t.Errorf("registrations = %d, want 2", n)
	}
}

// Start and Stop from two goroutines, as when a program is told to end while it
// starts. Stop used to find a worker that had not begun yet, did nothing, and the
// worker went on.
func TestSpooledWorker_StopWaitsForAStartThatHasNotBegun(t *testing.T) {
	server, _ := workerAPI(t)
	client, err := NewClient(WithAPIKey(testAPIKey), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	w := NewSpooledWorker(client, SpooledWorkerOptions{QueueName: "q"})
	// This is how Start looks before its worker has begun.
	w.startMu.Lock()
	w.worker = worker.NewWorker(w.jobs, w.workers, worker.Options{QueueName: "q"})
	stopped := make(chan struct{})
	go func() { _ = w.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Error("Stop returned although the worker was about to start")
	case <-time.After(100 * time.Millisecond):
	}
	w.startMu.Unlock()
	<-stopped
}

func TestSpooledWorker_StopDuringStartNeverLeavesAWorker(t *testing.T) {
	server, calls := workerAPI(t)
	client, err := NewClient(WithAPIKey(testAPIKey), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 1000 {
		w := NewSpooledWorker(client, SpooledWorkerOptions{QueueName: "q", PollInterval: 10 * time.Millisecond})
		w.Process(func(context.Context, *resources.Job) (any, error) { return nil, nil })
		started := make(chan error, 1)
		go func() { started <- w.Start() }()
		for range i % 7 {
			runtime.Gosched()
		}
		w.mu.Lock()
		found := w.worker != nil
		w.mu.Unlock()
		_ = w.Stop()
		<-started
		w.mu.Lock()
		left := w.worker
		w.mu.Unlock()
		if left != nil && found {
			t.Errorf("round %d: Stop returned and the worker is %s", i, left.State())
		}
		_ = w.Stop() // it came before Start
	}
	if in, out := count(calls, "/api/v1/workers/register"), count(calls, "/api/v1/workers/w-/deregister"); in != out {
		t.Errorf("registrations = %d, deregistrations = %d", in, out)
	}
}

// With an interval of an hour only a worker that works off its backlog gets to the
// third job.
func TestSpooledWorker_PassesDrainBacklogOn(t *testing.T) {
	var claims atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "100")
		w.Header().Set("X-RateLimit-Remaining", "90")
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			_, _ = w.Write([]byte(`{"id":"w","queue_name":"q"}`))
		case strings.HasSuffix(r.URL.Path, "/claim"):
			_, _ = fmt.Fprintf(w, `{"jobs":[{"id":"j%d","queue_name":"q","payload":{},"lease_id":"l"}]}`, claims.Add(1))
		default:
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	defer server.Close()
	client, err := NewClient(WithAPIKey(testAPIKey), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	w := NewSpooledWorker(client, SpooledWorkerOptions{QueueName: "q", Concurrency: 1, PollInterval: time.Hour, DrainBacklog: true})
	var runs atomic.Int32
	w.Process(func(context.Context, *resources.Job) (any, error) { runs.Add(1); return nil, nil })
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Stop() }()
	soon(t, "the third job", func() bool { return runs.Load() >= 3 })
}

// The realtime clients took the token the client was created with, days after the
// REST calls had renewed it.
func TestRealtime_UsesTheRenewedAccessToken(t *testing.T) {
	var valid atomic.Value
	valid.Store("T1")
	var streams atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/auth/refresh":
			_, _ = w.Write([]byte(`{"access_token":"` + valid.Load().(string) + `","expires_in":3600}`))
		case r.Header.Get("Authorization") != "Bearer "+valid.Load().(string):
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v1/events":
			streams.Add(1)
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			if streams.Load() == 1 {
				valid.Store("T2") // the token expires and the stream ends
				return
			}
			<-r.Context().Done()
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer server.Close()
	client, err := NewClient(WithAccessToken("OLD"), WithRefreshToken("R"), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Queues().List(context.Background()); err != nil {
		t.Fatalf("REST: %v", err)
	}
	sse := client.RealtimeSSE()
	if err := sse.Connect(); err != nil {
		t.Fatalf("connect after the REST calls renewed the token: %v", err)
	}
	soon(t, "a reconnect with the next token", func() bool { return streams.Load() == 2 && sse.State() == realtime.StateConnected })
	_ = sse.Disconnect()
}

// An access token alone cannot be renewed. Once it had expired, the realtime clients
// went on presenting it without a word.
func TestRealtime_ATokenThatCannotBeRenewedEndsTheClient(t *testing.T) {
	for name, create := range map[string]func(realtime.ConnectionOptions) realtime.RealtimeClient{
		"websocket": func(o realtime.ConnectionOptions) realtime.RealtimeClient { return realtime.NewWebSocketClient(o) },
		"sse":       func(o realtime.ConnectionOptions) realtime.RealtimeClient { return realtime.NewSSEClient(o) },
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case requests.Add(1) > 1: // the token has expired
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"code":"INVALID_TOKEN","message":"Token expired"}`))
				case strings.HasSuffix(r.URL.Path, "/ws"):
					if conn, err := websocket.Accept(w, r, nil); err == nil {
						_ = conn.CloseNow()
					}
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
				}
			}))
			defer server.Close()
			client, err := NewClient(WithAccessToken("OLD"), WithBaseURL(server.URL), WithWSURL("ws"+strings.TrimPrefix(server.URL, "http")))
			if err != nil {
				t.Fatal(err)
			}
			opts := client.realtimeConnectionOptions()
			opts.ReconnectDelay, opts.MaxReconnectDelay = time.Millisecond, time.Millisecond
			c := create(opts)
			failures := make(chan string, 1)
			c.OnEvent(func(e *realtime.Event) {
				if e.Type == realtime.EventError {
					failures <- string(e.Data)
				}
			})
			if err := c.Connect(); err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer func() { _ = c.Disconnect() }()
			select {
			case reason := <-failures:
				if !strings.Contains(reason, "401") {
					t.Errorf("reason = %s, want the 401", reason)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("still trying after %d requests with the expired token", requests.Load())
			}
			if n := requests.Load(); n != 2 {
				t.Errorf("requests = %d, want 2", n)
			}
		})
	}
}

type grpcServer struct {
	pb.UnimplementedQueueServiceServer
	keys chan []string
	hang bool
	tags chan map[string]string
}

func (s *grpcServer) Enqueue(ctx context.Context, req *pb.EnqueueRequest) (*pb.EnqueueResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	s.keys <- md.Get("x-api-key")
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err() // the server knows the deadline too, and must not answer first
	}
	select {
	case s.tags <- req.Tags:
	default:
	}
	return &pb.EnqueueResponse{JobId: "j"}, nil
}

func startGRPC(t *testing.T, s *grpcServer) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := googlegrpc.NewServer()
	pb.RegisterQueueServiceServer(server, s)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

// A TLS configuration was ignored on every port but 443, and the key went out in
// clear text.
func TestGRPC_ATLSConfigTurnsTLSOn(t *testing.T) {
	s := &grpcServer{keys: make(chan []string, 1)}
	address := startGRPC(t, s) // speaks plaintext
	client, err := NewClient(WithAPIKey(testAPIKey), WithGRPCAddress(address),
		WithGRPCOptions(GRPCOptions{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	g, err := client.GRPC()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := g.Enqueue(ctx, &grpc.EnqueueRequest{QueueName: "q"}); err == nil {
		t.Error("a plaintext server was accepted although a TLS configuration is set")
	}
	select {
	case key := <-s.keys:
		t.Errorf("the key was sent in clear text: %d values", len(key))
	default:
	}
}

func TestGRPC_ACallWithoutADeadlineEnds(t *testing.T) {
	s := &grpcServer{keys: make(chan []string, 1), hang: true}
	client, err := NewClient(WithAPIKey(testAPIKey), WithGRPCAddress(startGRPC(t, s)), WithTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	g, err := client.GRPC()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := g.Enqueue(context.Background(), &grpc.EnqueueRequest{QueueName: "q"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("the call succeeded")
		}
	case <-time.After(10 * time.Second):
		t.Error("the call to a server that never answers does not end")
	}
}

func TestGRPC_NeverSendsAnotherServersKeyToSpooledCloud(t *testing.T) {
	for _, tc := range []struct {
		base, address, want string
	}{
		{"https://spooled.example.com", "", ""},
		{"http://localhost:8080", "", ""},
		{"https://spooled.cloud.example.com", "", ""},
		{"https://spooled.example.com", DefaultGRPCAddress, DefaultGRPCAddress},
		{"https://spooled.example.com", "grpc.example.com:443", "grpc.example.com:443"},
		{DefaultBaseURL, "", DefaultGRPCAddress},
		{"https://eu.spooled.cloud", "", DefaultGRPCAddress},
	} {
		opts := []Option{WithAPIKey(testAPIKey), WithBaseURL(tc.base)}
		if tc.address != "" {
			opts = append(opts, WithGRPCAddress(tc.address))
		}
		client, err := NewClient(opts...)
		if err != nil {
			t.Fatal(err)
		}
		if got := client.GetConfig().GRPCAddress; got != tc.want {
			t.Errorf("base URL %s, address %q: gRPC goes to %q, want %q", tc.base, tc.address, got, tc.want)
		}
		if g, err := client.GRPC(); (err == nil) != (tc.want != "") {
			t.Errorf("base URL %s, address %q: GRPC() = %v, %v", tc.base, tc.address, g, err)
		}
		_ = client.Close()
	}
}

func TestGRPC_AnAccessTokenAloneIsAnError(t *testing.T) {
	client, err := NewClient(WithAccessToken("jwt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GRPC(); err == nil || !strings.Contains(err.Error(), "WithAPIKey") {
		t.Errorf("GRPC() = %v, want an error that asks for an API key", err)
	}
}

func TestGRPC_AfterClose(t *testing.T) {
	client, err := NewClient(WithAPIKey(testAPIKey), WithGRPCAddress("127.0.0.1:1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.GRPC(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if g, err := client.GRPC(); err == nil {
		t.Errorf("GRPC() after Close opened a connection that nobody closes: %v", g)
	}
}

// --- new in this version ------------------------------------------------------

func TestSpooledWorker_PassesItsOptionsOn(t *testing.T) {
	server, calls := workerAPI(t)
	client, err := NewClient(WithAPIKey(testAPIKey), WithBaseURL(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	var completed, logged atomic.Int32
	var id atomic.Value
	w := NewSpooledWorker(client, SpooledWorkerOptions{QueueName: "q", PollInterval: 10 * time.Millisecond, WorkerID: "mine",
		OnEvent: func(e worker.Event) {
			switch data := e.Data.(type) {
			case worker.WorkerStartedData:
				id.Store(data.WorkerID)
			case worker.JobCompletedData:
				completed.Add(1)
			}
		},
		Logger: func(string, ...any) { logged.Add(1) },
	})
	jobs := make(chan *resources.Job, 1)
	w.Process(func(_ context.Context, job *resources.Job) (any, error) { jobs <- job; return "done", nil })
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	job := <-jobs
	if job.TimeoutSeconds != 77 || job.Status != resources.JobStatusProcessing {
		t.Errorf("job = %+v, want its timeout and status", job)
	}
	soon(t, "the completed event", func() bool { return completed.Load() == 1 })
	_ = w.Stop()
	if id.Load() != "w-mine" || logged.Load() == 0 || count(calls, "/api/v1/workers/w-mine/deregister") != 1 {
		t.Errorf("worker id = %v, log lines = %d", id.Load(), logged.Load())
	}
}

func TestGRPC_CloseHasItsOwnError(t *testing.T) {
	client, _ := NewClient(WithAPIKey(testAPIKey))
	_ = client.Close()
	if _, err := client.GRPC(); !errors.Is(err, ErrClientClosed) {
		t.Errorf("GRPC() after Close = %v, want ErrClientClosed", err)
	}
}

func TestGRPC_EnqueueSendsTags(t *testing.T) {
	s := &grpcServer{keys: make(chan []string, 1), tags: make(chan map[string]string, 1)}
	client, err := NewClient(WithAPIKey(testAPIKey), WithGRPCAddress(startGRPC(t, s)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	g, err := client.GRPC()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Enqueue(context.Background(), &grpc.EnqueueRequest{QueueName: "q", Tags: map[string]string{"team": "a"}}); err != nil {
		t.Fatal(err)
	}
	if tags := <-s.tags; tags["team"] != "a" {
		t.Errorf("tags = %v", tags)
	}
}
