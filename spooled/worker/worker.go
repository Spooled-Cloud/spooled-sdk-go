package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
)

// Failure texts the SDK reports itself. They are a string type, not
// errors.New values, so the capitalised text the cross-SDK contract fixes
// ("Job timeout exceeded", "Worker shutdown timeout") does not trip the
// error-string style check.
type sdkFailure string

func (e sdkFailure) Error() string { return string(e) }

const (
	errJobTimeout      sdkFailure = "Job timeout exceeded"
	errShutdownTimeout sdkFailure = "Worker shutdown timeout"
)

const (
	// ackTimeout is how long the worker goes on sending a complete or fail that
	// the server does not take. A longer lease extends it, a lost lease ends it.
	ackTimeout = 60 * time.Second
	// ackRetryDelay and maxAckRetryDelay space out these tries. Each of them has
	// the transport's own retries inside.
	ackRetryDelay    = time.Second
	maxAckRetryDelay = 5 * time.Second
	// shutdownAckTimeout is how long new tries are made when the shutdown timeout has
	// expired. One that is under way then may finish, for up to ackTimeout.
	shutdownAckTimeout = 10 * time.Second
	// renewTimeout bounds one lease renewal or worker heartbeat including retries.
	renewTimeout = 15 * time.Second
	// minRenewPause spaces out renewals that fail.
	minRenewPause = time.Second
	// throttlePause is how long a worker with DrainBacklog goes back to polling at its
	// interval after a claim was answered with 429.
	throttlePause = 30 * time.Second
	// stopGrace is how long Stop lets a request in flight finish whose answer it
	// needs: a claim (its jobs are leased to this worker) or the registration.
	stopGrace = 10 * time.Second
	// releaseTimeout bounds giving back one job at a stop, retries included. The
	// shutdown timeout ends it sooner.
	releaseTimeout = 5 * time.Second
	// maxClaimBatch is the largest limit POST /jobs/claim accepts.
	maxClaimBatch = 100
	// minLeaseSecs and maxLeaseSecs are the lease lengths POST /jobs/claim accepts.
	minLeaseSecs = 5
	maxLeaseSecs = 3600
	// maxHeartbeatFraction leaves time for a renewal before the lease ends.
	maxHeartbeatFraction = 0.9
	// maxWorkerHeartbeat keeps a worker online: the server marks one offline after
	// two minutes without a sign of life.
	maxWorkerHeartbeat = 45 * time.Second
)

// activeJob tracks an in-progress job.
type activeJob struct {
	jobID          string
	queueName      string
	workerID       string
	retryCount     int
	maxRetries     int
	timeoutSeconds int
	ctx            context.Context
	cancel         context.CancelFunc
	startTime      time.Time
	// leaseEnd is when the lease ends at the earliest unless it is renewed, by this
	// machine's monotonic clock (nanoseconds since startTime).
	leaseEnd atomic.Int64
	// settled is claimed by exactly one of: the handler's own complete/fail, the
	// job-timeout path, the shutdown-timeout path, or a renewal that finds the lease
	// lost. Whoever claims it says how the job ended, to the server and in the one
	// final event (completed, failed or lease_lost). Everyone else stays silent.
	settled atomic.Bool
	// settleDone is closed when the claimant's acknowledgement has finished, so
	// shutdown can wait for an ack that is already in flight before it
	// deregisters. Nil in unit tests that build an activeJob by hand.
	settleDone chan struct{}
	// abandon is closed when shutdown gives up on this job. The job goroutine then
	// stops waiting for a handler that ignores cancellation.
	abandon     chan struct{}
	abandonOnce sync.Once
	// leaseID is the immutable lease fencing token captured at claim time; it
	// must never be looked up again by job ID because a later execution of the
	// same job may already hold a different lease.
	leaseID *string
}

// extendLease notes that a request sent at that time was granted a lease.
//
// The server counts the lease from some moment between the request and the answer.
// Counted from the answer, the worker would believe in a lease that has ended when
// the request was fast and the answer slow, and renew it too late. Counted from the
// request, it is early at most, and only asks the server sooner than needed.
func (aj *activeJob) extendLease(sent time.Time, length time.Duration) {
	aj.leaseEnd.Store(int64(sent.Sub(aj.startTime) + length))
}

// leaseLeft returns how long the lease lasts at least, negative when it may be over.
func (aj *activeJob) leaseLeft() time.Duration {
	return time.Duration(aj.leaseEnd.Load()) - time.Since(aj.startTime)
}

// beginSettle claims the right to acknowledge this job.
func (aj *activeJob) beginSettle() bool { return aj.settled.CompareAndSwap(false, true) }

// endSettle marks the claimed acknowledgement as finished.
func (aj *activeJob) endSettle() {
	if aj.settleDone != nil {
		close(aj.settleDone)
	}
}

func (aj *activeJob) abandonJob() {
	if aj.abandon != nil {
		aj.abandonOnce.Do(func() { close(aj.abandon) })
	}
}

