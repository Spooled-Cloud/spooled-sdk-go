package worker

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
)

const patience = 25 * time.Second

func answer(w http.ResponseWriter, status int, body string) bool {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
	return true
}

const (
	notFound     = `{"code":"NOT_FOUND","message":"Resource not found"}`
	leaseExpired = `{"code":"LEASE_EXPIRED","message":"Lease expired"}`
	unavailable  = `{"code":"SERVICE_UNAVAILABLE","message":"try later"}`
)

// eventLog collects the events of a worker.
type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) add(e Event) { l.mu.Lock(); defer l.mu.Unlock(); l.events = append(l.events, e) }

func (l *eventLog) of(t EventType) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Event
	for _, e := range l.events {
		if e.Type == t {
			out = append(out, e)
		}
	}
	return out
}

func nothing(*JobContext) (map[string]any, error) { return nil, nil }

func waitUntilCanceled(ctx *JobContext) (map[string]any, error) {
	<-ctx.Context.Done()
	return nil, ctx.Context.Err()
}

// --- Stop --------------------------------------------------------------------

// An application that reacts to a revoked key with Stop used to block for ever,
// and with it every later Stop.
func TestStop_FromAnEventCallback(t *testing.T) {
	for _, event := range []EventType{EventWorkerStarted, EventWorkerError, EventJobClaimed, EventWorkerHeartbeat, EventJobHeartbeat} {
		t.Run(string(event), func(t *testing.T) {
			api := newFakeAPI(t, claimOne("j", `{}`, ""))
			api.respond = func(path string, nth int, w http.ResponseWriter) bool {
				switch {
				case path == "/api/v1/workers/register":
					return answer(w, 200, `{"id":"w-test","queue_name":"q","lease_duration_secs":30,"heartbeat_interval_secs":1}`)
				case path == "/api/v1/jobs/claim" && event == EventWorkerError:
					return answer(w, 401, `{"code":"UNAUTHORIZED","message":"revoked"}`)
				}
				return false
			}
			w := api.newWorker(Options{LeaseDuration: 5, HeartbeatFraction: 0.2, ShutdownTimeout: time.Hour}, httpx.RetryConfig{})
			release := make(chan struct{})
			w.Process(func(*JobContext) (map[string]any, error) {
				if event == EventJobHeartbeat {
					<-release
				}
				return nil, nil
			})
			stopped := make(chan struct{})
			var once sync.Once
			w.OnEvent(func(e Event) {
				if e.Type == event {
					once.Do(func() {
						time.AfterFunc(20*time.Millisecond, func() { close(release) })
						_ = w.Stop()
						close(stopped)
					})
				}
			})
			if err := w.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			select {
			case <-stopped:
			case <-time.After(patience):
				t.Fatalf("Stop from a %s callback did not return, state = %s", event, w.State())
			}
			if n := len(api.to("/deregister")); w.State() != StateStopped || n != 1 {
				t.Errorf("state = %s, deregister calls = %d; want stopped, 1", w.State(), n)
			}
			if claimed, done := len(api.to("/jobs/claim")) > 0 && event == EventJobClaimed, len(api.to("/jobs/j/complete")); claimed && done != 1 {
				t.Errorf("complete calls = %d, want 1: a claimed job is run", done)
			}
		})
	}
}

func TestStop_DuringStart(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	registering := make(chan struct{})
	api.respond = func(path string, _ int, _ http.ResponseWriter) bool {
		if path == "/api/v1/workers/register" {
			close(registering)
			time.Sleep(200 * time.Millisecond)
		}
		return false
	}
	w := api.newWorker(Options{}, httpx.RetryConfig{})
	w.Process(nothing)
	started := make(chan error, 1)
	go func() { started <- w.Start(context.Background()) }()
	<-registering
	if err := w.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := <-started; err == nil {
		t.Error("Start reported success although Stop had been called")
	}
	time.Sleep(50 * time.Millisecond)
	if w.State() != StateStopped || len(api.to("/jobs/claim")) != 0 || len(api.to("/deregister")) != 1 {
		t.Errorf("state = %s, claims = %d, deregister calls = %d; want stopped, 0, 1",
			w.State(), len(api.to("/jobs/claim")), len(api.to("/deregister")))
	}
}

