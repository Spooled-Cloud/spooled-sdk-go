// Package worker provides job processing runtime for Spooled queues.
package worker

import (
	"context"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/version"
)

// State represents the worker state.
type State string

const (
	StateIdle     State = "idle"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateStopped  State = "stopped"
	StateError    State = "error"
)

// Options configures a worker.
type Options struct {
	// QueueName is the name of the queue to process
	QueueName string
	// WorkerID is an optional stable worker identity (1-128 chars from
	// [A-Za-z0-9._-]). Keep it the same across restarts and registration
	// upserts a single worker row, so a restarting process reclaims its
	// identity. Leave it empty and the server mints a fresh UUID on every
	// Start, which leaves the previous row occupying the plan worker cap
	// until the stale-worker reaper clears it (roughly two minutes).
	// Worker ids are global across all Spooled organizations, so pick one
	// nobody else can: a fixed name such as "worker-1" or a bare hostname may
	// already be taken, and registration then fails with 409.
	WorkerID string
	// Hostname is the worker hostname (default: auto-detected)
	Hostname string
	// WorkerType is an identifier for this worker type
	WorkerType string
	// Concurrency is the maximum concurrent jobs (1-100, default: 5)
	Concurrency int
	// PollInterval is the polling interval (default: 1s). Every poll claims as many
	// jobs as there are free slots, so at most Concurrency jobs are started per
	// PollInterval, unless DrainBacklog is set.
	PollInterval time.Duration
	// DrainBacklog makes the worker claim the next jobs as soon as a slot is free
	// when its last claim was filled, instead of waiting for the next poll. It does
	// so while at least half of the API's rate limit is left and no claim was
	// answered with 429 in the last 30 seconds. PollInterval then matters only for a
	// queue that is (almost) empty. Leave it off if PollInterval protects a service
	// your handler calls.
	DrainBacklog bool
	// LeaseDuration is the job lease duration in seconds (5-3600, default: 30). The
	// worker renews leases in time. When it cannot reach the server, a handler is
	// canceled once its lease has ended; a renewal that is on its way may take up to
	// 15 seconds, so it can run that long beside another execution of the job.
	LeaseDuration int
	// HeartbeatFraction is how often a running job's lease is renewed, as a
	// fraction of LeaseDuration (default: 0.5, at most 0.9: a larger value would
	// let the lease end before its renewal).
	HeartbeatFraction float64
	// ShutdownTimeout is how long Stop (and cancelling the context given to
	// Start) lets running handlers finish before they are cancelled and their
	// jobs failed with "Worker shutdown timeout" (default: 30s). Handlers that
	// finish inside the window are completed or failed normally.
	ShutdownTimeout time.Duration
	// Version is the worker version string
	Version string
	// Metadata is additional worker metadata
	Metadata map[string]string
	// Debug enables debug logging
	Debug bool
	// Logger is a custom logger function
	Logger func(msg string, args ...any)
}

// DefaultOptions returns options with sensible defaults.
func DefaultOptions() Options {
	return Options{
		Concurrency:       5,
		PollInterval:      1 * time.Second,
		LeaseDuration:     30,
		HeartbeatFraction: 0.5,
		ShutdownTimeout:   30 * time.Second,
		WorkerType:        "go",
		Version:           version.Version,
	}
}

// JobContext provides context and utilities for job handlers.
type JobContext struct {
	// Context is the Go context with cancellation
	Context context.Context
	// JobID is the unique job identifier
	JobID string
	// QueueName is the queue this job belongs to
	QueueName string
	// Payload is the job payload when it is a JSON object, and nil for any other
	// JSON value (array, string, number, boolean, null). Use RawPayload to read
	// those.
	Payload map[string]any
	// RawPayload is the decoded job payload whatever its JSON type: a
	// map[string]any for an object, a []any for an array, a string, a float64, a
	// bool, or nil. Integers too large for a float64 (above 2^53) arrive as
	// json.Number so IDs are not rounded; every other number is a float64.
	RawPayload any
	// RetryCount is the current retry attempt number
	RetryCount int
	// MaxRetries is the maximum number of retries
	MaxRetries int
	// TimeoutSeconds is how long the handler may run before the worker fails the
	// job (0 means no limit).
	TimeoutSeconds int
	// Progress is not supported: the Spooled API has no job progress route. It
	// returns an *resources.UnsupportedError (it matches resources.ErrUnsupported
	// with errors.Is) and makes no request. Returning that error from a handler
	// fails the job, so remove the call. Return progress in the job result or
	// report it with Log.
	//
	// Deprecated: the API cannot store job progress.
	Progress func(percent float64, message string) error
	// Log logs a message at the specified level
	Log func(level string, message string, meta map[string]any)

	// Internal fields
	workerID string
	worker   *Worker
}