// Worker processes jobs from a Spooled queue using REST polling.
type Worker struct {
	jobs    *resources.JobsResource
	workers *resources.WorkersResource
	opts    Options

	state    atomic.Value // State
	workerID string
	handler  JobHandler

	activeJobs sync.Map // map[*activeJob]struct{}; one job can be active twice, with two leases
	jobCount   atomic.Int32

	workerHeartbeat time.Duration
	eventHandlers   []EventHandler
	// ackPatience, shutdownAcks and renewPatience are ackTimeout, shutdownAckTimeout
	// and renewTimeout, except in tests.
	ackPatience   time.Duration
	shutdownAcks  time.Duration
	renewPatience time.Duration

	mu sync.RWMutex
	// ctx drives claiming. It is canceled the moment shutdown begins (Stop, or
	// the context given to Start ending), which stops new jobs from being
	// claimed. It deliberately does NOT parent the job contexts: a running
	// handler must be allowed to finish and be acknowledged.
	ctx    context.Context
	cancel context.CancelFunc
	// jobsCtx parents every job context. It is canceled only when the shutdown
	// timeout expires and the remaining handlers are aborted.
	jobsCtx    context.Context
	jobsCancel context.CancelFunc
	// ackCtx ends the repeating of acknowledgements. It outlives jobsCtx by
	// shutdownAckTimeout.
	ackCtx    context.Context
	ackCancel context.CancelFunc
	// hbCtx drives the worker heartbeat, which keeps running while jobs drain so
	// the scheduler does not mark a busy, shutting-down worker offline.
	hbCtx    context.Context
	hbCancel context.CancelFunc

	unwatch  func() bool    // stops waiting for the end of the context given to Start
	pollWG   sync.WaitGroup // the poll loop
	hbWG     sync.WaitGroup // the worker heartbeat loop
	jobWG    sync.WaitGroup // running job goroutines
	stopDone chan struct{}  // closed when a shutdown in progress has finished

	slotFree    chan struct{} // holds a value when a job has ended since the last poll
	throttledAt time.Time     // the last claim answered with 429; used by the poll loop only
}

// NewWorker creates a new REST polling worker.
func NewWorker(jobs *resources.JobsResource, workers *resources.WorkersResource, opts Options) *Worker {
	defaults := DefaultOptions()

	if opts.Concurrency == 0 {
		opts.Concurrency = defaults.Concurrency
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = defaults.PollInterval
	}
	if opts.LeaseDuration == 0 {
		opts.LeaseDuration = defaults.LeaseDuration
	}
	if !(opts.HeartbeatFraction > 0) { // also NaN
		opts.HeartbeatFraction = defaults.HeartbeatFraction
	}
	opts.HeartbeatFraction = min(opts.HeartbeatFraction, maxHeartbeatFraction)
	if opts.ShutdownTimeout == 0 {
		opts.ShutdownTimeout = defaults.ShutdownTimeout
	}
	if opts.WorkerType == "" {
		opts.WorkerType = defaults.WorkerType
	}
	if opts.Version == "" {
		opts.Version = defaults.Version
	}
	if opts.Hostname == "" {
		// An empty hostname is rejected by registration (422).
		if hostname, err := os.Hostname(); err == nil && hostname != "" {
			opts.Hostname = hostname
		} else {
			opts.Hostname = "unknown"
		}
	}

	w := &Worker{
		jobs:    jobs,
		workers: workers,
		opts:    opts,

		ackPatience:   ackTimeout,
		shutdownAcks:  shutdownAckTimeout,
		renewPatience: renewTimeout,
		slotFree:      make(chan struct{}, 1),
	}
	w.state.Store(StateIdle)

	return w
}

// Process registers a job handler.
func (w *Worker) Process(handler JobHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handler = handler
}

// checkOptions refuses options with which the worker would register and then never
// run a job, because the API refuses every claim or there is nothing to wait for.
func (w *Worker) checkOptions() error {
	switch o := w.opts; {
	case o.QueueName == "":
		return errors.New("worker option QueueName is required")
	case o.Concurrency < 0:
		return fmt.Errorf("worker option Concurrency must be positive, got %d", o.Concurrency)
	case o.PollInterval < 0:
		return fmt.Errorf("worker option PollInterval must be positive, got %v", o.PollInterval)
	case o.LeaseDuration < minLeaseSecs || o.LeaseDuration > maxLeaseSecs:
		return fmt.Errorf("worker option LeaseDuration must be %d to %d seconds, got %d", minLeaseSecs, maxLeaseSecs, o.LeaseDuration)
	}
	return nil
}

// errStoppedWhileStarting is what Start returns when Stop ended it.
var errStoppedWhileStarting = errors.New("the worker was stopped before it had started")

// Start registers the worker and starts claiming jobs. It returns once the
// worker is running.
//
// Cancelling ctx shuts the worker down like Stop: it stops claiming,
// lets running handlers finish for up to Options.ShutdownTimeout, acknowledges
// them, and deregisters. Handlers are not canceled while they drain, so wait for
// that to finish with Stop (which blocks until it has):
//
//	cancel() // e.g. from a SIGTERM handler
//	w.Stop() // returns after the drain
//
// When ctx ends during the registration, Start waits a few seconds for the
// answer, deregisters the worker and returns an error that wraps ctx.Err().
//
// If registration fails, Start returns the error and may be called again. Options
// the API would refuse are an error before anything is sent. A worker that was
// stopped cannot be started again: create a new one.
func (w *Worker) Start(ctx context.Context) error {
	w.mu.Lock()
	if w.handler == nil {
		w.mu.Unlock()
		return fmt.Errorf("no job handler registered; call Process() first")
	}

	switch w.state.Load().(State) {
	case StateIdle, StateError:
	case StateStopped:
		w.mu.Unlock()
		return fmt.Errorf("worker already started and stopped; create a new worker")
	default:
		w.mu.Unlock()
		return fmt.Errorf("worker already started")
	}
	if err := w.checkOptions(); err != nil {
		w.mu.Unlock()
		return err
	}

	w.state.Store(StateStarting)
	w.ctx, w.cancel = context.WithCancel(ctx)
	// The other contexts keep the caller's values but not its cancellation: ctx
	// ending must start a drain, not kill running handlers.
	detached := context.WithoutCancel(ctx)
	w.jobsCtx, w.jobsCancel = context.WithCancel(detached)
	w.ackCtx, w.ackCancel = context.WithCancel(detached)
	w.hbCtx, w.hbCancel = context.WithCancel(detached)
	w.mu.Unlock()

	resp, err := w.register(ctx)

	w.mu.Lock()
	if w.state.Load().(State) == StateStopping {
		// Stop was called in the meantime and waits for this.
		w.mu.Unlock()
		id := w.opts.WorkerID
		if err == nil {
			id = resp.ID
		}
		w.deregister(id)
		w.release()
		w.state.Store(StateStopped)
		close(w.stopDone)
		return errStoppedWhileStarting
	}
	if err != nil {
		w.release()
		// StateError (not Idle) so State() reports the failure, but Start accepts it
		// again: a transient 503/429 on register must be retryable.
		w.state.Store(StateError)
		w.mu.Unlock()
		return fmt.Errorf("failed to register worker: %w", err)
	}

	w.workerID = resp.ID
	w.workerHeartbeat = w.workerHeartbeatInterval(resp.HeartbeatIntervalSec)
	w.state.Store(StateRunning)
	// The loops are counted before anybody can call Stop on a running worker. They
	// begin once the started event is out.
	started := make(chan struct{})
	w.pollWG.Add(1)
	go w.pollLoop(started)
	w.hbWG.Add(1)
	go w.workerHeartbeatLoop(started)
	w.unwatch = context.AfterFunc(ctx, func() { _ = w.Stop() }) // ctx ending is a shutdown request
	w.mu.Unlock()

	w.emitUntil(w.ctx, Event{
		Type:      EventWorkerStarted,
		Timestamp: time.Now(),
		Data:      WorkerStartedData{WorkerID: resp.ID, QueueName: w.opts.QueueName},
	})
	close(started)

	w.log("Worker started: id=%s queue=%s", resp.ID, w.opts.QueueName)
	return nil
}

