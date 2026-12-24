package worker

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// slowServer grants leases of leaseSecs on the arrival of a request, as the API
// does, and answers it late. A renewal that arrives after the end is refused.
type slowServer struct {
	leaseSecs           int
	claimWait, beatWait time.Duration

	mu  sync.Mutex
	end time.Time
}

func (s *slowServer) respond(path string, nth int, w http.ResponseWriter) bool {
	length := time.Duration(s.leaseSecs) * time.Second
	switch {
	case path == "/api/v1/jobs/claim" && nth == 1:
		s.mu.Lock()
		s.end = time.Now().Add(length)
		s.mu.Unlock()
		time.Sleep(s.claimWait)
	case strings.HasSuffix(path, "/jobs/j/heartbeat"):
		s.mu.Lock()
		held := time.Now().Before(s.end)
		if held {
			s.end = time.Now().Add(length)
		}
		s.mu.Unlock()
		if !held {
			return answer(w, 409, leaseExpired)
		}
		time.Sleep(s.beatWait)
	}
	return false
}

// A server under load answers late and has done what it was asked. A handler that
// is canceled then runs again, which makes the load worse.
func TestLease_ASlowServerCostsNoHandler(t *testing.T) {
	for name, server := range map[string]*slowServer{
		"renewals that take longer than the lease that is left": {leaseSecs: 5, beatWait: 4 * time.Second},
		"a claim that uses up most of its lease":                {leaseSecs: 5, claimWait: 4 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api := newFakeAPI(t, claimOne("j", `{}`, ""))
			api.respond = server.respond
			w := api.newWorker(Options{LeaseDuration: server.leaseSecs}, httpx.RetryConfig{})
			w.Process(func(ctx *JobContext) (map[string]any, error) {
				select {
				case <-time.After(9 * time.Second):
					return nil, nil
				case <-ctx.Context.Done():
					return nil, ctx.Context.Err()
				}
			})
			log := &eventLog{}
			w.OnEvent(log.add)
			if err := w.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = w.Stop() }()
			waitFor(t, "the end of the job", func() bool { return len(finalEvents(log)) > 0 })
			if got := finalEvents(log); got[0].Type != EventJobCompleted {
				t.Errorf("the job ended with %s (%+v), although the server had renewed its lease each time", got[0].Type, got[0].Data)
			}
		})
	}
}

// finalEvents are the events that say how an execution ended.
func finalEvents(log *eventLog) []Event {
	return append(append(log.of(EventJobCompleted), log.of(EventJobFailed)...), log.of(EventJobLeaseLost)...)
}

// --- one job, one final event ------------------------------------------------

// The acknowledgement takes longer than the lease that is left, and renewals are
// refused because the job is completed already.
func TestFinalEvent_ASlowCompleteIsNotALostLease(t *testing.T) {
	t.Parallel()
	api := newFakeAPI(t, claimOne("j", `{}`, ""))
	var completing atomic.Bool
	api.respond = func(path string, _ int, w http.ResponseWriter) bool {
		switch {
		case strings.HasSuffix(path, "/complete"):
			completing.Store(true)
			time.Sleep(7 * time.Second)
		case strings.HasSuffix(path, "/jobs/j/heartbeat") && completing.Load():
			return answer(w, 409, `{"code":"CONFLICT","message":"Job is already completed"}`)
		}
		return false
	}
	w := api.newWorker(Options{LeaseDuration: 5}, httpx.RetryConfig{})
	w.Process(nothing)
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "job:completed", func() bool { return len(log.of(EventJobCompleted)) == 1 })
	_ = w.Stop()
	if got := finalEvents(log); len(got) != 1 {
		t.Errorf("%d final events, want job:completed alone: %+v", len(got), got)
	}
}

// The server gives the job away at the moment its handler returns, or its timeout
// or the shutdown ends it. Whoever comes first reports the end, the others are
// silent.
func TestFinalEvent_ComesOnceWhoeverIsFirst(t *testing.T) {
	const jobs = 40
	api := newFakeAPI(t, "")
	api.respond = func(path string, nth int, w http.ResponseWriter) bool {
		switch {
		case path == "/api/v1/jobs/claim" && nth <= jobs:
			return answer(w, 200, strings.ReplaceAll(claimOne("j-N", `{}`, ""), "-N", "-"+strconv.Itoa(nth)))
		case path == "/api/v1/jobs/claim":
			return answer(w, 200, `{"jobs":[]}`)
		case strings.HasSuffix(path, "/heartbeat") && strings.Contains(path, "/jobs/"):
			return answer(w, 409, leaseExpired)
		}
		return false
	}
	w := api.newWorker(Options{Concurrency: jobs, PollInterval: time.Millisecond, LeaseDuration: 100,
		HeartbeatFraction: 0.01, ShutdownTimeout: time.Millisecond}, httpx.RetryConfig{})
	w.Process(func(ctx *JobContext) (map[string]any, error) {
		n, _ := strconv.Atoi(ctx.JobID[2:])
		time.Sleep(990*time.Millisecond + time.Duration(n)*time.Millisecond/2)
		return nil, nil
	})
	log := &eventLog{}
	w.OnEvent(log.add)
	if err := w.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "the claims", func() bool { return len(api.to("/jobs/claim")) > jobs })
	time.Sleep(950 * time.Millisecond) // every handler is about to return, every first renewal about to be refused
	_ = w.Stop()
	waitFor(t, "an end for every job", func() bool { return len(finalEvents(log)) >= jobs })
	time.Sleep(50 * time.Millisecond)

	ends := map[string][]EventType{}
	for _, e := range finalEvents(log) {
		switch d := e.Data.(type) {
		case JobCompletedData:
			ends[d.JobID] = append(ends[d.JobID], e.Type)
		case JobFailedData:
			ends[d.JobID] = append(ends[d.JobID], e.Type)
		case JobLeaseLostData:
			ends[d.JobID] = append(ends[d.JobID], e.Type)
		}
	}
	for id, end := range ends {
		if len(end) != 1 {
			t.Errorf("job %s ended with %v", id, end)
		}
	}
	if len(ends) != jobs {
		t.Errorf("%d of %d jobs have an end", len(ends), jobs)
	}
}