// JobHandler is a function that processes a job.
// Return an error to fail the job, or nil/result to complete it.
type JobHandler func(ctx *JobContext) (map[string]any, error)

// Event types for worker events.
type EventType string

const (
	EventWorkerStarted EventType = "worker:started"
	EventWorkerStopped EventType = "worker:stopped"
	EventWorkerError   EventType = "worker:error"
	EventJobClaimed    EventType = "job:claimed"
	EventJobStarted    EventType = "job:started"
	EventJobCompleted  EventType = "job:completed"
	EventJobFailed     EventType = "job:failed"
	// EventJobTimeout is emitted when a job runs longer than its timeout_seconds.
	// The handler's context is canceled and the job is failed with "Job timeout
	// exceeded"; EventJobFailed follows once the API accepts the failure.
	EventJobTimeout EventType = "job:timeout"
	// EventJobProgress is never emitted: the API has no job progress route.
	//
	// Deprecated: job progress is not supported.
	EventJobProgress  EventType = "job:progress"
	EventJobHeartbeat EventType = "job:heartbeat"
	// EventJobLeaseLost says that another worker has the job, or soon will. Every
	// execution ends with at most one of job:completed, job:failed and
	// job:lease_lost. When the server takes neither a result nor a failure, there
	// is only a worker:error.
	EventJobLeaseLost    EventType = "job:lease_lost"
	EventWorkerHeartbeat EventType = "worker:heartbeat"
)

// Event is emitted by the worker during processing.
type Event struct {
	Type      EventType
	Timestamp time.Time
	Data      any
}

// WorkerStartedData is emitted when the worker starts.
type WorkerStartedData struct {
	WorkerID  string
	QueueName string
}

// WorkerStoppedData is emitted when the worker stops.
type WorkerStoppedData struct {
	WorkerID string
	Reason   string
}

// WorkerErrorData is emitted on worker errors.
type WorkerErrorData struct {
	Error error
}

// JobClaimedData is emitted when a job is claimed.
type JobClaimedData struct {
	JobID     string
	QueueName string
}

// JobStartedData is emitted when job processing starts.
type JobStartedData struct {
	JobID     string
	QueueName string
}

// JobCompletedData is emitted when a job completes.
type JobCompletedData struct {
	JobID     string
	QueueName string
	Result    map[string]any
	Duration  time.Duration
}

// JobTimeoutData is emitted when a job exceeds its timeout_seconds.
type JobTimeoutData struct {
	JobID          string
	QueueName      string
	TimeoutSeconds int
	Duration       time.Duration
}

// JobFailedData is emitted when a job fails.
type JobFailedData struct {
	JobID     string
	QueueName string
	Error     error
	Duration  time.Duration
	WillRetry bool
}

// JobLeaseLostData is emitted when this execution no longer owns the job lease:
// the backend says so, or no renewal was answered before the lease ran out. The
// handler's context is canceled; whatever it returns is not sent.
type JobLeaseLostData struct {
	JobID     string
	QueueName string
	LeaseID   string
	Operation string
	Error     error
}

// JobProgressData describes a job progress update.
//
// Deprecated: job progress is not supported by the API, so it is never emitted.
type JobProgressData struct {
	JobID   string
	Percent float64
	Message string
}

// EventHandler is a callback for worker events. The worker waits for it, so a
// slow one slows the worker down. It may call Worker.Stop; see there for the
// events of a running job.
type EventHandler func(event Event)