// register announces the worker to the API. The server registers it when it gets
// the request, so when Stop is called or ctx ends in the meantime, the request may
// finish for a moment: only then can the worker be deregistered.
func (w *Worker) register(ctx context.Context) (*resources.RegisterWorkerResponse, error) {
	began := time.Now()
	if ctx.Err() != nil {
		return nil, ended(ctx, began)
	}
	reqCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer afterEnd(w.ctx, stopGrace, cancel)() // w.ctx ends with ctx, and by Stop

	concurrency := w.opts.Concurrency
	version := w.opts.Version
	workerType := w.opts.WorkerType
	metadata := make(map[string]any)
	for k, v := range w.opts.Metadata {
		metadata[k] = v
	}

	// Only send worker_id when the caller pinned one. Sending it makes
	// registration an upsert, so a restarting worker reuses its existing row
	// instead of leaving a stale one against the plan worker cap.
	var workerIDPtr *string
	if w.opts.WorkerID != "" {
		workerIDPtr = &w.opts.WorkerID
	}
	resp, err := w.workers.Register(reqCtx, &resources.RegisterWorkerRequest{
		WorkerID:       workerIDPtr,
		QueueName:      w.opts.QueueName,
		Hostname:       w.opts.Hostname,
		MaxConcurrency: &concurrency,
		Version:        &version,
		WorkerType:     &workerType,
		Metadata:       metadata,
	})
	if ctx.Err() == nil {
		return resp, err
	}
	id := w.opts.WorkerID
	if err == nil {
		id = resp.ID
	}
	w.deregister(id)
	return nil, ended(ctx, began)
}

// ended is the error of a call that ctx has ended, as the transport reports it.
func ended(ctx context.Context, began time.Time) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("request canceled: %w", ctx.Err())
	}
	return httpx.NewTimeoutError(time.Since(began).Round(time.Millisecond), ctx.Err())
}

// afterEnd calls stop when grace has passed since ctx ended. The function it
// returns gives that up.
func afterEnd(ctx context.Context, grace time.Duration, stop func()) (release func()) {
	released := make(chan struct{})
	unwatch := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			stop()
		case <-released:
		}
	})
	return func() {
		unwatch()
		close(released)
	}
}

// release ends every context of the worker.
func (w *Worker) release() {
	w.cancel()
	w.jobsCancel()
	w.ackCancel()
	w.hbCancel()
}

// Stop gracefully stops the worker and blocks until it has finished.
//
// It stops claiming new jobs, then waits up to Options.ShutdownTimeout for
// running handlers to finish. A handler that returns in that window has its
// result sent (complete, or fail if it returned an error) before the worker
// deregisters, whatever the reason Stop was called. Only handlers still running
// when the timeout expires are canceled (their JobContext.Context is done) and
// their jobs failed with "Worker shutdown timeout". The worker is deregistered
// last.
//
// Stop is safe to call more than once, from several goroutines, during Start
// (which then returns an error) and from an event callback. Called from a job
// handler, or from the callback of an event of a running job, it waits for that
// very job: it returns only when the ShutdownTimeout has expired. Start a
// goroutine for it there.
func (w *Worker) Stop() error {
	w.mu.Lock()
	switch w.state.Load().(State) {
	case StateStarting:
		// Start sees the new state when the registration has been answered, and
		// cleans up.
		w.state.Store(StateStopping)
		done := make(chan struct{})
		w.stopDone = done
		w.cancel()
		w.mu.Unlock()
		<-done
		return nil
	case StateRunning:
		w.state.Store(StateStopping)
		done := make(chan struct{})
		w.stopDone = done
		workerID := w.workerID
		w.mu.Unlock()

		w.shutdown(workerID)
		close(done)
		return nil
	case StateStopping:
		done := w.stopDone
		w.mu.Unlock()
		if done != nil {
			<-done
		}
		return nil
	default:
		w.mu.Unlock()
		return nil
	}
}

func (w *Worker) shutdown(workerID string) {
	w.log("Stopping worker: id=%s", workerID)
	w.unwatch()

	// 1. Stop claiming. A claim in flight may finish for a moment, because the jobs
	// it returns are leased to this worker already. Waiting for the loop guarantees
	// that no further job can start after this point.
	w.cancel()
	w.pollWG.Wait()

	// 2. Let running handlers finish, with their contexts still live.
	drained := make(chan struct{})
	go func() {
		w.jobWG.Wait()
		close(drained)
	}()
	reason := "graceful shutdown"
	timer := time.NewTimer(w.opts.ShutdownTimeout)
	select {
	case <-drained:
		w.log("All jobs completed")
	case <-timer.C:
		w.log("Shutdown timeout reached, aborting remaining jobs")
		reason = "shutdown timeout"
		w.abortRemainingJobs()
	}
	timer.Stop()

	// 3. The worker heartbeat ran during the drain; stop it now.
	w.hbCancel()
	w.hbWG.Wait()

	// 4. Deregister LAST, once every job has been acknowledged.
	w.deregister(workerID)
	w.release()

	w.state.Store(StateStopped)
	w.emit(Event{
		Type:      EventWorkerStopped,
		Timestamp: time.Now(),
		Data:      WorkerStoppedData{WorkerID: workerID, Reason: reason},
	})
}