// The server registers a worker when it gets the request, so a Start that gave up
// waiting for the answer left a worker behind that nothing deregistered.
func TestStart_ContextEndsDuringRegistration(t *testing.T) {
	api := newFakeAPI(t, `{"jobs":[]}`)
	registering, answer := make(chan struct{}), make(chan struct{})
	api.respond = func(path string, _ int, _ http.ResponseWriter) bool {
		if path == "/api/v1/workers/register" {
			close(registering)
			<-answer
		}
		return false
	}
	w := api.newWorker(Options{}, httpx.RetryConfig{})
	w.Process(nothing)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan error, 1)
	go func() { started <- w.Start(ctx) }()
	<-registering
	cancel()
	close(answer)
	if err := <-started; !errors.Is(err, context.Canceled) {
		t.Errorf("Start = %v, want context.Canceled", err)
	}
	if w.State() != StateError || len(api.to("/jobs/claim")) != 0 || len(api.to("/deregister")) != 1 {
		t.Errorf("state = %s, claims = %d, deregister calls = %d; want error, 0, 1",
			w.State(), len(api.to("/jobs/claim")), len(api.to("/deregister")))
	}

	// With a context that has ended already nothing is sent at all.
	if err := w.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Start = %v, want context.Canceled", err)
	}
	if n := len(api.to("/workers/register")); n != 1 {
		t.Errorf("register calls = %d, want 1", n)
	}
}

// claimInFlight starts a worker and stops it while its first claim waits for the
// answer, which arrives after the stop has begun.
func claimInFlight(t *testing.T, api *fakeAPI, opts Options, handler JobHandler, events *eventLog) {
	t.Helper()
	claiming := make(chan struct{})
	rest := api.respond
	api.respond = func(path string, nth int, w http.ResponseWriter) bool {
		if path == "/api/v1/jobs/claim" && nth == 1 {
			close(claiming)
			time.Sleep(200 * time.Millisecond)
		}
		return rest != nil && rest(path, nth, w)
	}
	w := api.newWorker(opts, httpx.RetryConfig{})
	w.Process(handler)
	w.OnEvent(events.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-claiming
	_ = w.Stop()
}

// The server leases the jobs when it answers a claim. If Stop cut the claim off,
// nobody ran them until the lease ended; running them would hold the stop up.
func TestStop_GivesBackTheJobsOfAClaimInFlight(t *testing.T) {
	two := `{"jobs":[{"id":"a","queue_name":"q","lease_id":"lease-a"},{"id":"b","queue_name":"q","lease_id":"lease-b"}]}`
	for name, refusal := range map[string]struct {
		status int
		body   string
	}{
		"released":        {200, `{"success":true}`},
		"older server":    {404, ""},
		"lease is lost":   {409, leaseExpired},
		"server in doubt": {500, unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeAPI(t, two)
			api.respond = func(path string, _ int, w http.ResponseWriter) bool {
				return strings.HasSuffix(path, "/release") && answer(w, refusal.status, refusal.body)
			}
			var events eventLog
			var ran atomic.Int32
			claimInFlight(t, api, Options{Concurrency: 2}, func(*JobContext) (map[string]any, error) {
				ran.Add(1)
				return nil, nil
			}, &events)
			if got := strings.Join(api.order(), " "); got != "release release deregister" {
				t.Errorf("requests = %q, want both jobs released and then the worker deregistered", got)
			}
			for _, call := range api.to("/release") {
				id := strings.Split(call.Path, "/")[4]
				if call.Body["worker_id"] != "w-test" || call.Body["lease_id"] != "lease-"+id {
					t.Errorf("release of %s sent %v", id, call.Body)
				}
			}
			if ran.Load() != 0 || len(events.of(EventWorkerError)) != 0 || len(events.of(EventJobClaimed)) != 0 {
				t.Errorf("handlers run = %d, events = %+v; want none", ran.Load(), events.events)
			}
		})
	}

	t.Run("no lease id", func(t *testing.T) {
		api := newFakeAPI(t, `{"jobs":[{"id":"j","queue_name":"q"}]}`)
		claimInFlight(t, api, Options{}, nothing, &eventLog{})
		if got := strings.Join(api.order(), " "); got != "complete deregister" {
			t.Errorf("requests = %q, want the job run as before", got)
		}
	})

	t.Run("a release without an answer ends with the shutdown timeout", func(t *testing.T) {
		api := newFakeAPI(t, claimOne("j", `{}`, ""))
		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })
		api.respond = func(path string, _ int, _ http.ResponseWriter) bool {
			if strings.HasSuffix(path, "/release") {
				<-unblock
			}
			return false
		}
		began := time.Now()
		claimInFlight(t, api, Options{ShutdownTimeout: 100 * time.Millisecond}, nothing, &eventLog{})
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("stop took %v, want little more than the shutdown timeout", took)
		}
	})
}

