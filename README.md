# Spooled Go SDK

Official Go SDK for [Spooled Cloud](https://spooled.cloud) — a modern, scalable job queue and task scheduler.

[**Live Demo (SpriteForge)**](https://example.spooled.cloud) • [Documentation](https://spooled.cloud/docs)

[![Go Reference](https://pkg.go.dev/badge/github.com/spooled-cloud/spooled-sdk-go.svg)](https://pkg.go.dev/github.com/spooled-cloud/spooled-sdk-go)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

## Features

- **Idiomatic Go API** with functional options pattern
- **Full API Coverage** — A method for every endpoint of the Spooled API
- **Type Safety** — Strongly typed requests and responses
- **Context Support** — Full `context.Context` propagation
- **Automatic Retries** — Exponential backoff with jitter
- **Circuit Breaker** — Fault tolerance for unreliable networks
- **Worker Runtime** — Process jobs with concurrent workers
- **Real-time Events** — WebSocket and SSE support
- **gRPC Support** — High-performance streaming client
- **Workflow DAGs** — Complex job dependencies
- **Automatic JWT Refresh** — Single-flight token refresh

## Installation

```bash
go get github.com/spooled-cloud/spooled-sdk-go/spooled@latest
go mod tidy
```

Get the `spooled` package, not the module root: the root has no Go package, so
`go get github.com/spooled-cloud/spooled-sdk-go` records no dependencies and the
first build fails with `missing go.sum entry`. `go mod tidy` adds the go.sum
entries for the other packages you import (`spooled/worker`, `spooled/grpc`...).

**Requirements:** Go 1.26 or later

## Quick Start

### Create a Job

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/spooled-cloud/spooled-sdk-go/spooled"
    "github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
)

func main() {
    // Create client
    client, err := spooled.NewClient(
        spooled.WithAPIKey("sp_live_your_api_key"),
        // For self-hosted: spooled.WithBaseURL("https://your-server.com"),
        // and spooled.WithGRPCAddress("grpc.your-server.com:443") if you use gRPC
    )
    if err != nil {
        log.Fatal(err)
    }

    ctx := context.Background()

    // Create a job
    priority := 5
    maxRetries := 3
    result, err := client.Jobs().Create(ctx, &resources.CreateJobRequest{
        QueueName: "email-notifications",
        Payload: map[string]any{
            "to":      "user@example.com",
            "subject": "Welcome!",
            "body":    "Thanks for signing up.",
        },
        Priority:   &priority,
        MaxRetries: &maxRetries,
    })
    if err != nil {
        log.Fatal(err)
    }

    fmt.Printf("Created job: %s\n", result.ID)

    // Get job status
    job, err := client.Jobs().Get(ctx, result.ID)
    if err != nil {
        log.Fatal(err)
    }
    fmt.Printf("Status: %s\n", job.Status)
}
```

### Process Jobs with a Worker

```go
package main

import (
    "context"
    "fmt"
    "log"
    "os"
    "os/signal"
    "syscall"

    "github.com/spooled-cloud/spooled-sdk-go/spooled"
    "github.com/spooled-cloud/spooled-sdk-go/spooled/worker"
)

func main() {
    client, err := spooled.NewClient(
        spooled.WithAPIKey("sp_live_your_api_key"),
    )
    if err != nil {
        log.Fatal(err)
    }

    // Create worker
    w := worker.NewWorker(client.Jobs(), client.Workers(), worker.Options{
        QueueName:   "email-notifications",
        Concurrency: 10,
    })

    // Register job handler
    w.Process(func(ctx *worker.JobContext) (map[string]any, error) {
        fmt.Printf("Processing job %s\n", ctx.JobID)
        
        // Access payload. Check the assertion: a payload without the key would
        // otherwise panic (the worker recovers it and fails the job with the panic
        // text, but a missing field is better reported as a plain error).
        to, ok := ctx.Payload["to"].(string)
        if !ok {
            return nil, fmt.Errorf("payload has no string \"to\"")
        }
        subject, _ := ctx.Payload["subject"].(string)
        
        // Do your work here
        fmt.Printf("Sending email to %s: %s\n", to, subject)
        
        return map[string]any{"sent": true}, nil
    })

    // Handle events
    w.OnEvent(func(event worker.Event) {
        fmt.Printf("Event: %s\n", event.Type)
    })

    // Start worker
    ctx, cancel := context.WithCancel(context.Background())
    if err := w.Start(ctx); err != nil {
        log.Fatal(err)
    }

    // Graceful shutdown: on SIGTERM stop claiming, let running handlers finish
    // (up to Options.ShutdownTimeout), send their results, then deregister.
    sigCh := make(chan os.Signal, 1)
    signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
    <-sigCh

    cancel() // starts the drain; running handlers keep their contexts
    w.Stop() // blocks until the drain has finished
}
```

## Real-world examples (beginner friendly)

If you want 5 copy/paste “real life” setups (Stripe → jobs, GitHub Actions → jobs, cron schedules, CSV import, website signup), see:

- `https://github.com/spooled-cloud/spooled-backend/blob/main/docs/guides/real-world-examples.md`

## Documentation

| Guide | Description |
|-------|-------------|
| [Getting Started](#quick-start) | Installation, setup, and first job |
| [Configuration](#configuration) | All configuration options |
| [Workers](#workers) | Job processing with Worker |
| [Workflows](#workflows-dags) | Building DAGs with job dependencies |
| [gRPC](#grpc-high-performance) | High-performance streaming |
| [Real-time Events](#real-time-events) | WebSocket and SSE |
| [Error Handling](#error-handling) | Typed errors and retries |

## Examples

See the [`examples/`](examples/) directory for runnable code:

| Example | Description |
|---------|-------------|
| [`quick-start/`](examples/quick-start/) | Basic SDK usage |
| [`worker/`](examples/worker/) | Processing jobs with Worker |
| [`workflow/`](examples/workflow/) | Complex workflows with dependencies |
| [`grpc/`](examples/grpc/) | High-performance gRPC streaming |
| [`realtime/`](examples/realtime/) | Real-time event streaming |
| [`schedules/`](examples/schedules/) | Cron schedules |
| [`webhooks/`](examples/webhooks/) | Webhook configuration |
| [`api-keys/`](examples/api-keys/) | API key management |
| [`bulk-operations/`](examples/bulk-operations/) | Bulk job operations |
| [`error-handling/`](examples/error-handling/) | Error handling patterns |

Run any example with:

```bash
API_KEY=sp_live_... go run examples/quick-start/main.go
```

## Configuration

### Client Options

```go
client, err := spooled.NewClient(
    // Authentication (required - one of these)
    spooled.WithAPIKey("sp_live_..."),
    spooled.WithAccessToken("eyJ..."),
    
    // Endpoints (optional)
    spooled.WithBaseURL("https://api.spooled.cloud"),
    spooled.WithWSURL("wss://api.spooled.cloud/api/v1/ws"),
    spooled.WithGRPCAddress("grpc.spooled.cloud:443"),
    
    // Timeouts (optional)
    spooled.WithTimeout(30 * time.Second),
    
    // Retries and circuit breaker (optional, see below)
    spooled.WithRetry(retry),
    spooled.WithCircuitBreaker(breaker),
    
    // Debug logging (optional)
    spooled.WithDebug(true),
)
```

`WithRetry` and `WithCircuitBreaker` replace the whole default. A field you leave
out is zero, not the default: no retries, no jitter, breaker off. So change a copy
of the default:

```go
retry := spooled.DefaultRetryConfig() // 3 retries, 1s to 30s, with jitter
retry.MaxRetries = 5
breaker := spooled.DefaultCircuitBreakerConfig() // opens after 5 failed calls, for 30s
breaker.FailureThreshold = 10
```

`Retry-After` is honored: when the server asks for a longer wait than the backoff,
the SDK waits that long, or returns the error at once if that is more than all
retries together may wait (`MaxRetries` × `MaxDelay`). The breaker counts outages
only: no connection, no answer in time, 5xx.

Redirects are not followed. A server that answers with one gives an error with
code `REDIRECT` that names the address to use as base URL.

### Environment Variables

`spooled.NewClient` reads these when the matching option is not given; an
option wins, but an empty `WithAPIKey("")` or `WithAccessToken("")` counts as
unset, so `SPOOLED_API_KEY` still applies:

```bash
SPOOLED_API_KEY=sp_live_...                # used when neither WithAPIKey nor WithAccessToken is set
SPOOLED_BASE_URL=https://api.spooled.cloud # used when WithBaseURL is not set
SPOOLED_GRPC_ADDRESS=grpc.spooled.cloud:443 # used when WithGRPCAddress is not set (client.GRPC())
```

```go
client, err := spooled.NewClient() // everything from the environment
```

`spooledgrpc.NewClient` (the standalone gRPC client) does not read the
environment; pass `Address` and `APIKey` to it.

## Core Concepts

Optional request fields are pointers. The snippets below use this one-line
generic helper (the SDK does not export one; `types.String`, `types.Int` and
`types.Bool` in `spooled/types` cover the basic types):

```go
func ptr[T any](v T) *T { return &v }
```

### Jobs

Jobs are units of work with payloads, priorities, and retry policies:

```go
priority := 5
maxRetries := 3
timeout := 300
scheduledAt := time.Now().Add(time.Hour)

result, err := client.Jobs().Create(ctx, &resources.CreateJobRequest{
    QueueName:      "my-queue",
    Payload:        map[string]any{"data": "value"},
    Priority:       &priority,        // -100 to 100
    MaxRetries:     &maxRetries,
    TimeoutSeconds: &timeout,
    ScheduledAt:    &scheduledAt,
    IdempotencyKey: ptr("unique-key"),
})

// List jobs
jobs, err := client.Jobs().List(ctx, &resources.ListJobsParams{
    QueueName: ptr("my-queue"),
    Status:    ptr(resources.JobStatusPending),
    Tag:       ptr("billing"), // Optional: filter by a single tag
    Limit:     ptr(10),
})

// More filters (they combine with AND), and the X-Has-More paging hint
since := time.Now().Add(-24 * time.Hour)
page, err := client.Jobs().ListPage(ctx, &resources.ListJobsParams{
    Statuses:     []resources.JobStatus{resources.JobStatusFailed, resources.JobStatusDeadletter},
    JobType:      ptr("email.send"), // exact payload.job_type
    Q:            ptr("invoice"),    // ID prefix, or text in the queue name or job_type
    CreatedAfter: &since,            // also CreatedBefore; sent as RFC 3339
    Limit:        ptr(50),
})
fmt.Printf("%d jobs, more: %t\n", len(page.Jobs), page.HasMore) // next page: Offset += len(page.Jobs)

// A job's recorded lifecycle events (oldest first by default)
history, err := client.Jobs().History(ctx, jobID, &resources.JobHistoryParams{Order: ptr("desc")})
for _, event := range history.Events {
    fmt.Printf("%s %s\n", event.CreatedAt.Format(time.RFC3339), event.EventType)
}

// Cancel a job (DELETE /jobs/{id}): only pending or scheduled jobs can be cancelled;
// a job a worker is already processing is not interrupted
err = client.Jobs().Cancel(ctx, jobID)
```

An invalid filter is answered with a `400` (`*spooled.ValidationError`): an
unknown status, a `CreatedAfter` that is not earlier than `CreatedBefore`, an
unknown `OrderBy`/`OrderDir`. `Jobs().DLQ().ListPage` takes the same filters
(except status) for dead-lettered jobs.

#### Claiming jobs yourself

The worker runtime below does this for you. When you claim jobs directly,
`LeaseID` is **required** on `Complete`, `Fail`, `Heartbeat` and `RenewLease`:
the API answers a call without it with `422 VALIDATION_ERROR` ("Field
`lease_id` is required"), and one with a stale lease with `409`. The fields are
pointers only for compatibility; always pass the claimed job's `LeaseID`.

```go
reg, err := client.Workers().Register(ctx, &resources.RegisterWorkerRequest{
    QueueName: "my-queue",
    Hostname:  "host-1",
})
claimed, err := client.Jobs().Claim(ctx, &resources.ClaimJobsRequest{
    QueueName: "my-queue",
    WorkerID:  reg.ID,
    Limit:     ptr(5),
})
for _, job := range claimed.Jobs {
    // ... do the work ...
    err = client.Jobs().Complete(ctx, job.ID, &resources.CompleteJobRequest{
        WorkerID: reg.ID,
        LeaseID:  job.LeaseID,
        Result:   map[string]any{"ok": true},
    })
}
```

A claimed job that will not be run can be given back: it is claimable at once
and no retry is counted (API 0.1.134 or later). A second release, or one after
the lease was lost, is a `409` (`*spooled.ConflictError`).

```go
err = client.Jobs().Release(ctx, job.ID, &resources.ReleaseJobRequest{
    WorkerID: reg.ID,
    LeaseID:  job.LeaseID,
})
```

`Jobs().FailWithResponse` returns `WillRetry` only when the API sends it; the
REST endpoint currently answers `{"success": true}` alone, so it is `nil` there
(the job is retried while `RetryCount < MaxRetries`). The gRPC
`FailWithResponse` returns the server's decision.

### Workers

Process jobs with the built-in worker runtime:

```go
w := worker.NewWorker(client.Jobs(), client.Workers(), worker.Options{
    QueueName:         "my-queue",
    // WorkerID: optional; leave it empty for a server-generated id (see below)
    Concurrency:       10,              // Max concurrent jobs
    PollInterval:      time.Second,     // Polling frequency (see below)
    // DrainBacklog: true: do not wait for the next poll while jobs are waiting
    LeaseDuration:     30,              // Lease duration in seconds (5-3600)
    HeartbeatFraction: 0.5,             // Renew leases at 50% of their length
    ShutdownTimeout:   30 * time.Second,
})

w.Process(func(ctx *worker.JobContext) (map[string]any, error) {
    // ctx.Context - Go context with cancellation
    // ctx.JobID - Unique job ID
    // ctx.QueueName - Queue name
    // ctx.Payload - Job payload when it is a JSON object (nil otherwise)
    // ctx.RawPayload - Job payload of any JSON type (array, string, number...)
    // ctx.RetryCount - Current retry attempt
    // ctx.MaxRetries - Maximum retries
    // ctx.TimeoutSeconds - How long the handler may run
    // ctx.Log(level, message, meta) - Log messages
    // (ctx.Progress is deprecated: the API has no progress route, it returns
    // an error that matches spooled.ErrUnsupported)
    
    return map[string]any{"result": "success"}, nil
})

// Event handlers
w.OnEvent(func(event worker.Event) {
    switch event.Type {
    case worker.EventJobCompleted:
        data := event.Data.(worker.JobCompletedData)
        fmt.Printf("Job %s completed in %v\n", data.JobID, data.Duration)
    case worker.EventJobFailed:
        data := event.Data.(worker.JobFailedData)
        fmt.Printf("Job %s failed: %v (will retry: %t)\n", data.JobID, data.Error, data.WillRetry)
    case worker.EventJobLeaseLost:
        data := event.Data.(worker.JobLeaseLostData)
        fmt.Printf("Job %s lost lease %s during %s: %v\n", data.JobID, data.LeaseID, data.Operation, data.Error)
    }
})

// The worker automatically echoes the claim's LeaseID on heartbeat and settlement.
// A stale lease cancels that handler context and emits EventJobLeaseLost.
ctx, cancel := context.WithCancel(context.Background())
w.Start(ctx)

// Graceful shutdown (SIGTERM handler): cancelling ctx and calling Stop do the
// same thing, and Stop blocks until it is finished.
cancel()
w.Stop()
```

How the worker behaves:

- **Shutdown drains.** `Stop` (or cancelling the context passed to `Start`)
  stops claiming new jobs and gives running handlers up to `ShutdownTimeout` to
  finish with their contexts still live. A handler that returns in that window
  has its result sent (`complete`, or `fail` if it returned an error) before the
  worker deregisters. Only handlers still running when the timeout expires are
  canceled, and their jobs failed with `Worker shutdown timeout`. A handler that
  ignores its context keeps running (Go cannot kill a goroutine), but the worker
  stops waiting for it. `Stop` may be called during `Start` and from an event
  callback. Called from a handler, or from the callback of an event of a running
  job, it waits for that very job until `ShutdownTimeout` is over: use
  `go w.Stop()` there.
- **`PollInterval` limits the speed.** At most `Concurrency` jobs are started per
  interval, which can protect a service your handler calls. Set `DrainBacklog` for a
  worker that should work off a backlog without pauses: it then claims the next jobs
  as soon as a slot is free, as long as the queue fills its claims and at least half
  of the API's rate limit is left.
- **A lost lease ends the handler.** When the job was given to another worker, or
  its lease ran out because the server could not be reached, the handler's context
  is canceled and `EventJobLeaseLost` emitted. Whatever the handler returns then
  is not sent. A server that is only slow costs no handler: a renewal that is on
  its way gets up to 15 seconds, also when the lease ends meanwhile. In an outage a
  handler can therefore run that long beside another execution of its job.
- **One job, one end.** An execution ends with at most one of `EventJobCompleted`,
  `EventJobFailed` and `EventJobLeaseLost`. When the server takes neither the
  result nor a failure, there is only an `EventWorkerError`.
- **Panics are job failures.** A panic in a handler is recovered and the job is
  failed with the panic text (`panic: ...`); the worker and its other jobs keep
  running.
- **Job timeouts.** A job with `timeout_seconds` set is canceled and failed with
  `Job timeout exceeded` when it runs longer (`worker.EventJobTimeout`); its
  lease stops being renewed.
- **Acknowledgements are retried.** `complete`, `fail`, job heartbeats and worker
  heartbeats are retried on network errors, timeouts, `408`, `429` and `5xx`
  with the client's retry settings, and they ignore an open circuit breaker. The
  worker goes on sending a `complete` or `fail` through a longer outage, as long
  as the lease lasts (at least 60 seconds). A result that cannot be stored (not
  JSON, too large) fails the job with that reason.
- **A stop does not start new work.** A job that was claimed but not begun when
  the stop came (a claim still in flight) is given back with `release`: another
  worker can have it at once and no retry is counted. It raises no event. A
  server older than 0.1.134 cannot release, so such a job waits for the end of
  its lease there. A job already announced with `job:claimed` is run.
- **Failure text is always accepted.** An empty error becomes `Job failed` and a
  long one is cut to 4096 bytes, which is what the API stores.
- **Numbers keep their precision.** Payload and result numbers are `float64`,
  except an integer too large for a `float64` (above 2^53, such as a Discord
  ID), which arrives as a `json.Number`: `n.Int64()`.

`client.Workers().ListPage(ctx, &resources.ListWorkersParams{Limit: ptr(100)})`
returns one page and `HasMore`; `ListSummaries` returns the first 100.

`client.Workers().Get` and `ListSummaries` report each worker's
`JobsProcessed` (jobs it completed) and `JobsFailed` (failures it reported;
jobs released because a lease expired are not counted).

`WorkerID` is optional. Worker ids belong to your organization (API 0.1.134 or
later; before that, all customers shared them). Leave it empty and the server
generates a unique id on every `Start`. Give each process that runs at the same
time an id of its own.

A pinned id must be 1-128 characters from `[A-Za-z0-9._-]`, and keeping it the
same across restarts makes registration an upsert, so the process reclaims one
worker row. Without one, each restart leaves the previous row occupying your
plan's worker cap until it has been silent for 90 seconds (two minutes before
API 0.1.135) - long enough for a crash-looping worker on a tight plan to hit
`429 QUOTA_EXCEEDED` on its own registrations. To pin one, build it from a
prefix, the hostname and a random suffix, generate it once, and keep it in your
deployment config (an environment variable such as `WORKER_ID`):

```go
suffix := make([]byte, 6)
_, _ = rand.Read(suffix) // crypto/rand
host, _ := os.Hostname()
workerID := fmt.Sprintf("myapp-%s-%x", host, suffix) // e.g. myapp-web-1-3f9a0c12b7e4
```

Re-registering an id your organization already owns costs nothing against the
cap.

### Workflows (DAGs)

Orchestrate multiple jobs with dependencies:

```go
workflow, err := client.Workflows().Create(ctx, &resources.CreateWorkflowRequest{
    Name: "ETL Pipeline",
    Jobs: []resources.WorkflowJobDefinition{
        {
            Key:       "extract",
            QueueName: "etl",
            Payload:   map[string]any{"step": "extract"},
        },
        {
            Key:       "transform",
            QueueName: "etl",
            Payload:   map[string]any{"step": "transform"},
            DependsOn: []string{"extract"},
        },
        {
            Key:       "load",
            QueueName: "etl",
            Payload:   map[string]any{"step": "load"},
            DependsOn: []string{"transform"},
        },
    },
})

// Get workflow status
wf, err := client.Workflows().Get(ctx, workflow.WorkflowID)
fmt.Printf("Status: %s\n", wf.Status)

// Servers before 0.1.129 return no job keys; the create response maps them.
jobs, err := client.Workflows().Jobs().ListJobs(ctx, workflow.WorkflowID)
workflow.ApplyKeys(jobs) // fills job.Key ("extract", "transform", "load")
loadID, _ := workflow.JobID("load")
fmt.Printf("load is job %s\n", loadID)
```

`Workflows().Jobs().ListJobs`, `GetJob` and `GetJobsStatus` return the `Key` each
job was defined with. It is empty for workflows created on a server before
0.1.129: keep the create response (or `KeyByJobID()`) to translate there.

### Schedules

Run jobs on a cron schedule:

```go
schedule, err := client.Schedules().Create(ctx, &resources.CreateScheduleRequest{
    Name:           "Daily Report",
    CronExpression: "0 9 * * *",       // 9 AM daily (5-field cron)
    Timezone:       ptr("America/New_York"),
    QueueName:      "reports",
    PayloadTemplate: map[string]any{"type": "daily"},
})

fmt.Printf("Next run: %v\n", schedule.NextRunAt)

// Pause/resume
client.Schedules().Pause(ctx, schedule.ID)
client.Schedules().Resume(ctx, schedule.ID)

// Trigger immediately
client.Schedules().Trigger(ctx, schedule.ID)
```

### Queues

Manage queues and view statistics:

```go
// List queues
queues, err := client.Queues().List(ctx)

// Get queue stats
stats, err := client.Queues().GetStats(ctx, "my-queue")
fmt.Printf("Pending: %d, Processing: %d\n", stats.PendingJobs, stats.ProcessingJobs)

// Pause/resume queue
client.Queues().Pause(ctx, "my-queue", nil)
client.Queues().Resume(ctx, "my-queue")

// Delete the queue's configuration
client.Queues().Delete(ctx, "my-queue")
```

### Real-time Events

Subscribe to real-time job events via WebSocket or SSE:

```go
// WebSocket client, with the address and the credentials of client.
// (realtime.NewWebSocketClient takes its own ConnectionOptions.)
ws := client.Realtime()
defer ws.Disconnect()

ws.OnJobEvent(realtime.EventJobCompleted, func(event *realtime.JobEvent) {
    fmt.Printf("Job completed: %s\n", event.JobID)
})

ws.OnStateChange(func(state realtime.ConnectionState) {
    fmt.Printf("Connection state: %s\n", state)
})

// Subscribe works before and after Connect. Without any subscription every event
// arrives; after the last Unsubscribe none does.
ws.Subscribe(realtime.SubscriptionFilter{QueueName: "my-queue"})
if err := ws.Connect(); err != nil {
    log.Fatalf("not connected: %v", err) // or call Connect again after a while
}

// SSE client (unidirectional: the filter is set when connecting)
sse := client.RealtimeSSE()
defer sse.Disconnect()

sse.OnEvent(func(event *realtime.Event) {
    fmt.Printf("Event: %s\n", event.Type)
})

sse.ConnectWithFilter(&realtime.SubscriptionFilter{
    QueueName: "my-queue",
})
// A job.status_changed event carries OldStatus/NewStatus (and Status = NewStatus).
// sse.ConnectToJob(jobID) follows one job until it has ended, and
// sse.ConnectToQueue("my-queue") the job counts of one queue.
```

- **A connected client reconnects until you call `Disconnect`.** The server ends
  every SSE stream after 30 minutes and every WebSocket after 60.
  `ConnectionOptions.DisableAutoReconnect` turns that off, a positive
  `MaxReconnectAttempts` limits it.
- **A `Connect` that fails returns the error and stops.** Call it again, or set
  `ConnectionOptions.RetryFirstConnect`: then the client goes on trying in the
  background until you call `Disconnect`.
- **A client that cannot succeed any more says so.** When the API refuses the
  credential (a revoked key, a deleted organization), the state becomes
  `disconnected` and an event of type `realtime.EventError` carries the reason.
- Events sent while the client is not connected are lost. Read the state you need
  over REST after a reconnect (`OnStateChange`). A WebSocket receives events from
  the first `realtime.EventPing` on, which the server sends a moment after the
  connection is up.
- Handlers run one at a time, in order, and may call any method of the client,
  `Disconnect` included.
- Events up to 4 MiB are read (`ConnectionOptions.MaxMessageBytes`).
- SSE sends the API key in the `Authorization` header, never in the URL.

### gRPC (High Performance)

Use gRPC for high-throughput scenarios. TLS is on for port 443 and when a
`TLSConfig` is set, and off for any other port (so `localhost:50051` is
plaintext). **For a remote server on another port turn TLS on,** or the API key is
sent in clear text: `spooledgrpc.ClientOptions.UseTLS` or, through the high-level
client, `spooled.WithGRPCTLS(true)` / `spooled.WithGRPCOptions(...)` (custom
`tls.Config`, dial options). gRPC accepts API keys only, not access tokens. A unary
call without a deadline ends after 30 seconds. Payloads and results may hold any JSON-encodable
Go value; one that cannot be encoded returns an error instead of being dropped.
These snippets import the SDK package as `spooledgrpc`, as `examples/grpc` does:
`google.golang.org/grpc`, which a `ProcessJobs` program usually imports too (for
dial options and status codes), is also named `grpc`.

- **`LeaseID` is required** on `Complete`, `Fail` and `RenewLease`: pass the
  dequeued job's `LeaseID`. Without it the server answers `InvalidArgument`
  ("lease_id is required for job settlement").
- **`Fail` retries** the job (up to its `max_retries`) unless `NoRetry: true`,
  which dead-letters it at once. `FailWithResponse` also returns `WillRetry` and
  `NextRetryDelaySecs`. (SDK 1.4.0 never put `NoRetry` on the wire, so such jobs
  were retried; 1.5.0 sends it.)
- **`ProcessJobs`** (the bidirectional stream) settles with `pb` messages you
  build yourself. To fail a job there without a retry, pass the message through
  `spooledgrpc.SetNoRetry`, as in
  `Fail: spooledgrpc.SetNoRetry(&pb.FailRequest{JobId: id, WorkerId: w, LeaseId: lease, Error: msg})`.
  A plain `Retry: false` in a `pb.FailRequest` is not put on the wire, and the
  server retries the job. `SetNoRetry` is one-way: do not set `Retry` on the
  message afterwards (see its doc comment).
- **Payloads are protobuf `Struct`s.** A payload or result is always a JSON
  object, and numbers are doubles: an integer of 2^53 or more (a Discord or
  Snowflake ID) arrives rounded, and a job created over REST with a non-object
  payload (an array, string or number) arrives over gRPC with an empty one. Use
  the REST API for such payloads; REST keeps them exactly.
- `RegisterWorker` takes an optional stable `WorkerID`, like the REST worker.
- `Release` gives a dequeued job back without running it, with no retry counted:
  `client.Release(ctx, &spooledgrpc.ReleaseRequest{JobID: job.ID, WorkerID: workerID, LeaseID: job.LeaseID})`.
  A server older than 0.1.134 answers `Unimplemented`; a lost lease, or a second
  release, is `FailedPrecondition`.

```go
import spooledgrpc "github.com/spooled-cloud/spooled-sdk-go/spooled/grpc"

client, err := spooledgrpc.NewClient(spooledgrpc.ClientOptions{
    Address: "grpc.spooled.cloud:443",
    APIKey:  "sp_live_...",
})
defer client.Close()

// Enqueue a job
resp, err := client.Enqueue(ctx, &spooledgrpc.EnqueueRequest{
    QueueName: "high-throughput",
    Payload:   map[string]any{"data": "value"},
    Priority:  5,
})
fmt.Printf("Job ID: %s\n", resp.JobID)

// Register a worker. With WorkerID empty the server assigns an id.
host, _ := os.Hostname()
reg, err := client.RegisterWorker(ctx, &spooledgrpc.RegisterWorkerRequest{
    QueueName: "high-throughput",
    Hostname:  host,
})
workerID := reg.WorkerID

// Dequeue jobs
jobs, err := client.Dequeue(ctx, &spooledgrpc.DequeueRequest{
    QueueName: "high-throughput",
    WorkerID:  workerID,
    BatchSize: 10,
    LeaseDurationSec: 300, // 5-3600; 0 = the server default (300 s on Spooled Cloud)
})

// Echo each dequeued job's LeaseID on settlement (required).
for _, job := range jobs.Jobs {
    // Process job...
    err = client.Complete(ctx, &spooledgrpc.CompleteRequest{
        JobID: job.ID, WorkerID: workerID, LeaseID: job.LeaseID,
    })
}

// Or fail a job without a retry: it goes to the dead-letter queue now.
// failed.WillRetry reports what the server decided.
failed, err := client.FailWithResponse(ctx, &spooledgrpc.FailRequest{
    JobID: jobs.Jobs[0].ID, WorkerID: workerID, LeaseID: jobs.Jobs[0].LeaseID,
    Error: "invalid input", NoRetry: true,
})

// Stream jobs (server-side streaming)
stream, err := client.StreamJobs(ctx, "high-throughput", workerID)
if err != nil {
    log.Fatal(err)
}
for {
    job, err := stream.Recv()
    if err == io.EOF {
        break // The server ended the stream.
    }
    if err != nil {
        log.Fatal(err) // Connection lost, key refused, ctx done: this stream is over.
    }
    // Process job...
}
```

`StreamJobs` delivers **one job at a time per stream**: the server sends the next job only after the
previous one on that stream is completed, failed or released (or its lease ran out), so settle every
job and open one stream per job slot to run jobs in parallel (at most 100 open streams per
organization). `StreamJobs` cannot send a lease length, so its jobs get the server default (300 s on
Spooled Cloud). A job that can run longer than its lease must be renewed before it expires with
`client.RenewLease(ctx, &spooledgrpc.RenewLeaseRequest{JobID: ..., WorkerID: ..., LeaseID: job.LeaseID, ExtensionSecs: 300})`
(or fetched with `Dequeue` and a longer `LeaseDurationSec`, at most 3600).

### Webhooks

Configure outgoing webhooks for job events:

```go
// Create webhook. The secret signs every delivery with an X-Spooled-Signature header.
webhook, err := client.Webhooks().Create(ctx, &resources.CreateOutgoingWebhookRequest{
    Name: "Job Notifications",
    URL:  "https://your-app.com/webhooks/spooled",
    Events: []resources.WebhookEvent{
        resources.WebhookEventJobCompleted,
        resources.WebhookEventJobFailed,
    },
    Secret: ptr("whsec_..."),
})

// Test webhook
client.Webhooks().Test(ctx, webhook.ID)

// List deliveries
deliveries, err := client.Webhooks().Deliveries(ctx, webhook.ID, nil)

// Post straight to a Slack, Discord or Teams incoming-webhook URL
slack := resources.WebhookFormatSlack
alerts, err := client.Webhooks().Create(ctx, &resources.CreateOutgoingWebhookRequest{
    Name:   "Dead letters",
    URL:    "https://hooks.slack.com/services/...",
    Events: []resources.WebhookEvent{resources.WebhookEventJobDeadlettered, resources.WebhookEventWorkflowFailed},
    Format: &slack, // json (default), slack, discord or teams
})
```

Events: `job.created`, `job.started`, `job.completed`, `job.failed`,
`job.cancelled`, `job.deadlettered`, `job.retried`, `queue.paused`,
`queue.resumed`, `worker.registered`, `worker.deregistered`,
`schedule.triggered`, `workflow.completed`, `workflow.failed` and
`workflow.cancelled` (API 0.1.135; the same body as `workflow.failed`, with
status `cancelled`) (`resources.WebhookEvent*`). Event, format and status fields are string types,
so a value a newer API adds decodes as its name instead of failing; compare with
the constants rather than switching exhaustively.

The inbound side has a log too: `client.Ingest().ListDeliveries(ctx, params)`
lists the requests to `POST /webhooks/{org_id}/custom` the API accepted, newest
first, with the job each created (`Status` `created`) or matched by idempotency
key (`duplicate`). It takes `Status`, `Since`, `QueueName`, `Limit` and `Offset`
and needs an API key that is not restricted to queues.

**Webhooks disable themselves.** After 20 consecutive failed deliveries the
server sets `Enabled` to `false` and `LastStatus` to `"auto_disabled"`, and the
webhook stops receiving events. `LastStatus` is one of `"success"`, `"failed"`
or `"auto_disabled"`. Bring it back with an update:

```go
if wh.LastStatus != nil && *wh.LastStatus == "auto_disabled" {
    // Re-enabling counts against the plan webhook cap, so it can fail with
    // 429 QUOTA_EXCEEDED.
    _, err = client.Webhooks().Update(ctx, wh.ID, &resources.UpdateOutgoingWebhookRequest{
        Enabled: ptr(true),
    })
}
```

`FailureCount` is the number of consecutive failed *deliveries*, counted once
per delivery rather than once per retry attempt, so it is roughly five times
smaller than a per-attempt count for the same real-world failures - recheck any
alerting threshold you built on it. Any successful delivery resets it to `0`,
including a successful manual `RetryDelivery`.

**Clearing the signing secret is destructive.** The secret is three-state on
update: leave `Secret` nil to keep it, set `Secret` to replace it, or set
`ClearSecret` to remove it. Removing it means deliveries go out unsigned, with
no `X-Spooled-Signature` header for your receiver to verify, and there is no way
to recover the old value - set a new `Secret` to sign again.

```go
// Keeps the current secret: Secret is nil, so the field is left out entirely.
_, err = client.Webhooks().Update(ctx, webhook.ID, &resources.UpdateOutgoingWebhookRequest{
    Events: &newEvents,
})

// Replaces the secret.
_, err = client.Webhooks().Update(ctx, webhook.ID, &resources.UpdateOutgoingWebhookRequest{
    Secret: ptr("whsec_rotated"),
})

// Removes the secret. Deliveries are unsigned from here on.
_, err = client.Webhooks().Update(ctx, webhook.ID, &resources.UpdateOutgoingWebhookRequest{
    ClearSecret: true,
})
```

**Verifying a delivery.** A webhook with a secret (and a job's completion
callback with `CompletionWebhookSecret`) is sent with `X-Spooled-Timestamp`
(Unix seconds) and `X-Spooled-Signature: sha256=<hex HMAC-SHA256 of
"{timestamp}.{body}">`. `spooled.VerifyWebhookSignature` checks both, compares
in constant time, and rejects a timestamp further than the tolerance from now:

```go
http.HandleFunc("/webhooks/spooled", func(w http.ResponseWriter, r *http.Request) {
    body, err := io.ReadAll(r.Body) // the raw body, before any JSON decoding
    if err != nil {
        http.Error(w, "bad request", http.StatusBadRequest)
        return
    }
    if err := spooled.VerifyWebhookSignature(
        os.Getenv("SPOOLED_WEBHOOK_SECRET"),
        r.Header.Get(spooled.WebhookTimestampHeader),
        r.Header.Get(spooled.WebhookSignatureHeader),
        body,
        5*time.Minute,
    ); err != nil {
        http.Error(w, "invalid signature", http.StatusUnauthorized)
        return
    }
    // ... decode body and handle the event ...
    w.WriteHeader(http.StatusNoContent)
})
```

`spooled.SignWebhookPayload(secret, timestamp, body)` returns the header value
Spooled would send, for tests of your handler.

`Deliveries` is not a durable audit log: only the newest 100 deliveries per
webhook are readable, and rows are removed once they pass your plan's history
retention window (1 day on free, 7 on starter, 30 on pro, 90 on enterprise).
Copy anything you need to keep longer.

### Organizations

Manage your organization and track usage:

```go
// List organizations
orgs, err := client.Organizations().List(ctx)

// Get organization details
org, err := client.Organizations().Get(ctx, orgID)

// Get usage information
usage, err := client.Organizations().Usage(ctx, orgID)
if limit := usage.Limits.MaxJobsPerDay; limit != nil { // nil: no limit on this plan
    fmt.Printf("Jobs today: %d/%d\n", usage.Usage.JobsToday.Current, *limit)
}
```

### API Keys

Manage API keys:

```go
// List API keys
keys, err := client.APIKeys().List(ctx)

// Create new API key
key, err := client.APIKeys().Create(ctx, &resources.CreateAPIKeyRequest{
    Name: "Production Key",
})
fmt.Printf("Key: %s (save this, it won't be shown again)\n", key.Key)

// Revoke (delete) an API key
client.APIKeys().Delete(ctx, keyID)
```

## Error Handling

The SDK provides typed errors for different failure scenarios:

```go
import "github.com/spooled-cloud/spooled-sdk-go/spooled"

job, err := client.Jobs().Get(ctx, "invalid-id")
if err != nil {
    switch e := err.(type) {
    case *spooled.NotFoundError:
        fmt.Printf("Job not found: %s\n", e.Message)
    case *spooled.AuthenticationError:
        fmt.Printf("Invalid API key: %s\n", e.Message)
    case *spooled.RateLimitError:
        // 429 covers both request-rate limiting and plan-quota errors. A rate
        // limit carries Retry-After (e.RetryAfter) and the X-RateLimit-* headers
        // the API sends on every response: e.Limit, e.Remaining, e.Reset (from
        // a Unix-seconds value) and e.Scope ("organization" or "api_key").
        // A plan quota (spooled.IsQuotaExceeded) is never retried by the SDK and
        // never trips the circuit breaker; its details are in e.Quota.
        if e.IsQuotaExceeded() {
            fmt.Printf("Plan quota exceeded: %s (%d/%d on the %s plan)\n", e.Message, e.Quota.Current, e.Quota.Limit, e.Quota.Plan)
        } else {
            fmt.Printf("Rate limited (%s limit %d). Retry after %v, resets at %v\n", e.Scope, e.Limit, e.RetryAfter, e.Reset)
        }
    case *spooled.ValidationError:
        fmt.Printf("Invalid request: %s %v\n", e.Message, e.Details)
    default:
        fmt.Printf("Error: %v\n", err)
    }
}

// Methods whose operation the API does not offer (Ingest().GitHub/Stripe,
// Jobs().UpdateProgress, Organizations().ClearWebhookToken, JobContext.Progress)
// fail without a network call:
if errors.Is(err, spooled.ErrUnsupported) {
    // not supported by the Spooled API
}

// Check error types
if spooled.IsRetryable(err) {
    // Safe to retry (5xx, 408, a rate-limit 429, network errors, timeouts, and a
    // 403 or 404 of a proxy whose backend is away)
}
var netErr *spooled.NetworkError
if errors.As(err, &netErr) {
    // Network issue
}
var timeoutErr *spooled.TimeoutError
if errors.As(err, &timeoutErr) {
    // No answer within WithTimeout or before the deadline of ctx
}
if errors.Is(err, context.Canceled) {
    // The caller canceled the call; not retryable
}
```

## Development

### Using Make

```bash
# Build, lint, and test
make

# Run specific targets
make build          # Build the SDK
make test           # Run unit tests
make test-coverage  # Tests with coverage report
make lint           # Run linter
make fmt            # Format code
make examples       # Build all examples

# Integration tests (requires API_KEY)
API_KEY=sp_live_... make integration-test

# See all commands
make help
```

### Testing

```bash
# Unit tests
go test ./...

# With race detection
go test -race ./...

# With coverage
go test -cover ./...

# Integration tests (requires API key)
API_KEY=sp_live_... go run scripts/test-local/main.go

# Full production test suite (all features)
API_KEY=sp_live_... \
ADMIN_KEY=your_admin_key \
BASE_URL=https://api.spooled.cloud \
GRPC_ADDRESS=grpc.spooled.cloud:443 \
SKIP_GRPC=0 \
SKIP_STRESS=0 \
go run scripts/test-local/main.go
```

## Contributing

Contributions are welcome! Please see this repository's [CONTRIBUTING.md](CONTRIBUTING.md).

## License

Apache 2.0 - see [LICENSE](LICENSE) for details.

## Support

- 📖 [Documentation](https://spooled.cloud/docs)
- 🐛 [Issue Tracker](https://github.com/spooled-cloud/spooled-sdk-go/issues)
- 📧 [Email Support](mailto:support@spooled.cloud)