func (w *Worker) deregister(workerID string) {
	if workerID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.workers.Deregister(ctx, workerID); err != nil {
		w.log("Failed to deregister worker: %v", err)
	}
}

// abortRemainingJobs runs when the shutdown timeout expires. It cancels every
// remaining handler's context and fails the job with "Worker shutdown timeout",
// so it is retried by another worker instead of waiting for its lease to run
// out. Go cannot kill a goroutine: a handler that ignores its context keeps
// running, but the job goroutine stops waiting for it.
func (w *Worker) abortRemainingJobs() {
	// Claim the settlement of every remaining job BEFORE cancelling anything. A
	// cooperative handler returns "context canceled" the moment its context is
	// done; if it won the race its error, not "Worker shutdown timeout", would be
	// recorded as the failure.
	var ours, inFlight []*activeJob
	w.activeJobs.Range(func(key, _ any) bool {
		aj := key.(*activeJob)
		if aj.beginSettle() {
			ours = append(ours, aj)
		} else {
			inFlight = append(inFlight, aj)
		}
		return true
	})

	w.jobsCancel()
	defer time.AfterFunc(w.shutdownAcks, w.ackCancel).Stop()

	var wg sync.WaitGroup
	for _, aj := range ours {
		aj.abandonJob()
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.reportFailure(aj, errShutdownTimeout, time.Since(aj.startTime))
		}()
	}
	for _, aj := range inFlight {
		aj.abandonJob()
		if aj.settleDone == nil {
			continue
		}
		// The handler (or the job timeout) is already acknowledging this job;
		// deregistering before that lands would release the job for a rerun.
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-aj.settleDone // see acknowledge for how long that can take
		}()
	}
	wg.Wait()
}

// State returns the current worker state.
func (w *Worker) State() State {
	return w.state.Load().(State)
}

// WorkerID returns the registered worker ID.
func (w *Worker) WorkerID() string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.workerID
}

// ActiveJobCount returns the number of jobs currently being processed.
func (w *Worker) ActiveJobCount() int {
	return int(w.jobCount.Load())
}

// OnEvent registers an event handler.
func (w *Worker) OnEvent(handler EventHandler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.eventHandlers = append(w.eventHandlers, handler)
}

// heartbeatInterval is how often leases are renewed. It is clamped to one second:
// LeaseDuration*HeartbeatFraction under a second used to truncate to zero, and
// time.NewTicker panics on a non-positive interval.
func (w *Worker) heartbeatInterval() time.Duration {
	d := time.Duration(float64(w.opts.LeaseDuration) * w.opts.HeartbeatFraction * float64(time.Second))
	return max(d, time.Second)
}

// workerHeartbeatInterval is how often the worker reports itself: as often as the
// server asked for at registration. It has nothing to do with the lease; tied to
// it, a worker with leases of five minutes was shown as offline.
func (w *Worker) workerHeartbeatInterval(asked int) time.Duration {
	if asked <= 0 {
		return min(w.heartbeatInterval(), maxWorkerHeartbeat)
	}
	return min(time.Duration(asked)*time.Second, maxWorkerHeartbeat)
}

// child returns the context field points to, or a plain one for a worker that a
// unit test built without Start.
func (w *Worker) child(field *context.Context) context.Context {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if *field != nil {
		return *field
	}
	return context.Background()
}

func (w *Worker) pollLoop(started <-chan struct{}) {
	defer w.pollWG.Done()
	select {
	case <-started:
	case <-w.ctx.Done():
		return
	}
	ticker := time.NewTicker(w.opts.PollInterval)
	defer ticker.Stop()

	backlog := false
	for {
		more, asked := w.poll()
		if asked {
			backlog = more
		}
		var slotFree <-chan struct{} // nil: wait for the next tick
		if backlog && w.opts.DrainBacklog {
			slotFree = w.slotFree
		}
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
		case <-slotFree:
		}
	}
}

// poll claims as many jobs as there are free slots. asked is false when there was
// none, or nothing to ask for. backlog says that more jobs are probably waiting and
// that the server has room for another claim: this one was filled, at least half of
// the rate limit is left, and no claim was refused lately. The limit is shared with
// everything else that uses the API key.
func (w *Worker) poll() (backlog, asked bool) {
	if w.state.Load().(State) != StateRunning || w.ctx.Err() != nil {
		return false, false
	}

	// Check capacity. A job that ends from here on leaves a new value in slotFree.
	select {
	case <-w.slotFree:
	default:
	}
	availableSlots := w.opts.Concurrency - int(w.jobCount.Load())
	if availableSlots <= 0 {
		return false, false
	}
	workerID := w.WorkerID()
	if workerID == "" {
		return false, false
	}

	// The claim has a context of its own. The jobs the server hands out are leased
	// from that moment: an answer that nobody reads leaves them waiting for the end
	// of the lease and costs each a retry. So Stop lets a claim in flight finish.
	ctx, cancel := context.WithCancel(context.WithoutCancel(w.ctx))
	defer cancel()
	defer afterEnd(w.ctx, stopGrace, cancel)()

	limit := min(availableSlots, maxClaimBatch) // more is rejected (422) outright
	leaseDuration := w.opts.LeaseDuration
	sent := time.Now()
	result, err := w.jobs.Claim(ctx, &resources.ClaimJobsRequest{
		QueueName:        w.opts.QueueName,
		WorkerID:         workerID,
		Limit:            &limit,
		LeaseDurationSec: &leaseDuration,
	})
	if err != nil {
		if w.ctx.Err() != nil {
			return false, true // shutting down; an aborted claim is not a worker error
		}
		if httpx.IsRateLimitError(err) {
			w.throttledAt = time.Now()
		}
		w.log("Poll failed: %v", err)
		w.emitUntil(w.ctx, Event{
			Type:      EventWorkerError,
			Timestamp: time.Now(),
			Data:      WorkerErrorData{Error: err},
		})
		return false, true
	}

	// Jobs the claim returned are leased to this worker. Those whose handler has
	// not begun when a stop does are given back; without a lease id that is not
	// possible, and they are run.
	for _, job := range result.Jobs {
		if w.ctx.Err() != nil && job.LeaseID != nil {
			w.giveBack(job, workerID)
			continue
		}
		w.processJob(job, sent)
	}

	budget := result.RateLimit
	return len(result.Jobs) == limit && budget != nil && 2*budget.Remaining >= budget.Limit &&
		(w.throttledAt.IsZero() || time.Since(w.throttledAt) >= throttlePause), true
}