func TestStart_AfterStopSaysWhy(t *testing.T) {
	api := newFakeAPI(t, `{"jobs":[]}`)
	w := api.newWorker(Options{}, httpx.RetryConfig{})
	w.Process(nothing)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_ = w.Stop()
	if err := w.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "create a new worker") {
		t.Errorf("Start after Stop = %v", err)
	}
}

// --- leases ------------------------------------------------------------------

func TestLease_NotFoundOnRenewalMeansLost(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		return strings.HasSuffix(path, "/jobs/j/heartbeat") && answer(w, 404, notFound)
	}
	w := api.newWorker(Options{LeaseDuration: 60, HeartbeatFraction: 0.01}, httpx.RetryConfig{})
	canceled := make(chan struct{})
	w.Process(func(ctx *JobContext) (map[string]any, error) {
		defer close(canceled)
		return waitUntilCanceled(ctx)
	})
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		t.Error("the handler was not told that another worker has its job")
	}
	waitFor(t, "the slot", func() bool { return w.ActiveJobCount() == 0 })
	_ = w.Stop()
	if n := len(log.of(EventJobLeaseLost)); n != 1 {
		t.Errorf("job:lease_lost events = %d, want 1", n)
	}
	if n := len(api.to("/complete")) + len(api.to("/fail")); n != 0 {
		t.Errorf("%d acknowledgements after the lease was lost", n)
	}
}

// Nobody can say that a lease is lost while the server is away. The worker's own
// clock can.
func TestLease_RunsOutWhileTheServerIsAway(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		return strings.HasSuffix(path, "/jobs/j/heartbeat") && answer(w, 503, unavailable)
	}
	w := api.newWorker(Options{LeaseDuration: 5, HeartbeatFraction: 0.2}, httpx.RetryConfig{})
	ran := make(chan time.Duration, 1)
	w.Process(func(ctx *JobContext) (map[string]any, error) {
		started := time.Now()
		_, err := waitUntilCanceled(ctx)
		ran <- time.Since(started)
		return nil, err
	})
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = w.Stop() }()
	select {
	case d := <-ran:
		if d < 4500*time.Millisecond {
			t.Errorf("the handler was canceled after %v, before its lease of 5s had ended", d)
		}
	case <-time.After(patience):
		t.Fatal("the handler runs on although its lease has ended")
	}
	waitFor(t, "job:lease_lost", func() bool { return len(log.of(EventJobLeaseLost)) == 1 })
}

// The same when the server accepts the renewal and never answers. It may have
// renewed the lease, so the renewal gets its full time, but no more than that.
func TestLease_RunsOutDuringARenewalThatHangs(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // runs before the server closes
	renewal := make(chan time.Time, 1)
	api.respond = func(path string, _ int, _ http.ResponseWriter) bool {
		if strings.HasSuffix(path, "/jobs/j/heartbeat") {
			renewal <- time.Now()
			<-release
			return true
		}
		return false
	}
	w := api.newWorker(Options{LeaseDuration: 5, HeartbeatFraction: 0.8}, httpx.RetryConfig{})
	w.renewPatience = 3 * time.Second
	ended := make(chan time.Time, 1)
	w.Process(func(ctx *JobContext) (map[string]any, error) {
		_, err := waitUntilCanceled(ctx)
		ended <- time.Now()
		return nil, err
	})
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = w.Stop() }()
	select {
	case at := <-ended:
		if waited := at.Sub(<-renewal); waited < w.renewPatience-100*time.Millisecond {
			t.Errorf("the handler was canceled %v after the renewal was sent, want %v for the answer", waited, w.renewPatience)
		}
	case <-time.After(patience):
		t.Fatal("the handler runs on although its lease has ended")
	}
	waitFor(t, "job:lease_lost", func() bool { return len(log.of(EventJobLeaseLost)) == 1 })
	if n := len(api.to("/jobs/j/heartbeat")); n != 1 {
		t.Errorf("%d renewals, want one that hangs", n)
	}
}