// giveBack releases a job that was claimed and will not be run, so that another
// worker can have it at once. It is done beside the drain, which waits for it
// and ends it when the shutdown timeout expires. A server that cannot release
// (older than 0.1.134) or no longer counts the job as this worker's leaves it to
// the end of the lease.
func (w *Worker) giveBack(job resources.ClaimedJob, workerID string) {
	parent := w.child(&w.jobsCtx)
	w.jobWG.Add(1)
	go func() {
		defer w.jobWG.Done()
		ctx, cancel := context.WithTimeout(parent, releaseTimeout)
		defer cancel()
		err := w.jobs.Release(ctx, job.ID, &resources.ReleaseJobRequest{WorkerID: workerID, LeaseID: job.LeaseID})
		if err != nil {
			w.log("Job %s was not released: %v", job.ID, err)
			return
		}
		w.log("Job released without being run: id=%s", job.ID)
	}()
}

// processJob runs a job that a claim sent at that time returned.
func (w *Worker) processJob(job resources.ClaimedJob, sent time.Time) {
	// Create job context. It hangs off jobsCtx, not the claim context, so Stop
	// does not cancel a running handler before the shutdown timeout.
	jobCtx, jobCancel := context.WithCancel(w.child(&w.jobsCtx))
	aj := &activeJob{
		jobID:          job.ID,
		queueName:      job.QueueName,
		workerID:       w.WorkerID(),
		retryCount:     job.RetryCount,
		maxRetries:     job.MaxRetries,
		timeoutSeconds: job.TimeoutSeconds,
		ctx:            jobCtx,
		cancel:         jobCancel,
		startTime:      time.Now(),
		leaseID:        job.LeaseID,
		settleDone:     make(chan struct{}),
		abandon:        make(chan struct{}),
	}
	aj.extendLease(sent, w.leaseLength())
	w.jobCount.Add(1)
	w.activeJobs.Store(aj, struct{}{})

	w.jobWG.Add(1)
	renewing := make(chan struct{})
	go func() {
		defer close(renewing)
		w.jobHeartbeatLoop(aj)
	}()

	w.emitUntil(w.ctx, Event{
		Type:      EventJobClaimed,
		Timestamp: time.Now(),
		Data:      JobClaimedData{JobID: job.ID, QueueName: job.QueueName},
	})

	go func() {
		defer w.jobWG.Done()
		defer func() {
			w.activeJobs.Delete(aj)
			w.jobCount.Add(-1)
			select {
			case w.slotFree <- struct{}{}:
			default:
			}
			jobCancel()
			<-renewing
		}()

		w.runJob(aj, job)
	}()
}

func (w *Worker) leaseLength() time.Duration {
	return time.Duration(w.opts.LeaseDuration) * time.Second
}

// handlerOutcome says how a handler call ended.
type handlerOutcome int

const (
	handlerReturned  handlerOutcome = iota // the handler returned (a result, an error, or a panic)
	handlerTimedOut                        // the job exceeded timeout_seconds
	handlerAbandoned                       // shutdown gave up on the job
)

type handlerResult struct {
	result map[string]any
	err    error
}

func (w *Worker) runJob(aj *activeJob, job resources.ClaimedJob) {
	w.emit(Event{
		Type:      EventJobStarted,
		Timestamp: time.Now(),
		Data:      JobStartedData{JobID: job.ID, QueueName: job.QueueName},
	})

	// Payload keeps the map view for object payloads; RawPayload carries any JSON
	// value so array/string/number payloads reach the handler too.
	payload, _ := job.Payload.(map[string]any)
	// Build job context
	jctx := &JobContext{
		Context:    aj.ctx,
		JobID:      job.ID,
		QueueName:  job.QueueName,
		Payload:    payload,
		RawPayload: job.Payload,
		RetryCount: job.RetryCount,
		MaxRetries: job.MaxRetries,

		TimeoutSeconds: job.TimeoutSeconds,
		workerID:       aj.workerID,
		worker:         w,
		Progress: func(float64, string) error {
			return &resources.UnsupportedError{
				Operation: "JobContext.Progress",
				Reason:    "the API has no job progress route; return progress in the job result or report it with JobContext.Log",
			}
		},
		Log: func(level string, message string, meta map[string]any) {
			w.log("[job:%s] [%s] %s %v", job.ID, level, message, meta)
		},
	}

	// Call handler
	w.mu.RLock()
	handler := w.handler
	w.mu.RUnlock()

	res, outcome := w.callHandler(aj, handler, jctx)
	duration := time.Since(aj.startTime)

	// Shutdown may have failed this job already, or a renewal may have found its
	// lease lost: then the result is dropped.
	if outcome == handlerAbandoned || !aj.beginSettle() {
		return
	}
	switch outcome {
	case handlerTimedOut:
		// Not longer than until the shutdown timeout: a callback that calls Stop
		// would wait for the settlement that waits for it.
		w.emitUntil(w.child(&w.jobsCtx), Event{
			Type:      EventJobTimeout,
			Timestamp: time.Now(),
			Data: JobTimeoutData{
				JobID:          aj.jobID,
				QueueName:      aj.queueName,
				TimeoutSeconds: aj.timeoutSeconds,
				Duration:       duration,
			},
		})
		w.reportFailure(aj, errJobTimeout, duration)
	default:
		if res.err != nil {
			w.reportFailure(aj, res.err, duration)
		} else {
			w.reportCompletion(aj, res.result, duration)
		}
	}
}

// callHandler runs the handler and returns when it returns, when the job's
// timeout_seconds elapses, or when shutdown abandons the job.
//
// A panic in the handler is recovered and becomes a job failure carrying the
// panic text: an unrecovered panic on this goroutine would take down the whole
// process and every other job in it, and the poisoned job would crash the next
// worker that claims it too.
//
// On a timeout the job context is canceled, which also stops lease renewal: a
// hung handler must not keep the lease alive forever. The handler goroutine is
// left to finish on its own (Go cannot stop it); its late result is dropped.
func (w *Worker) callHandler(aj *activeJob, handler JobHandler, jctx *JobContext) (handlerResult, handlerOutcome) {
	done := make(chan handlerResult, 1)
	go func() {
		var r handlerResult
		returned := false
		defer func() {
			if rec := recover(); rec != nil {
				w.log("Handler panic in job %s: %v\n%s", aj.jobID, rec, debug.Stack())
				r = handlerResult{err: fmt.Errorf("panic: %v", rec)}
			} else if !returned {
				// runtime.Goexit (for example t.FailNow in a test handler) unwinds
				// without a panic or a return.
				r = handlerResult{err: errors.New("handler exited without returning")}
			}
			done <- r
		}()
		r.result, r.err = handler(jctx)
		returned = true
	}()

	var timeout <-chan time.Time
	if aj.timeoutSeconds > 0 {
		timer := time.NewTimer(time.Duration(aj.timeoutSeconds) * time.Second)
		defer timer.Stop()
		timeout = timer.C
	}

	select {
	case r := <-done:
		return r, handlerReturned
	case <-timeout:
		w.log("Job %s exceeded its %ds timeout", aj.jobID, aj.timeoutSeconds)
		aj.cancel()
		return handlerResult{}, handlerTimedOut
	case <-aj.abandon:
		return handlerResult{}, handlerAbandoned
	}
}

// reportCompletion sends the result of a job whose settlement the caller claimed
// with beginSettle, and ends that settlement.
func (w *Worker) reportCompletion(aj *activeJob, result map[string]any, duration time.Duration) {
	err := w.acknowledge(aj, func(ctx context.Context) error {
		return w.jobs.Complete(ctx, aj.jobID, &resources.CompleteJobRequest{
			WorkerID: aj.workerID,
			Result:   result,
			LeaseID:  aj.leaseID,
		})
	}, func(err error) bool { return isAlready(err, "completed") })
	if isResultRefused(err) {
		// No try will ever get this result accepted. Without a fail the job would be
		// "processing" until its lease ends, and the handler run again without a word
		// about the reason.
		w.handleExecutionError(aj, "complete", err)
		w.reportFailure(aj, fmt.Errorf("the job result could not be stored: %w", err), duration)
		return
	}
	// Signaled as soon as the request is over, before event callbacks run, so a
	// callback that calls Stop cannot make shutdown wait on its own ack.
	aj.endSettle()
	if err != nil {
		w.handleExecutionError(aj, "complete", err)
		return
	}

	w.emit(Event{
		Type:      EventJobCompleted,
		Timestamp: time.Now(),
		Data: JobCompletedData{
			JobID:     aj.jobID,
			QueueName: aj.queueName,
			Result:    result,
			Duration:  duration,
		},
	})

	w.log("Job completed: id=%s duration=%v", aj.jobID, duration)
}

// reportFailure sends the failure for a job whose settlement the caller already
// claimed with beginSettle, and ends that settlement.
func (w *Worker) reportFailure(aj *activeJob, jobErr error, duration time.Duration) {
	// FailWithResponse coerces the text: an empty message becomes "Job failed" and
	// a long one is cut to what the API stores.
	response := &resources.FailJobResponse{}
	err := w.acknowledge(aj, func(ctx context.Context) error {
		answer, err := w.jobs.FailWithResponse(ctx, aj.jobID, &resources.FailJobRequest{
			WorkerID: aj.workerID,
			Error:    jobErr.Error(),
			LeaseID:  aj.leaseID,
		})
		if err == nil {
			response = answer
		}
		return err
	}, func(err error) bool {
		// A fail ends the lease, so the server does not find it any more. While the
		// lease would still last, nothing else can have ended it.
		return isAlready(err, "failed", "deadletter") || isLeaseLost(err) && aj.leaseLeft() > 0
	})
	aj.endSettle()
	if err != nil {
		w.handleExecutionError(aj, "fail", err)
		return
	}

	willRetry := aj.retryCount < aj.maxRetries
	if response.WillRetry != nil {
		willRetry = *response.WillRetry
	}

	w.emit(Event{
		Type:      EventJobFailed,
		Timestamp: time.Now(),
		Data: JobFailedData{
			JobID:     aj.jobID,
			QueueName: aj.queueName,
			Error:     jobErr,
			Duration:  duration,
			WillRetry: willRetry,
		},
	})

	w.log("Job failed: id=%s error=%v duration=%v", aj.jobID, jobErr, duration)
}