// One failed renewal is tried again before the lease ends, not at the next beat.
func TestLease_AFailedRenewalIsTriedAgainInTime(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, nth int, w http.ResponseWriter) bool {
		return strings.HasSuffix(path, "/jobs/j/heartbeat") && nth == 1 && answer(w, 503, unavailable)
	}
	w := api.newWorker(Options{LeaseDuration: 5, HeartbeatFraction: 0.6}, httpx.RetryConfig{})
	w.Process(func(ctx *JobContext) (map[string]any, error) {
		select {
		case <-ctx.Context.Done():
			return nil, ctx.Context.Err()
		case <-time.After(6 * time.Second):
			return nil, nil
		}
	})
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the end of the job", func() bool {
		return len(log.of(EventJobCompleted))+len(log.of(EventJobLeaseLost)) == 1
	})
	_ = w.Stop()
	if len(log.of(EventJobCompleted)) != 1 {
		t.Error("one renewal that failed cost the lease")
	}
}

func TestLease_IsRenewedInTimeWhateverTheFraction(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	w := api.newWorker(Options{LeaseDuration: 5, HeartbeatFraction: 3}, httpx.RetryConfig{})
	if d := w.heartbeatInterval(); d >= 5*time.Second {
		t.Errorf("leases of 5s are renewed every %v", d)
	}
}

func TestLease_TheSameJobTwice(t *testing.T) {
	api := newFakeAPI(t, "")
	api.respond = func(path string, nth int, w http.ResponseWriter) bool {
		if path == "/api/v1/jobs/claim" && nth <= 2 {
			return answer(w, 200, strings.Replace(claimOne("j", `{}`, ""), "lease-j", "lease-"+string(rune('0'+nth)), 1))
		}
		if path == "/api/v1/jobs/claim" {
			return answer(w, 200, `{"jobs":[]}`)
		}
		return false
	}
	w := api.newWorker(Options{ShutdownTimeout: 50 * time.Millisecond}, httpx.RetryConfig{})
	var running atomic.Int32
	release := make(chan struct{})
	defer close(release)
	w.Process(func(*JobContext) (map[string]any, error) { running.Add(1); <-release; return nil, nil })
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "both executions", func() bool { return running.Load() == 2 })
	_ = w.Stop()
	leases := map[any]bool{}
	for _, call := range api.to("/jobs/j/fail") {
		leases[call.Body["lease_id"]] = true
	}
	if len(leases) != 2 {
		t.Errorf("shutdown gave back the leases %v, want both", leases)
	}
}

// --- acknowledgements --------------------------------------------------------

// The transport gives up after a few seconds. The finished work is worth more.
func TestAck_OutlastsAnOutage(t *testing.T) {
	for _, op := range []string{"complete", "fail"} {
		t.Run(op, func(t *testing.T) {
			api := newFakeAPI(t, claimOne("j", `{}`, ""))
			api.respond = func(path string, nth int, w http.ResponseWriter) bool {
				return strings.HasSuffix(path, "/"+op) && nth <= 2 && answer(w, 503, unavailable)
			}
			w := api.newWorker(Options{}, httpx.RetryConfig{})
			w.Process(func(*JobContext) (map[string]any, error) {
				if op == "fail" {
					return nil, errors.New("handler failed")
				}
				return map[string]any{"ok": true}, nil
			})
			log := &eventLog{}
			w.OnEvent(log.add)
			if err := w.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitFor(t, "the third try", func() bool { return len(api.to("/jobs/j/"+op)) == 3 })
			_ = w.Stop()
			if n := len(log.of(EventJobCompleted)) + len(log.of(EventJobFailed)); n != 1 {
				t.Errorf("%d completed or failed events, want 1", n)
			}
			if errs := log.of(EventWorkerError); len(errs) != 0 {
				t.Errorf("worker:error although the server took the ack in the end: %v", errs[0].Data)
			}
		})
	}
}