// acknowledge sends a complete or fail until the server has taken it.
//
// An outage that is longer than the transport's own retries used to throw the
// finished work away. The lease goes on being renewed meanwhile, so the result is
// worth sending as long as the lease lasts, and at least for ackTimeout.
//
// An earlier try may have been carried out although its answer got lost. Then, and
// only then, the refusal of the next one is good news: landed recognizes what the
// server says when the work is recorded already. After a 429 or a refused connection
// the same words mean that another execution has the job.
func (w *Worker) acknowledge(aj *activeJob, send func(context.Context) error, landed func(error) bool) error {
	patience := max(w.ackPatience, aj.leaseLeft())
	// Background, not a job or claim context: a result must still be sent after Stop
	// has begun. When the shutdown timeout has expired, repeating ends with ackCtx,
	// but a try that is under way gets the time it always had.
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	defer afterEnd(w.child(&w.jobsCtx), w.ackPatience, cancel)()
	repeating := w.child(&w.ackCtx)

	mayHaveLanded := false
	delay := ackRetryDelay
	for {
		err := send(ctx)
		if err == nil {
			return nil
		}
		mayHaveLanded = mayHaveLanded || httpx.MayHaveLanded(err)
		if mayHaveLanded && landed(err) {
			w.log("Job %s was already settled by an earlier attempt", aj.jobID)
			return nil
		}
		if !isOutage(err) || ctx.Err() != nil || repeating.Err() != nil {
			return err
		}

		w.log("Job %s: sending the acknowledgement again in %v: %v", aj.jobID, delay, err)
		wait := delay
		if apiErr, ok := httpx.AsAPIError(err); ok {
			wait = max(wait, apiErr.RetryAfter)
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-repeating.Done():
			timer.Stop()
			return err
		}
		delay = min(2*delay, maxAckRetryDelay)
	}
}

// jobHeartbeatLoop renews the lease until the job has ended.
//
// The server decides who has the job, so the handler is told to stop when the
// server says that the lease is lost. A server that does not answer cannot say it.
// Then the lease counts as lost when a renewal has failed and the lease is over by
// this worker's clock.
//
// The clock can be wrong in two ways, and a renewal that is on its way decides
// between them: it always gets its full renewTimeout, although the lease may end
// meanwhile. The price is that a handler can run for up to renewTimeout beside
// another execution of its job, whose results the server keeps apart by the lease
// id. The other way round, each answer that takes longer than the lease that is left
// would cancel a handler whose lease the server has just renewed, and a server under
// load would get all that work once more.
func (w *Worker) jobHeartbeatLoop(aj *activeJob) {
	interval := w.heartbeatInterval()
	untilRenewal := func() time.Duration { return aj.leaseLeft() - (w.leaseLength() - interval) }
	next := time.NewTimer(untilRenewal())
	defer next.Stop()

	failed := false
	ranOut := func() bool {
		return failed && aj.leaseLeft() <= 0 && w.loseLease(aj, "renew lease", errLeaseRanOut)
	}
	for {
		select {
		case <-aj.ctx.Done():
			return
		case <-next.C:
		}
		if ranOut() {
			return
		}
		renewed, goOn := w.renewJobLease(aj)
		failed = !renewed
		if !goOn || ranOut() {
			return
		}
		if renewed {
			next.Reset(untilRenewal())
		} else {
			next.Reset(renewalPause(aj.leaseLeft(), interval))
		}
	}
}

// renewalPause is how long to wait after a renewal that failed when the lease lasts
// for left: there is time for another try before it ends.
func renewalPause(left, interval time.Duration) time.Duration {
	pause := min(interval, max(left/3, minRenewPause))
	if left > 0 {
		pause = min(pause, left)
	}
	return pause
}

// renewJobLease sends one renewal. goOn is false when no other makes sense.
func (w *Worker) renewJobLease(aj *activeJob) (renewed, goOn bool) {
	ctx, cancel := context.WithTimeout(aj.ctx, w.renewPatience)
	defer cancel()

	sent := time.Now()
	if _, err := w.jobs.RenewLease(ctx, aj.jobID, &resources.RenewLeaseRequest{
		WorkerID:         aj.workerID,
		LeaseDurationSec: w.opts.LeaseDuration,
		LeaseID:          aj.leaseID,
	}); err != nil {
		if isLeaseLost(err) || isAlreadySettled(err) {
			// When a complete or fail is being sent, it may have ended the lease. Its
			// own answer says so better than this one.
			return false, !w.loseLease(aj, "renew lease", err)
		}
		if aj.ctx.Err() != nil {
			return false, false // the job ended while its renewal was in flight
		}
		w.handleExecutionError(aj, "renew lease", err)
		return false, true
	}
	aj.extendLease(sent, w.leaseLength())

	w.emitUntil(aj.ctx, Event{
		Type:      EventJobHeartbeat,
		Timestamp: time.Now(),
		Data:      map[string]string{"job_id": aj.jobID},
	})
	return true, true
}

// loseLease ends an execution whose lease is lost, unless its end is being reported
// already. It returns whether it did.
func (w *Worker) loseLease(aj *activeJob, operation string, err error) bool {
	if !aj.beginSettle() {
		return false
	}
	aj.endSettle()
	w.reportLostLease(aj, operation, err)
	return true
}

// handleExecutionError reports a request about a job that failed. The caller of a
// complete or fail has claimed the settlement.
func (w *Worker) handleExecutionError(aj *activeJob, operation string, err error) {
	w.log("Failed to %s for job %s: %v", operation, aj.jobID, err)
	// "Job is already completed" says that another execution has settled it.
	if isLeaseLost(err) || isAlreadySettled(err) {
		w.reportLostLease(aj, operation, err)
		return
	}

	w.emitUntil(w.child(&w.jobsCtx), Event{
		Type:      EventWorkerError,
		Timestamp: time.Now(),
		Data: WorkerErrorData{
			Error: fmt.Errorf("failed to %s job %s: %w", operation, aj.jobID, err),
		},
	})
}

// reportLostLease tells the handler to stop, and the program: the job belongs to
// another worker, or soon will. The caller has claimed the settlement.
func (w *Worker) reportLostLease(aj *activeJob, operation string, err error) {
	if aj.cancel != nil {
		aj.cancel()
	}
	w.emitUntil(w.child(&w.jobsCtx), Event{
		Type:      EventJobLeaseLost,
		Timestamp: time.Now(),
		Data: JobLeaseLostData{
			JobID:     aj.jobID,
			QueueName: aj.queueName,
			LeaseID:   leaseIDValue(aj.leaseID),
			Operation: operation,
			Error:     err,
		},
	})
}

// errLeaseRanOut is the JobLeaseLostData.Error of a lease that ended because no
// renewal reached the server in time.
var errLeaseRanOut = errors.New("the lease ran out before it could be renewed")

// isOutage reports whether an acknowledgement is worth repeating: the server could
// not take it, or a proxy answered in its place. Only a body that is too large for
// the proxy stays too large.
func isOutage(err error) bool {
	if apiErr, ok := httpx.AsAPIError(err); ok && apiErr.StatusCode == http.StatusRequestEntityTooLarge {
		return false
	}
	return httpx.IsRetryable(err) || httpx.FromProxy(err)
}

func isLeaseExpired(err error) bool {
	var apiErr *httpx.APIError
	return errors.As(err, &apiErr) && strings.EqualFold(apiErr.Code, "LEASE_EXPIRED")
}

// isLeaseLost reports whether the server says that this execution no longer owns
// its job. Servers may answer 404 as soon as the job is back in the queue, a few
// seconds after its lease ended. A proxy's 404 says nothing about the job.
func isLeaseLost(err error) bool {
	apiErr, ok := httpx.AsAPIError(err)
	return isLeaseExpired(err) ||
		ok && apiErr.StatusCode == http.StatusNotFound && httpx.FromAPI(err)
}

// isAlreadySettled recognizes the 409 "Job is already <status>": the job is
// settled, by an earlier attempt of the same acknowledgement or by another
// execution.
func isAlreadySettled(err error) bool {
	var conflict *httpx.ConflictError
	return errors.As(err, &conflict) && !isLeaseExpired(err) && strings.HasPrefix(conflict.Message, "Job is already ")
}

// isAlready reports whether err is isAlreadySettled with one of these statuses.
func isAlready(err error, statuses ...string) bool {
	apiErr, ok := httpx.AsAPIError(err)
	if !ok || !isAlreadySettled(err) {
		return false
	}
	for _, status := range statuses {
		if strings.HasPrefix(apiErr.Message, "Job is already "+status) {
			return true
		}
	}
	return false
}

// isResultRefused reports whether a complete failed because of the result itself:
// it cannot be encoded, or the server refuses it as invalid or too large.
func isResultRefused(err error) bool {
	if err == nil {
		return false
	}
	var unencodable *json.UnsupportedTypeError
	var badValue *json.UnsupportedValueError
	var marshaler *json.MarshalerError
	if errors.As(err, &unencodable) || errors.As(err, &badValue) || errors.As(err, &marshaler) {
		return true
	}
	apiErr, ok := httpx.AsAPIError(err)
	switch {
	case !ok:
		return false
	case apiErr.StatusCode == http.StatusRequestEntityTooLarge:
		return true // also from a proxy, whose limit is just as final
	default:
		return httpx.FromAPI(err) &&
			(apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusUnprocessableEntity)
	}
}

func leaseIDValue(leaseID *string) string {
	if leaseID == nil {
		return ""
	}
	return *leaseID
}

func (w *Worker) workerHeartbeatLoop(started <-chan struct{}) {
	defer w.hbWG.Done()

	ctx := w.child(&w.hbCtx)
	select {
	case <-started:
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(w.workerHeartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// select picks at random when the tick and the shutdown arrive
			// together; do not start a heartbeat that is already canceled.
			if ctx.Err() != nil {
				return
			}
			w.sendWorkerHeartbeat(ctx)
		}
	}
}

func (w *Worker) sendWorkerHeartbeat(loop context.Context) {
	ctx, cancel := context.WithTimeout(loop, renewTimeout)
	defer cancel()

	workerID := w.WorkerID()
	if workerID == "" {
		return
	}

	// Map the worker's internal state to the backend heartbeat status enum,
	// which only accepts healthy/degraded/draining/offline. Sending "active"
	// or "stopping" is rejected with a 400 VALIDATION_ERROR.
	var status string
	switch w.state.Load().(State) {
	case StateRunning:
		status = string(resources.WorkerStatusHealthy)
	case StateStopping:
		status = string(resources.WorkerStatusDraining)
	default:
		status = string(resources.WorkerStatusOffline)
	}

	currentJobs := int(w.jobCount.Load())
	if err := w.workers.Heartbeat(ctx, workerID, &resources.WorkerHeartbeatRequest{
		CurrentJobs: currentJobs,
		Status:      &status,
	}); err != nil {
		// Shutdown cancels the heartbeat context once the jobs have drained,
		// which aborts a heartbeat in flight. That is the intended end of the
		// heartbeat loop, not a failure worth reporting.
		if loop.Err() != nil {
			return
		}
		w.log("Failed to send worker heartbeat: %v", err)
	} else {
		w.emitUntil(loop, Event{
			Type:      EventWorkerHeartbeat,
			Timestamp: time.Now(),
			Data:      map[string]string{"worker_id": workerID},
		})
	}
}

// emitUntil calls the event callbacks and waits for them, but not longer than
// ctx lasts. Shutdown ends the contexts of the worker's loops and waits for the
// loops: without this, a callback on one of them that calls Stop would wait for
// itself.
func (w *Worker) emitUntil(ctx context.Context, event Event) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.emit(event)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (w *Worker) emit(event Event) {
	w.mu.RLock()
	handlers := make([]EventHandler, len(w.eventHandlers))
	copy(handlers, w.eventHandlers)
	w.mu.RUnlock()

	for _, handler := range handlers {
		func() {
			defer func() {
				if r := recover(); r != nil {
					w.log("Event handler panic: %v", r)
				}
			}()
			handler(event)
		}()
	}
}

func (w *Worker) log(format string, args ...any) {
	if w.opts.Logger != nil {
		w.opts.Logger(format, args...)
	} else if w.opts.Debug {
		fmt.Printf("[spooled-worker] "+format+"\n", args...)
	}
}