// During an outage Stop must end, whatever is still to be sent.
func TestAck_DoesNotHoldStopForEver(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		return strings.HasSuffix(path, "/complete") && answer(w, 503, unavailable)
	}
	w := api.newWorker(Options{ShutdownTimeout: 100 * time.Millisecond}, httpx.RetryConfig{})
	w.shutdownAcks = 200 * time.Millisecond
	w.Process(nothing)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the ack", func() bool { return len(api.to("/jobs/j/complete")) > 0 })
	started := time.Now()
	_ = w.Stop()
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("Stop took %v", took)
	}
}

// The proxy in front of a restarting backend knows no route, or shows a page. None
// of that is an answer to the acknowledgement or about the lease.
func TestAck_AProxyDoesNotDecideAboutAJob(t *testing.T) {
	for name, proxy := range map[string]struct {
		status      int
		contentType string
	}{
		"no route": {404, "text/plain"}, "forbidden": {403, "text/html"}, "a bad request": {400, "text/html"},
		"a page": {200, "text/html"}, "bad gateway": {502, "text/html"},
	} {
		for _, op := range []string{"complete", "fail", "heartbeat"} {
			t.Run(name+"/"+op, func(t *testing.T) {
				t.Parallel()
				api := newFakeAPI(t, claimOne("j", `{}`, ""))
				api.respond = func(path string, nth int, w http.ResponseWriter) bool {
					if !strings.HasSuffix(path, "/jobs/j/"+op) || nth > 1 {
						return false
					}
					w.Header().Set("Content-Type", proxy.contentType)
					return answer(w, proxy.status, "<html>404 page not found</html>")
				}
				w := api.newWorker(Options{LeaseDuration: 100, HeartbeatFraction: 0.01}, httpx.RetryConfig{})
				w.Process(func(*JobContext) (map[string]any, error) {
					if op == "heartbeat" {
						waitFor(t, "another renewal", func() bool { return len(api.to("/jobs/j/heartbeat")) > 1 })
					}
					if op == "fail" {
						return nil, errors.New("handler failed")
					}
					return nil, nil
				})
				log := &eventLog{}
				w.OnEvent(log.add)
				if err := w.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}
				waitFor(t, "the end of the job", func() bool { return len(finalEvents(log)) > 0 })
				_ = w.Stop()
				if n := len(api.to("/jobs/j/" + op)); n < 2 {
					t.Errorf("%s was sent %d times, want it repeated until the API answers", op, n)
				}
				if end := finalEvents(log)[0].Type; end == EventJobLeaseLost || (end == EventJobFailed) != (op == "fail") {
					t.Errorf("the job ended with %s", end)
				}
			})
		}
	}
}

// A result the server will never take leaves the job without an ack, so the
// handler ran again and again until the job was dead-lettered without a reason.
func TestAck_AResultThatIsRefusedFailsTheJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result map[string]any
		status int
		want   string
	}{
		{"not JSON", map[string]any{"f": func() {}}, 0, "unsupported type"},
		{"too large", map[string]any{"blob": "x"}, http.StatusRequestEntityTooLarge, "Result too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, claimOne("j", `{}`, ""))
			api.respond = func(path string, _ int, w http.ResponseWriter) bool {
				if tc.status == 0 || !strings.HasSuffix(path, "/complete") {
					return false
				}
				return answer(w, tc.status, `{"code":"PAYLOAD_TOO_LARGE","message":"Result too large"}`)
			}
			w := api.newWorker(Options{}, httpx.RetryConfig{})
			w.Process(func(*JobContext) (map[string]any, error) { return tc.result, nil })
			log := &eventLog{}
			w.OnEvent(log.add)
			if err := w.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitFor(t, "the job to be failed", func() bool { return len(api.to("/jobs/j/fail")) == 1 })
			_ = w.Stop()
			if text := errorOf(api.to("/jobs/j/fail")[0]); !strings.Contains(text, tc.want) {
				t.Errorf("failure text = %q, want the reason (%q)", text, tc.want)
			}
			if len(log.of(EventJobCompleted)) != 0 || len(log.of(EventJobFailed)) != 1 {
				t.Errorf("completed = %d, failed = %d; want 0, 1", len(log.of(EventJobCompleted)), len(log.of(EventJobFailed)))
			}
		})
	}
}

// A fail ends the lease. When its answer is lost, the repeat is told that there
// is no such lease: 404 from older servers, LEASE_EXPIRED from newer ones.
func TestAck_AFailWhoseAnswerWasLost(t *testing.T) {
	for name, second := range map[string]struct {
		status int
		body   string
	}{"not found": {404, notFound}, "lease expired": {409, leaseExpired}} {
		for _, retries := range []int{0, 2} { // by the worker, by the transport
			t.Run(name, func(t *testing.T) {
				api := newFakeAPI(t, claimOne("j", `{}`, ""))
				api.respond = func(path string, nth int, w http.ResponseWriter) bool {
					if !strings.HasSuffix(path, "/fail") {
						return false
					}
					if nth == 1 {
						return answer(w, 502, `<html>`)
					}
					return answer(w, second.status, second.body)
				}
				w := api.newWorker(Options{}, httpx.RetryConfig{MaxRetries: retries, BaseDelay: time.Millisecond})
				w.Process(func(*JobContext) (map[string]any, error) { return nil, errors.New("handler failed") })
				log := &eventLog{}
				w.OnEvent(log.add)
				if err := w.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}
				waitFor(t, "job:failed", func() bool { return len(log.of(EventJobFailed)) == 1 })
				_ = w.Stop()
				if n := len(log.of(EventWorkerError)) + len(log.of(EventJobLeaseLost)); n != 0 {
					t.Errorf("%d error or lease_lost events for a failure that was recorded", n)
				}
			})
		}
	}
}

// "Already done" proves that an earlier attempt worked only if one may have
// reached the server. After a 429 it speaks of another execution.
func TestAck_ARefusalAfterARateLimitIsALostLease(t *testing.T) {
	for _, tc := range []struct{ op, second string }{
		{"complete", `{"code":"CONFLICT","message":"Job is already completed"}`},
		{"complete", leaseExpired},
		{"fail", `{"code":"CONFLICT","message":"Job is already deadletter"}`},
		{"fail", leaseExpired},
	} {
		for _, retries := range []int{0, 2} { // by the worker, by the transport
			t.Run(tc.op, func(t *testing.T) {
				api := newFakeAPI(t, claimOne("j", `{}`, ""))
				api.respond = func(path string, nth int, w http.ResponseWriter) bool {
					switch {
					case !strings.HasSuffix(path, "/"+tc.op):
						return false
					case nth == 1:
						return answer(w, 429, `{"code":"RATE_LIMIT_EXCEEDED","message":"slow down"}`)
					}
					return answer(w, 409, tc.second)
				}
				w := api.newWorker(Options{}, httpx.RetryConfig{MaxRetries: retries, BaseDelay: time.Millisecond})
				w.Process(func(*JobContext) (map[string]any, error) {
					if tc.op == "fail" {
						return nil, errors.New("handler failed")
					}
					return nil, nil
				})
				log := &eventLog{}
				w.OnEvent(log.add)
				if err := w.Start(context.Background()); err != nil {
					t.Fatalf("Start: %v", err)
				}
				waitFor(t, "job:lease_lost", func() bool { return len(log.of(EventJobLeaseLost)) == 1 })
				_ = w.Stop()
				if n := len(log.of(EventJobCompleted)) + len(log.of(EventJobFailed)); n != 0 {
					t.Error("the outcome of another execution was reported as this one's")
				}
			})
		}
	}
}

// Repeating ends soon after the shutdown timeout. A try that is under way does
// not: a slow server would lose the result of a finished job.
func TestAck_ASlowAnswerIsNotCutOff(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, _ int, _ http.ResponseWriter) bool {
		if strings.HasSuffix(path, "/complete") {
			time.Sleep(600 * time.Millisecond)
		}
		return false
	}
	w := api.newWorker(Options{ShutdownTimeout: 50 * time.Millisecond}, httpx.RetryConfig{})
	w.shutdownAcks = 50 * time.Millisecond
	w.Process(nothing)
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the ack", func() bool { return len(api.to("/jobs/j/complete")) == 1 })
	_ = w.Stop()
	waitFor(t, "job:completed", func() bool { return len(log.of(EventJobCompleted)) == 1 })
	if got := strings.Join(api.order(), " "); got != "complete deregister" {
		t.Errorf("requests = %q, want the answer awaited before the worker deregisters", got)
	}
}

func TestLease_RenewalPause(t *testing.T) {
	const interval = 15 * time.Second
	for left, want := range map[time.Duration]time.Duration{
		time.Hour: interval, 15 * time.Second: 5 * time.Second, 2 * time.Second: time.Second,
		300 * time.Millisecond: 300 * time.Millisecond, 0: time.Second, -time.Minute: time.Second,
	} {
		if got := renewalPause(left, interval); got != want {
			t.Errorf("renewalPause(%v) = %v, want %v", left, got, want)
		}
	}
}

func TestAck_AlreadyDeadletterIsNotCompleted(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		return strings.HasSuffix(path, "/complete") && answer(w, 409, `{"code":"CONFLICT","message":"Job is already deadletter"}`)
	}
	w := api.newWorker(Options{}, httpx.RetryConfig{})
	w.Process(nothing)
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "job:lease_lost", func() bool { return len(log.of(EventJobLeaseLost)) == 1 })
	_ = w.Stop()
	if n := len(log.of(EventJobCompleted)); n != 0 {
		t.Errorf("job:completed for a job whose result was not stored")
	}
}

func TestRenewal_InFlightWhenTheJobEndsIsNoError(t *testing.T) {
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	renewing := make(chan struct{})
	release := make(chan struct{})
	api.respond = func(path string, nth int, _ http.ResponseWriter) bool {
		if strings.HasSuffix(path, "/jobs/j/heartbeat") && nth == 1 {
			close(renewing)
			<-release
		}
		return false
	}
	w := api.newWorker(Options{LeaseDuration: 60, HeartbeatFraction: 0.01}, httpx.RetryConfig{})
	w.Process(func(*JobContext) (map[string]any, error) { <-renewing; return nil, nil })
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "job:completed", func() bool { return len(log.of(EventJobCompleted)) == 1 })
	time.Sleep(50 * time.Millisecond)
	_ = w.Stop()
	close(release)
	if errs := log.of(EventWorkerError); len(errs) != 0 {
		t.Errorf("worker:error for a job that was completed: %v", errs[0].Data.(WorkerErrorData).Error)
	}
}

// --- backlog -----------------------------------------------------------------

// PollInterval limits how many jobs are started, and some programs protect a service
// behind them that way. A program that asks for it works off a backlog without
// waiting for the next poll, but only while the API has room to spare.
func TestPoll_FollowsABacklogPolitely(t *testing.T) {
	for _, tc := range []struct {
		name      string
		drain     bool
		interval  time.Duration
		remaining string // "" for a server that reports no limit
		throttled bool   // the first claim is answered with 429
		follows   bool
	}{
		{"by default", false, time.Second, "100", false, false},
		{"room to spare", true, time.Second, "50", false, true},
		{"a long interval", true, time.Hour, "50", false, true},
		{"half of the limit used", true, time.Second, "49", false, false},
		{"no limit reported", true, time.Second, "", false, false},
		{"after a 429", true, 900 * time.Millisecond, "100", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeAPI(t, "")
			var done atomic.Int32
			api.respond = func(path string, nth int, w http.ResponseWriter) bool {
				if path != "/api/v1/jobs/claim" {
					return false
				}
				if tc.throttled && nth == 1 {
					return answer(w, 429, `{"code":"RATE_LIMIT_EXCEEDED","message":"slow down"}`)
				}
				if tc.remaining != "" {
					w.Header().Set("X-RateLimit-Limit", "100")
					w.Header().Set("X-RateLimit-Remaining", tc.remaining)
				}
				return answer(w, 200, claimOne(strconv.Itoa(nth), `{}`, ""))
			}
			w := api.newWorker(Options{Concurrency: 1, PollInterval: tc.interval, DrainBacklog: tc.drain}, httpx.RetryConfig{})
			w.Process(func(*JobContext) (map[string]any, error) { done.Add(1); return nil, nil })
			started := time.Now()
			if err := w.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if tc.follows {
				waitFor(t, "twenty jobs", func() bool { return done.Load() >= 20 })
				if took := time.Since(started); took > 10*time.Second {
					t.Errorf("20 jobs took %v: one per poll interval", took)
				}
			} else {
				time.Sleep(1500 * time.Millisecond)
				if n, most := done.Load(), int32(time.Since(started)/tc.interval)+1; n > most {
					t.Errorf("%d jobs in %v, want at most one per interval of %v", n, time.Since(started), tc.interval)
				}
			}
			_ = w.Stop()
		})
	}
}

// --- options and heartbeat ---------------------------------------------------

func TestStart_RefusesOptionsThatCannotWork(t *testing.T) {
	for name, opts := range map[string]Options{
		"negative concurrency":   {Concurrency: -1},
		"negative poll interval": {PollInterval: -time.Second},
		"lease too short":        {LeaseDuration: 2},
		"lease too long":         {LeaseDuration: 7200},
	} {
		api := newFakeAPI(t, `{"jobs":[]}`)
		w := api.newWorker(opts, httpx.RetryConfig{})
		w.Process(nothing)
		err := w.Start(context.Background())
		if err == nil {
			_ = w.Stop()
			t.Errorf("%s: Start succeeded", name)
		}
		if n := len(api.to("/register")); n != 0 {
			t.Errorf("%s: registered %d times", name, n)
		}
	}
	transport := httpx.NewTransport(httpx.Config{BaseURL: "http://127.0.0.1:1", APIKey: "k"})
	w := NewWorker(resources.NewJobsResource(transport), resources.NewWorkersResource(transport), Options{})
	w.Process(nothing)
	if err := w.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "QueueName") {
		t.Errorf("no queue name: %v", err)
	}
}

// The server marks a worker offline after two minutes without a heartbeat. Its
// rhythm must not follow the length of the leases.
func TestWorkerHeartbeat_FollowsTheServerNotTheLease(t *testing.T) {
	api := newFakeAPI(t, `{"jobs":[]}`)
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		return path == "/api/v1/workers/register" &&
			answer(w, 200, `{"id":"w-test","queue_name":"q","lease_duration_secs":30,"heartbeat_interval_secs":1}`)
	}
	w := api.newWorker(Options{LeaseDuration: 3600}, httpx.RetryConfig{})
	w.Process(nothing)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = w.Stop() }()
	waitFor(t, "two worker heartbeats", func() bool { return len(api.to("/workers/w-test/heartbeat")) >= 2 })
	for asked, want := range map[int]time.Duration{0: 45 * time.Second, 10: 10 * time.Second, 600: 45 * time.Second} {
		if got := w.workerHeartbeatInterval(asked); got != want {
			t.Errorf("workerHeartbeatInterval(%d) = %v, want %v", asked, got, want)
		}
	}
}

func TestJobContext_TellsTheTimeout(t *testing.T) {
	api := newFakeAPI(t, strings.Replace(claimOne("j", `{}`, ""), `"timeout_seconds":0`, `"timeout_seconds":77`, 1))
	w := api.newWorker(Options{}, httpx.RetryConfig{})
	got := make(chan int, 1)
	w.Process(func(ctx *JobContext) (map[string]any, error) { got <- ctx.TimeoutSeconds; return nil, nil })
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = w.Stop() }()
	if seconds := <-got; seconds != 77 {
		t.Errorf("TimeoutSeconds = %d, want 77", seconds)
	}
}
