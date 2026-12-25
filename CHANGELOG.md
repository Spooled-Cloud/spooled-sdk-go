# Changelog

All notable changes to the Spooled Go SDK will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]
### Fixed

- README: the loop of the `StreamJobs` sample ends on every error of `Recv()`. It knew only `io.EOF`
  and went on without a job, and without a pause, when the connection was lost.

## [1.9.1] - 2026-12-24
### Fixed

- A realtime client that has only an access token, and nothing to renew it with, stops when the API
  refuses that token, and reports it. It sent the refused token again without a pause.

## [1.9.0] - 2026-12-24
### Upgrading

- A worker no longer runs a job whose claim was answered after the stop began: it
  gives it back to the queue. On a server older than 0.1.134, which cannot do
  that, the job waits for the end of its lease and counts a retry.
- `resources.MaxFailureMessageLength` is now 4096 and counts bytes, not
  characters. A long text of non-ASCII characters is therefore cut earlier than
  before, at what the API stores.
- `Workers().ListSummaries` and `List` still return the first 100 workers. From
  API 0.1.135 `ListPage` returns the others.

### Added

- `Jobs().Release` and the gRPC client's `Release`: give a claimed job back
  without running it, with no retry counted (API 0.1.134 or later). The
  generated interface `pb.QueueServiceClient` is unchanged; call the RPC through
  `grpc.Client`.
- `Workers().ListPage` with `limit`, `offset` and `HasMore`.
- The webhook event `workflow.cancelled`, `Schedule.LastRunStatus` and
  `types.JobSummary.UpdatedAt` (API 0.1.135).

### Changed

- At a stop the worker gives back the jobs it has claimed and not begun.

### Fixed

- The documentation said that worker ids are shared by all customers; since API
  0.1.134 they belong to your organization.
- A failure message is cut at 4096 bytes, without splitting a character, instead
  of at 2048 characters.
- An SSE stream that froze after an early event, before the first regular sign
  from the server, was not noticed.
- The gRPC client's methods return an error for a nil request instead of
  panicking.

## [1.8.0] - 2026-12-24

### Upgrading

No exported name or type is gone, and a program that works with 1.7.0 goes on
working. These are the cases in which it can notice something:

- **Base URL.** One that redirects (`http://` to `https://`, another host) is an
  error with the code `REDIRECT`: use the address it names.
- **gRPC with a server of your own.** With `WithBaseURL` or `SPOOLED_BASE_URL` also
  set `WithGRPCAddress` (or `SPOOLED_GRPC_ADDRESS`), also when the base URL is a
  proxy in front of Spooled Cloud. A `TLSConfig` turns TLS on: remove it, or set
  `UseTLS` to false, for a server without TLS.
- **gRPC calls without a deadline** end after 30 seconds (`WithTimeout`). Give a
  longer call a context with a deadline.
- **Ids.** One that contains `/`, `\`, `?`, `#`, `%` or a control character is
  refused before anything is sent.
- **`Jobs().DLQ().Retry` with `JobIDs: []string{}`** retries nothing. Leave the
  field nil to retry by queue.
- **Errors.** A call that you canceled is not a `TimeoutError` any more: ask for
  `errors.Is(err, context.Canceled)`.
- **Waiting.** A call waits as long as the server asks for with `Retry-After`, up to
  `MaxRetries` × `MaxDelay`, and is repeated when a proxy answers 403 or 404 in
  the place of the API. Give it a context with a deadline if it has to end sooner.
  `RetryConfig{MaxRetries: -1}` sends the request once; it sent none.
- **`Start` with a context that ends during the registration** returns when the
  registration has been answered and the worker deregistered, up to 15 seconds
  later, not at once.
- **Worker events.** `job:lease_lost` comes in cases in which nothing came, or
  `job:completed`: another execution has the job or has settled it, or the lease
  ran out while the server could not be reached. The handler's context is canceled
  then. `Stop` can take longer than `ShutdownTimeout` while the result of a
  finished job cannot be delivered.
- **Worker options** with which no job was ever claimed are an error of `Start`: no
  `QueueName`, a `LeaseDuration` outside 5 to 3600 seconds.
- **Realtime.** A connection that was open once is reconnected without a limit, not
  up to 10 times: call `Disconnect` when you are done with a client, or set
  `MaxReconnectAttempts`. After the last `Unsubscribe` no event arrives. The
  `WorkerID` and `Events` of a WebSocket subscription are applied.
- **Admin calls.** `UpdateOrganization` with `IsActive: false`, which the server
  never carried out, is an error. `CreateOrganization` creates the organization with
  the limits of its plan, also with `CustomLimits`, as before: set them with
  `UpdateOrganization`. After `CreateAPIKey` with an `ExpiresAt` or a `RateLimit` look at
  these fields of the answer: nil means that an older server made a key without them.
- **`Client.GRPC` after `Close`** returns `ErrClientClosed`.

Two things are faster or more persistent only if you ask for it:
`worker.Options.DrainBacklog` and `realtime.ConnectionOptions.RetryFirstConnect`.

### Fixed

- **Realtime clients went silent after one failed reconnect.** The server ends
  every stream after a while; when the one attempt after that met an error (a
  deploy, a short outage), the client gave up for good and no error was
  returned. Once connected, the SSE and WebSocket clients now reconnect until
  `Disconnect` is called. When the API refuses the credential for good, they stop
  and send an `EventError` with the reason. A `Connect` that fails returns the
  error and stops, as before.
- **`Disconnect` followed by `Connect` could end the whole process** with
  `panic: close of closed channel`, or leave a second connection open.
  `Disconnect` during a connection attempt was undone when the attempt finished.
  All methods may now be called from any goroutine and from event handlers.
- `Jobs().RenewLease` with a nil request panicked. It now sends an empty request,
  which the server refuses, like the other calls.
- A worker whose `Start` context ended during the registration could stay
  registered. `Start` now waits up to 10 seconds for the answer and deregisters
  the worker before it returns the error.
- A server that is gone without closing the connection is noticed after about a
  minute, and the client connects again, also when that happens as soon as an SSE
  stream is open. It stayed `connected` and received nothing.
- WebSocket: `Subscribe` before `Connect` is remembered instead of failing. After
  the last `Unsubscribe` no event is delivered (every event of the organization
  used to arrive). `WorkerID` and `Events` filters work; they were dropped.
  Unsubscribing a queue no longer ends the subscription of one of its jobs.
- SSE: a filter for `EventJobStatusChanged` received nothing, because the server
  calls that event `job.status`. `Connect` on a client that is reconnecting keeps
  the filter.
- State changes reach `OnStateChange` in the order they happened.
- Realtime errors no longer repeat the access token of the connection URL.
- **A crafted id could change what a request does**: `Jobs().Cancel` with
  `../queues/orders?delete_jobs=true` asked to delete a queue. An id that is
  empty, `.` or `..`, or contains `/`, `\`, `?`, `#`, `%` or a control character
  is refused with a `ValidationError` (code `INVALID_PATH_PARAMETER`) before
  anything is sent. Queue names may hold any character and are escaped.
  `Jobs().Get(ctx, "stats")` returned an empty job; it is an error now.
- **Redirects are not followed.** A redirected `POST` or `DELETE` became a `GET`
  that reported success, and the admin key and webhook token went to the other
  host. The call now fails with code `REDIRECT` and names the address: correct
  the base URL.
- **`RetryConfig{MaxRetries: -1}` sent no request at all** and reported success.
  A negative value means no retries.
- `Retry-After` is honored on 429 and 503, also when it is longer than
  `MaxDelay`. When the server asks for more than all retries together may wait
  (`MaxRetries` × `MaxDelay`), the error comes at once.
- Timeouts and cancellations have the right error: `WithTimeout` running out is
  still a `NetworkError`, which wraps a `TimeoutError` now; a canceled call returns
  an error that wraps `context.Canceled` and is not retryable (it was a
  `TimeoutError`).
- A deadline that passes between two retries returns the server's last error
  together with `context.DeadlineExceeded`, not the deadline alone.
- **A proxy's answer while the backend restarts was taken for the API's.** An
  answer comes from the API when it has the header `X-Api-Version`, or a body with
  a `code` and a `message`. A 403 or 404 of anybody else is repeated like a 503
  and `IsRetryable` (it stays an `AuthorizationError` or a `NotFoundError`). A web
  page with status 200 is an error; `Complete` and `Fail` reported success for it.
  The worker goes on sending the result, and concludes nothing about the job.
- The circuit breaker counts outages only: not a 429, not a call the caller gave
  up. A call that met a 503 before its deadline counts, it did not before.
- `IsRetryable` looks through wrapped errors, and `errors.Is(err,
  spooled.ErrCircuitOpen)` works.
- Retry delays with jitter stay under `MaxDelay`.
- When a token refresh fails, the requests that waited for it are not repeated
  with the refused token.
- **`Jobs().DLQ().Retry` with an empty `JobIDs` list retried up to 100 jobs of
  every queue**, because the empty list was not sent. It retries nothing now; a
  nil list still means "not given".
- One row whose metadata or settings are not a JSON object made a whole list
  unreadable. The field is nil then (`Workflow.RawMetadata` has the value).
- `Schedules().List` lets the server filter and page. Schedules past the newest
  500 could not be reached. Servers before 0.1.121 cannot do that; for them it
  filters the newest 500 itself, as before.
- `Jobs().RenewLease` without a length was always refused. It keeps the length of
  the lease now.
- `Admin().UpdateOrganization` with `IsActive: false` reported success and did
  nothing. It is an error now, before anything is sent, and matches
  `spooled.ErrUnsupported`.
- Where the server leaves out one part of a request, the answer shows it, and the
  comments say so: another `Name` in `Admin().UpdateOrganization`, another
  `QueueName` in `Schedules().Update`, and an `ExpiresAt` or `RateLimit` in
  `Admin().CreateAPIKey` on an older server, which makes a permanent key.
  `CreateAPIKeyResponse` has the new field `RateLimit`; it and `ExpiresAt` are nil
  when the server did not apply them.
- `Client.Realtime` and `RealtimeSSE` use the access token the REST calls renewed,
  not the one the client was created with.
- `SpooledWorker.Start` after `Stop` returned nil and did nothing; it starts the
  worker again. `Stop` during `Start` ends the worker also when it had not begun
  yet.
- gRPC: a `TLSConfig` turns TLS on. It was ignored on every port but 443, and the
  API key went out in clear text. A client with a base URL of its own and no gRPC
  address gets an error instead of sending its key to Spooled Cloud, and so does
  one with just an access token, which the gRPC API does not accept.
- gRPC: a unary call without a deadline ends after `WithTimeout` (30 seconds by
  default); it could wait for ever. `GRPCOptions.Timeout` had no effect and now
  limits one attempt to connect. `Client.GRPC` after `Close` returns
  `ErrClientClosed` instead of opening a connection nobody closes. Unix sockets
  use plaintext.
- **`Worker.Stop` from an event callback never returned** (`worker:error`,
  `job:claimed`, `worker:heartbeat`), and neither did any later `Stop`. During
  `Start` it did nothing: the worker started afterwards and took jobs. Now
  `Start` returns an error and the worker is deregistered.
- **Jobs of a claim that `Stop` cut off stayed leased** until the lease ended and
  lost a retry, or were dead-lettered without having run. A claim in flight may
  finish now, and its jobs are run.
- **An outage of a few seconds threw finished work away.** A `complete` or `fail`
  the server does not take is sent again while the lease lasts (at least for 60
  seconds), and the lease is renewed meanwhile.
- **A handler ran on after its job had been given to another worker**, because
  the server answers 404 once the job is back in the queue. The worker now
  treats that as a lost lease: it cancels the handler's context and emits
  `job:lease_lost`. It does the same when the lease has run out and no renewal was
  answered; one that is on its way still gets its 15 seconds, so a slow server
  costs no handler.
- A job has one end: at most one of `job:completed`, `job:failed` and
  `job:lease_lost` is emitted for an execution.
- A result the server cannot store (not encodable as JSON, too large) fails the
  job with that reason. It was dropped, and the handler run again and again.
- A `fail` whose answer was lost is reported as `job:failed`, not as an error. A
  `complete` answered with "Job is already completed" or "already deadletter" is
  reported as `job:lease_lost` unless an earlier attempt of the same call may have
  reached the server: another execution settled the job.
- A worker with leases of more than four minutes was shown as offline: its
  heartbeat followed the lease. It now follows the interval the server asks for.
- `HeartbeatFraction` is limited to 0.9; from 1 on every lease ended before its
  renewal. `Start` refuses a negative `Concurrency` or `PollInterval` (the latter
  panicked), a `LeaseDuration` outside 5 to 3600 seconds, with which every claim
  fails, and an empty `QueueName`.
- A job that ends while its lease is being renewed no longer emits a
  `worker:error`. Two executions of the same job in one worker are both given
  back when the shutdown timeout expires.

### Changed

- `ConnectionOptions.MaxReconnectAttempts` has no limit by default (it was 10). A
  positive value is honored as before.
- Realtime handlers run one at a time.
- The module graph no longer contains `oapi-codegen/runtime` and what it needs;
  nothing in the SDK used it.
- Newer dependencies, which every program that builds the SDK gets:
  `google.golang.org/grpc` 1.86.0, `github.com/coder/websocket` 1.8.17,
  `golang.org/x/net` 0.65.0, `x/sys` 0.51.0, `x/text` 0.45.0 and a newer
  `google.golang.org/genproto/googleapis/rpc`. x/net 0.64.0 fixes GO-2026-7051 and
  GO-2026-7052. The Go version needed is the same, 1.26.
- Documentation: `WithRetry` and `WithCircuitBreaker` replace the whole default, so
  a config with only some fields set turns jitter, retries or the breaker off.
  README and examples change a copy of `DefaultRetryConfig()` instead.

### Added

- `DrainBacklog` in `worker.Options` and `SpooledWorkerOptions`: the worker claims
  the next jobs of a backlog as soon as a slot is free, not once per
  `PollInterval`, while at least half of the rate limit is left and no claim was
  answered with 429 in the last 30 seconds.
- `ConnectionOptions.RetryFirstConnect` makes the realtime clients go on trying in
  the background when the first `Connect` has failed.
- `SSEClient.ConnectToJob` and `ConnectToQueue`; job counts in `QueueEvent`,
  `Status` and `CurrentJobID` in `WorkerEvent`; `ConnectionOptions.TokenSource`.
- `SpooledWorkerOptions`: `OnEvent`, `WorkerID`, `Logger`, `Debug`. Its jobs have
  `TimeoutSeconds` and `Status`. `JobContext.TimeoutSeconds`.
- `Jobs().GetStatsForQueue`, `Billing().CreateCheckoutSession`,
  `Auth().CompleteSignup`, `Organizations().StartBillingEmailVerification` and
  `VerifyBillingEmail`, `Ingest().ListDeliveriesPage`.
- `UpdateAPIKeyRequest.ClearQueues`, `UpdateOrganizationRequest.ClearSettings` and
  `AdminUpdateOrganizationRequest.ClearCustomLimits` send the empty value, which
  an empty list or map never did.
- Request fields: `WorkflowJobDefinition.ExpiresAt`,
  `UpdateQueueConfigRequest.Settings`, `StartEmailLoginRequest.TurnstileToken`,
  gRPC `EnqueueRequest.Tags`.
- Response fields the SDK dropped: `QueueStats.DeadletterJobs`,
  `JobSummaryStats.Scheduled`, `HealthResponse.GRPC`, `Scheduler` and `Version`,
  `MeResponse.Organization`, `CreateAPIKeyResponse.RateLimit`, `APIKey.IsSystem`,
  `ScheduleRun.JobStatus`, `VerifyEmailResponse.UnverifiedOrgExists`, the usage
  figures of the admin organization calls, `APIError.RetryAfter`.
- gRPC: `ClientOptions.CallTimeout`, `WorkerHeartbeatWithResponse`.

## [1.7.0] - 2026-11-16

Fixes from testing the published 1.6.0 against production, plus two additions:
the client now reads the environment variables the README always documented,
and webhook receivers get a signature check.

### Fixed

- **Every worker example used a worker id another customer could own.** Worker
  ids are one namespace across all Spooled organizations, so `worker-1`,
  `os.Getenv("HOSTNAME")` and similar fixed ids were rejected with `409`
  ("This worker_id cannot be used") on first run. The README, `examples/worker`
  and `examples/grpc` now leave the id empty (the server generates one) or show
  how to build one unique to you, and the `WorkerID` docs say ids are global.
  The worker itself already sent no id when none was set.
- **`go get github.com/spooled-cloud/spooled-sdk-go` failed the first build**
  with `missing go.sum entry`: the module root has no package, so nothing was
  recorded. The README now says `go get
  github.com/spooled-cloud/spooled-sdk-go/spooled@latest` followed by
  `go mod tidy`.
- **`SPOOLED_API_KEY`, `SPOOLED_BASE_URL` and `SPOOLED_GRPC_ADDRESS` were
  documented but never read**, so `spooled.NewClient()` failed with
  `no authentication configured`. `NewClient` now reads them (see Added).
- **gRPC `Job` dropped most of the proto job.** `GetJob`, `Dequeue` and
  `StreamJobs` jobs now carry `Status` (as a `resources.JobStatus`, empty for
  `JOB_STATUS_UNSPECIFIED`), `Result`, `LastError`, `OrganizationID`,
  `CreatedAt`, `ScheduledAt`, `StartedAt`, `CompletedAt`, `AssignedWorkerID` and
  `IdempotencyKey`.
- **`Schedules().Create` returned zero `MaxRetries`, `TimeoutSeconds`,
  `OrganizationID` and `CreatedAt`** when the request left them to the server,
  because `POST /schedules` answers with the id, name, cron expression and next
  run only. `Create` now reads the schedule back (see Changed) and returns the
  stored values.
- **Realtime `Event.Timestamp` was always zero.** The server puts `timestamp`
  inside `data`; the SSE and WebSocket clients now read it from there when the
  event has no top-level timestamp. `Event` has no `UnmarshalJSON` method, so a
  struct of yours that embeds it still decodes all its fields.
- **`examples/api-keys` and `examples/error-handling` tested a key with
  `Health()`**, which needs no authentication, so a revoked or invalid key
  looked valid. They now call `Queues().List`.
- README snippets called a `ptr()` helper that was never defined; the README
  now defines it once. The retired Go Report Card badge is removed.
- `Jobs().List`, `ListPage` and `DLQ().List` document that the API returns job
  summaries: `Payload`, `Result`, `Tags`, `UpdatedAt` and the lease, worker and
  workflow fields are not filled; use `Jobs().Get` for the full job.

### Changed

- **`Schedules().Create` makes a second request.** After `POST /schedules` it
  sends one `GET /schedules/{id}` to read the stored schedule back. The `GET`
  is a single attempt, without retries or backoff. If it fails, `Create` still
  returns the schedule built from the create response and the request with a
  nil error (the schedule exists), unless `ctx` is done by then: it then
  returns that schedule together with `ctx.Err()`.

### Added

- `spooled.NewClient` reads `SPOOLED_API_KEY` when neither `WithAPIKey` nor
  `WithAccessToken` is given, `SPOOLED_BASE_URL` when `WithBaseURL` is not
  given, and `SPOOLED_GRPC_ADDRESS` when `WithGRPCAddress` is not given. An
  option wins; an empty `WithAPIKey` or `WithAccessToken` counts as unset, so
  `SPOOLED_API_KEY` still applies. Constants `spooled.EnvAPIKey`, `EnvBaseURL` and
  `EnvGRPCAddress` name them. A program that sets one of these variables for
  another purpose and builds a client without the matching option now picks it
  up.
- `spooled.VerifyWebhookSignature(secret, timestampHeader, signatureHeader,
  body, tolerance)` checks `X-Spooled-Signature` (`sha256=` + hex HMAC-SHA256 of
  `"{timestamp}.{body}"`) and the `X-Spooled-Timestamp` age, comparing in
  constant time. `spooled.SignWebhookPayload` computes the header for tests;
  `WebhookSignatureHeader`, `WebhookTimestampHeader`, `DefaultWebhookTolerance`
  and the `ErrWebhook*` errors come with them.

## [1.6.0] - 2026-10-15

Signed completion webhooks, the workflow job fields the API already returns, and
a DLQ retry that can be capped and reports what it skipped. The release is
additive: every change is a new optional field on a request or a response, and
code that compiles against 1.5.1 still compiles and sends the same requests.

### Fixed

- **`Workflows().Jobs().ListJobs` and `GetJob` kept only a job's id, queue,
  status, dependencies and timestamps.** `GET /workflows/{id}` also returns
  each job's `payload`, `result`, `error`, `attempt` and `timeout_ms`; they were
  dropped when the response was decoded. `resources.WorkflowJob` now has
  `Payload`, `Result`, `Error` (a `*WorkflowJobError` with `Type`, `Message` and
  `Stack`), `Attempt` and `TimeoutSeconds`. `TimeoutSeconds` is the API's
  `timeout_ms` converted to seconds, like `CreateJobRequest.TimeoutSeconds`: a
  positive value under one second is reported as 1, and an unset timeout is 0.
- **A partial DLQ retry looked like a full one.** When reviving a dead-lettered
  workflow step would pass the plan's `max_workflows`, the API leaves that job in
  the DLQ and still answers HTTP 200. `RetryDLQResponse` dropped the
  `skipped_jobs` ids, so the only sign was a `RetriedCount` lower than expected.
  `RetryDLQResponse.SkippedJobs` now carries them.

### Added

- `CreateJobRequest.CompletionWebhookSecret` (`completion_webhook_secret`, in
  `spooled/resources` and `spooled/types`): signs the completion callback with
  `X-Spooled-Signature`. Left unset, it is not sent and the API delivers the
  callback unsigned.
- `RetryDLQRequest.Limit` (`limit`, in `spooled/resources` and `spooled/types`):
  caps how many jobs one call retries. Without it every call used the API
  default of 100, which is also the maximum.

## [1.5.1] - 2026-10-13

A dependency security release. The SDK's code and API are unchanged from 1.5.0
apart from the version string. A module's `require` lines set the minimum
versions for every program that builds it, so a program that depends on 1.5.0
builds with the vulnerable versions below unless something else (or the program
itself) requires newer ones; 1.5.1 raises those minimums to fixed versions.

### Security

- `google.golang.org/grpc` v1.81.0 -> v1.84.0. Fixes GO-2026-6348 (heap
  exhaustion from fragmented HTTP/2 DATA frames, fixed in v1.83.1) and
  GO-2026-6061 (xDS RBAC engine and HTTP/2 server transport, fixed in v1.82.1),
  both reachable from the SDK's gRPC client, plus GO-2026-6443 and GO-2026-6441.
- `golang.org/x/net` v0.53.0 -> v0.61.0. Fixes GO-2026-6617, GO-2026-6612,
  GO-2026-6611 and GO-2026-6603 (HTTP/2, fixed in v0.60.0), all reachable
  through gRPC's HTTP/2 transport, plus GO-2026-6610, GO-2026-5942,
  GO-2026-5030, GO-2026-5029, GO-2026-5028, GO-2026-5027, GO-2026-5026 and
  GO-2026-5025.
- `golang.org/x/text` v0.36.0 -> v0.43.0 (GO-2026-5970, GO-2026-6629).
- `golang.org/x/sys` v0.43.0 -> v0.49.0 (GO-2026-5024).
- `google.golang.org/protobuf` v1.36.11 -> v1.36.12, and
  `google.golang.org/genproto/googleapis/rpc` to v0.0.0-20260706201446-f0a921348800
  (required by grpc v1.84.0).

`govulncheck ./...` reported 6 vulnerabilities called from the SDK, 5 more in
imported packages and 8 more in required modules against 1.5.0; against 1.5.1 it
reports none.

### Changed

- **The module now requires Go 1.26** (`go 1.26.0` in `go.mod`, was
  `go 1.25.0`). `golang.org/x/net` v0.60.0, the first version with the HTTP/2
  fixes above, requires Go 1.26, as do the current `x/text` and `x/sys`. Go 1.25 left upstream support when Go 1.27 was released. A program
  that requires this version and declares `go 1.25` has its `go` line raised to
  1.26.0 by `go get`; a Go 1.25 toolchain then downloads a newer one when
  `GOTOOLCHAIN` allows it, and fails when it is `local`.
- CI tests on Go 1.26 and 1.27 (it tested only 1.25); lint, build and the
  release workflow use Go 1.27. The gosec scan is pinned to the v2.29.0 release
  instead of the `master` branch.

## [1.5.0] - 2026-10-12

Catches the SDK up with backend 0.1.122 and fixes what the production check of
1.4.0 found. The release is additive with one exception:
`resources.ListJobsParams` and `types.ListJobsParams` are no longer comparable.
The new `Statuses []JobStatus` field is a slice, and a struct with a slice field
cannot be compared with `==` or used as a map key, which both types could be in
1.4.0 (every field was a pointer). Code that does either with a
`ListJobsParams` value no longer compiles; compare the fields, or use
`*ListJobsParams`, whose pointers still compare. Everything else that compiles
against 1.4.0, including code that builds `spooled/grpc/pb` messages itself,
still compiles.

### Fixed

- **gRPC `FailRequest.NoRetry` now dead-letters the job.** The backend made
  `FailRequest.retry` an `optional bool` (absent = retry per `max_retries`), but
  the SDK generated a plain proto3 `bool`, whose `false` is never put on the
  wire: the server read every `NoRetry: true` as "retry". `Fail` now always
  sends `retry` explicitly: `true` by default, and for `NoRetry` an explicit
  `false` (field 4 = 0, carried as an unknown field so that
  `pb.FailRequest.Retry` stays a `bool`). The contract tests decode the request
  the way the backend declares it and check presence, not `GetRetry()`, which
  could not tell the two apart.
- `lease_id` is required on REST complete, fail and heartbeat (`422
  VALIDATION_ERROR` without it, since backend 0.1.121; it was a `409` before)
  and on gRPC `Complete`, `Fail` and `RenewLease` (`InvalidArgument`, since
  backend 0.1.100). The doc comments said "when set" and "nil = legacy
  worker_id fence"; they now say it is required. The field types are unchanged.
  `examples/grpc` passes `job.LeaseID` (it failed every completion yet printed
  "complete!") and exits non-zero when a settlement fails.
- `Workflows().Jobs().ListJobs`, `GetJob` and `GetJobsStatus` returned an empty
  `Key` for every job: `GET /workflows/{id}` carries no job key. `Key` is now
  `omitempty` and documented as empty, and `CreateWorkflowResponse` gains
  `KeyByJobID()`, `JobID(key)` and `ApplyKeys(jobs)` to map keys from the create
  response (the same approach as the Node and Python SDKs). `examples/workflow`
  prints the keys again.
- A graceful worker shutdown no longer logs `Failed to send worker heartbeat:
  context canceled`: a heartbeat in flight when the drain ends is cancelled on
  purpose.
- `scripts/test-local` matches the current API: it echoes each claim's lease on
  every settlement, accepts `sp_live_` / `sp_test_` keys and a token-protected
  `/metrics` (401), checks that gRPC `NoRetry` dead-letters, and skips the steps
  that create an organization or a billing portal session against production
  unless `RUN_UNSAFE_TESTS=1`. `scripts/test-production.go` finds the module root
  on Windows too.

### Added

- `ListJobsParams`: `Statuses` (sent as one comma-separated `status`), `Q`,
  `JobType`, `CreatedAfter`, `CreatedBefore` (sent as RFC 3339), `OrderBy` and
  `OrderDir`. `ListDLQParams`: `Tag`, `Q`, `JobType`, `CreatedAfter`,
  `CreatedBefore`. The API answers an invalid filter with `400`.
- `Jobs().ListPage` and `Jobs().DLQ().ListPage` return a `JobsPage` with
  `HasMore` from the `X-Has-More` header. `List` is unchanged.
- `Jobs().History(ctx, id, *JobHistoryParams)`: a job's recorded lifecycle
  events (`GET /jobs/{id}/history`, `Order` asc/desc, `Limit`, `Offset`), with
  `HasMore`.
- `Worker` and `WorkerSummary` (and `spooled/types`): `JobsProcessed` and
  `JobsFailed`.
- Outgoing webhooks: `WebhookFormat` (`json`, `slack`, `discord`, `teams`) as
  `Format` on the webhook and on create/update requests, and the events
  `WebhookEventJobDeadlettered`, `WebhookEventJobRetried`,
  `WebhookEventWorkflowCompleted` and `WebhookEventWorkflowFailed`.
- `Ingest().ListDeliveries`: the inbound webhook log (`GET /webhooks/deliveries`,
  filters `Status`, `Since`, `QueueName`, `Limit`, `Offset`), as
  `InboundWebhookDelivery` rows.
- `RateLimitError.Scope` from `X-RateLimit-Scope` (`organization` or `api_key`).
- gRPC: `Client.FailWithResponse` returns the server's `WillRetry` and
  `NextRetryDelaySecs`; `RegisterWorkerRequest.WorkerID` sends a stable worker
  id.
- gRPC: `grpc.SetNoRetry(*pb.FailRequest)` for code that builds
  `pb.FailRequest` itself, such as a `ProcessJobs` stream: it makes the failure
  dead-letter the job. A plain `Retry: false` is not put on the wire, and the
  server retries the job. `SetNoRetry` is one-way: setting `Retry` on the message
  afterwards puts a second field 4 on the wire, and the last value wins (still
  `false`, because the unknown field is written last).
- `spooled/types`: `LeaseID` on `ClaimedJob`, `CompleteJobRequest`,
  `FailJobRequest` and `HeartbeatJobRequest`; the new list filters,
  `JobHistoryEvent`, `InboundWebhookDelivery`, webhook `Format` and events.

### Documentation

- README: the rate-limit section said the API sends only `Retry-After`; it sends
  `X-RateLimit-Limit`, `-Remaining`, `-Reset` (Unix seconds) and `-Scope` too,
  and `RateLimitError` carries them. The README used `WithRetryConfig`,
  `IsRetryableError`, `IsNetworkError`, `IsTimeoutError`, `APIKeys().Revoke`,
  `Queues().Purge`, `QueueStats.Pending` and `[]resources.WorkflowJob` in a
  workflow definition, none of which compile; every Go snippet now builds
  against the SDK. New sections cover the required `LeaseID`, list filters and
  history, workflow keys, webhook formats, the inbound log and the gRPC payload
  limits.
- gRPC payloads and results are `google.protobuf.Struct`: always a JSON object,
  numbers are doubles (integers of 2^53 or more arrive rounded), and a job
  created over REST with a non-object payload arrives over gRPC with an empty
  one. Use REST for those payloads.
- `FailJobResponse.WillRetry` / `NextRetryDelaySec` are documented as nil
  against Spooled Cloud: `POST /jobs/{id}/fail` answers `{"success":true}` only.

### Notes

- `spooled/grpc/pb` is regenerated from backend proto
  `proto/spooled.proto` (commit f84174e, sha256
  f2b5844b505e0f9c76a58ec281d98c4f062bf0f1f7c0cfdb5c834e6c64977bc3) with
  protoc 36.2 (libprotoc), protoc-gen-go v1.36.11 and protoc-gen-go-grpc v1.6.0.
  `pb.RegisterWorkerRequest` gains `WorkerId *string` and `GetWorkerId()`. One
  line differs from the backend on purpose: `scripts/generate_grpc.sh` keeps
  `FailRequest.retry` a plain `bool` (the backend's `optional bool` would turn
  `pb.FailRequest.Retry` into a `*bool` and break code that sets or reads it),
  and `TestProto_MatchesBackendProto` accepts only that difference.
- The test fixture API key is now `sp_test_000000000000000000000000000000`, so
  secret scanners no longer flag the test files.

## [1.4.0] - 2026-10-10

A reliability pass on the worker, the transport, gRPC and the realtime clients,
from a deep bug hunt against the backend contract. Read **Behaviour changes**
before upgrading a worker: shutdown now waits for running handlers.

### Behaviour changes

- **`Stop` drains instead of cancelling.** `Worker.Stop()` and cancelling the
  context passed to `Start` used to cancel every in-flight job context first, so
  context-aware handlers returned `context canceled` and the job was reported
  failed (a job on its last retry went straight to the dead-letter queue during a
  routine deploy). Now they stop claiming, let running handlers finish for up to
  `ShutdownTimeout` with their contexts live, send `complete` / `fail` for every
  handler that returns in that window, and deregister last. Only handlers still
  running at the timeout are cancelled, and their jobs are failed with
  `Worker shutdown timeout`. Cancelling `Start`'s context begins the same drain by
  itself; `Stop` blocks until it is done. `SpooledWorkerOptions` gains
  `ShutdownTimeout`.
- **Handler panics fail the job instead of crashing the process.** The panic is
  recovered, the job is failed with `panic: <value>`, and the worker keeps
  running (SDKGP-02).
- **Job timeouts.** A claimed job with `timeout_seconds > 0` is cancelled and
  failed with `Job timeout exceeded` when its handler runs longer
  (`EventJobTimeout`, `JobTimeoutData`); its lease is no longer renewed and the
  concurrency slot is released.
- **Acknowledgements are retried.** `complete`, `fail`, job heartbeats and worker
  heartbeats retry on network errors, timeouts, `408`, `429` and `5xx` with the
  client's retry settings, and they are sent even while the circuit breaker is
  open. A repeat that meets the server's `409 Job is already ...` after a lost
  response counts as delivered. `408` is now retryable for every request.
- **A plan quota is not transient.** A `429 QUOTA_EXCEEDED` (or a `429` without
  `Retry-After` carrying a plan-limit body) is never retried and no longer
  counts against the circuit breaker, so a full plan cannot block acks.
  `RateLimitError` gains `Quota *QuotaInfo` and `IsQuotaExceeded()`; it still
  matches `IsRateLimitError`. `spooled.IsQuotaExceeded` is new.
- **Failure text is always accepted.** `Jobs().Fail` / `FailWithResponse` and the
  gRPC `Fail` send `Job failed` for an empty message and truncate anything over
  2048 characters on a character boundary; the API rejected both with 400, which
  left the job `processing` until its lease expired. `resources.CoerceFailureMessage`
  is exported.
- **Realtime clients reconnect by default.** A `ConnectionOptions` built without
  `AutoReconnect: true` used to stay disconnected for good after the first drop,
  and the server ends every stream after 30 minutes. Reconnecting is now on unless
  `DisableAutoReconnect: true`; `AutoReconnect` is deprecated and ignored. The
  reconnect counter now resets only after a connection stayed up for 10 s, so
  `MaxReconnectAttempts` can trip.
- **gRPC `Fail` retries by default.** proto3 turned an omitted `Retry` into
  `false`, which dead-letters on the first failure. `FailRequest.NoRetry` is the
  new opt-out; `Retry` is deprecated and ignored.
- **gRPC TLS default.** TLS is used for port 443 (or no port) and plaintext for
  every other port. `localhost:50051` was dialed with TLS because of an inverted
  guard. Use `grpc.ClientOptions.UseTLS`, or `spooled.WithGRPCTLS` /
  `WithGRPCOptions` (`GRPCOptions{UseTLS, TLSConfig, DialOptions, Timeout}`,
  also `Config.GRPC`) with `Client.GRPC()`, for a TLS endpoint on another port.
- **Large integers survive.** Job payload/result/tag numbers decode as `float64`
  exactly as before, except an integer above 2^53 (a Discord ID, a bigint key),
  which is now a `json.Number` instead of a silently rounded `float64`. Code that
  type-asserts such a value as `float64` must accept `json.Number` (`n.Int64()`).

### Fixed

- `Queues().GetStats` failed for any queue that had completed jobs:
  `avg_processing_time_ms` is fractional and was typed `*int`. It, and the
  dashboard `avg_wait_time_ms` / `avg_processing_time_ms` in `spooled/types`, are
  now `*float64` (SDKGP-01).
- gRPC `Enqueue` / `Complete` created the job with `{}` (and lost results) when a
  payload held a `[]string`, `map[string]string`, `time.Time` or struct, and
  reported success. Values are JSON-encoded first, and a value that cannot be
  encoded is returned as an error (SDKGP-04).
- `JobEvent.Status` is filled from `new_status` on `job.status_changed`
  (`OldStatus`, `NewStatus`, `DurationMs`, `Timestamp` added); a non-object
  `result` no longer drops the whole event (`RawResult` has it, `Result` stays the
  object view) (SDKGP-08).
- SSE read the stream with a 64 KiB line limit and WebSocket with a 32 KiB message
  limit, so one large `job.completed` result tore the connection down. Both now
  read up to `MaxMessageBytes` (default 4 MiB) (SDKGP-07).
- The SSE client sends the API key as `Authorization: Bearer`, not in `?api_key=`
  where it reached proxy and CDN logs (SDKGP-18).
- `SpooledWorker.Start` after a failed registration returned `nil` and nothing
  polled; it now returns the error and can be called again. The low-level
  `Worker.Start` is retryable too (SDKGP-09).
- The worker passes non-object payloads to handlers: `JobContext.RawPayload`
  holds any JSON value, and `SpooledWorker` hands it to `Job.Payload` (SDKGP-11).
- `Schedules().List` and `Webhooks().Deliveries` sent `queue_name`, `is_active`,
  `status` and `offset`, which the API ignores, so an offset loop re-read the
  first page forever. They send only what the API honors and apply the filters
  and `Offset` / `Limit` locally (SDKGP-14).
- `RetryPolicy` used one `*rand.Rand` from many goroutines, a data race under
  `-race` in the default configuration (SDKGP-15).
- A cancelled non-idempotent request (a claim poll cancelled at shutdown) no
  longer counts as a circuit-breaker failure.
- `Client.Close` closes the lazily dialed gRPC connection.
- The worker no longer panics on `LeaseDuration * HeartbeatFraction` under one
  second (a zero-length ticker), caps its claim `limit` at the API maximum of 100
  and falls back to `unknown` for an empty hostname.
- SSE: an `event:` line without data no longer leaks its type onto the next event.
- `Health().Liveness()` / `Readiness()` return a `Status` (`alive` / `ready`) for
  the empty 200 the API sends.

### Deprecated

These methods call routes the API does not have. They now fail immediately,
without a network call, with a typed `*resources.UnsupportedError` that matches
`errors.Is(err, spooled.ErrUnsupported)` (`spooled.IsUnsupportedError`), instead
of a 404 that looks like an outage (SDKGP-10, SDKGP-13):

- `Jobs().UpdateProgress` and `JobContext.Progress`: the API has no job progress
  route. A handler that returned the error from `Progress` was failing every job
  with a 404 already; return progress in the result or use `JobContext.Log`.
- `Ingest().GitHub`, `Ingest().Stripe`: the API serves only
  `POST /webhooks/{org_id}/custom`.
- `Organizations().ClearWebhookToken`: the API always answers 422. Rotate with
  `RegenerateWebhookToken`.
- `UpdateScheduleRequest.QueueName` is ignored by the API (documented).

`Ingest().Custom` always got 401 because the API requires the organization's
webhook token. Set `CustomWebhookRequest.WebhookToken` (or call
`CustomWithToken`); without a token `Custom` returns
`resources.ErrWebhookTokenRequired` before any request.

### Migration

- A reconnecting realtime client that you turned off with `AutoReconnect: false`
  must now set `DisableAutoReconnect: true`.
- gRPC code that relied on `FailRequest{}` dead-lettering must set
  `NoRetry: true`; `Retry: true` can simply be removed.
- A gRPC server on a non-443 port that terminates TLS needs `UseTLS` / `WithGRPCTLS(true)`.
- Do not call `Worker.Stop` from inside a handler or event callback; it waits for
  handlers.

## [1.3.1] - 2026-09-26

### Fixed

- **`Jobs().DLQ().Purge` always failed.** The API requires `"confirm": true`
  on `POST /jobs/dlq/purge`, and `PurgeDLQRequest` had no such field, so every
  purge was rejected as a validation error. `Purge` now always sends it (calling
  `Purge` is the confirmation) without mutating the caller's request, and a nil
  request purges the whole DLQ. `PurgeDLQRequest` also gains the `OlderThan` and
  `Limit` filters the API accepts.

### Notes

- `Jobs().Heartbeat` with `LeaseDurationSec` left nil was a 422 on API versions
  before 0.1.115; from 0.1.115 the server applies the default lease (30 s).
- The SSE client already sends `?queue=` / `?job_id=` to `/api/v1/events`; with
  API 0.1.114+ that stream carries job events, so `OnJobEvent` handlers fire.

## [1.3.0] - 2026-09-10

A contract-parity pass against the backend: every fix below is a place where
this SDK's route, request shape, or response mapping disagreed with what the API
actually serves. Pair it with backend `0.1.112`, which supplies the response
fields several of these now read.

### Breaking

- **JSON-valued fields are now `any` instead of `map[string]any`.** The API
  types job payloads, results, tags, schedule payload templates, workflow job
  payloads and worker/workflow metadata as `serde_json::Value`, so a JSON
  array, string, number or boolean is valid in all of them. Modelling these as
  a Go map meant `encoding/json` refused to decode such a value at all —
  `GET /jobs/{id}` on a job with an array payload returned an error rather than
  the job — and the SDK could not send one either. Affected exported fields:
  `Job.Payload` / `.Result` / `.Tags`, `ClaimedJob.Payload`,
  `CreateJobRequest.Payload` / `.Tags`, `BulkJobItem.Payload`,
  `CompleteJobRequest.Result`, `WorkflowJobDefinition.Payload`, and the
  schedule payload/tags/metadata fields, in both `spooled/types` and
  `spooled/resources`. Code that constructs these with a map literal still
  compiles; code that indexes them directly needs a type assertion first
  (`payload, ok := job.Payload.(map[string]any)`).
- **`resources.CustomWebhookResponse.Created` was removed**, replaced by
  `QueueName` and `Status`. The field was never populated: the endpoint
  answered `200` with an empty body, so `Created` was always `false`.

### Fixed

- `Ingest().Custom` / `CustomWithToken` now map OpenAPI `WebhookResponse`
  (`job_id`, `queue_name`, `status`). They previously required `{job_id,
  created}` (an empty 200 looked like a failure), then returned `error` only and
  dropped the job id the API actually sends. An empty 200 — a backend older than
  `0.1.112` — still maps to a zero response rather than an error.
- `Auth().VerifyEmail` now maps the tagged `{type: login|signup}` body,
  including `signup_token` for new emails. It previously unmarshalled only
  token fields, so a signup response left `AccessToken` empty and dropped
  the token needed for `POST /auth/signup/complete`.
- `Auth().Logout` now sends the refresh token in the body. Without it the
  access token is blacklisted but `/auth/refresh` still mints a new pair, so
  logout did not end the session. The stored refresh token is used when the
  argument is omitted, matching the Node, PHP, and Python SDKs.
- `Auth().Validate` now maps `claims.org_id` / `api_key_id` / `queues` / `exp`
  onto `OrganizationID` / `APIKeyID` / `Queues` / `ExpiresAt`. It previously
  looked for top-level `organization_id` and `expires_at`, which the API never
  sends, so a valid token unmarshalled as empty IDs.
- `Auth().CheckEmail` now calls `GET /auth/check-email?email=`. It previously
  POSTed to `/auth/email/check`, which is not a backend route, so every check
  404'd. The response now also reads `available` and `signup_enabled`.
- `Auth().StartEmailLogin` now reads `message` and `email_sent_to` from
  `POST /auth/email/start`. It previously typed a `success` field the API never
  sends, so a successful send unmarshalled as `Success: false`.
- `Organizations().GetWebhookToken` / `RegenerateWebhookToken` now call
  `GET/POST /organizations/webhook-token`. They previously used
  `/organizations/{id}/webhook-token`, which is not a backend route, so every
  call 404'd. `ClearWebhookToken` now POSTs `/organizations/webhook-token/clear`
  with `confirm: true` instead of DELETE on the missing id path.
- `Organizations().Usage` now calls `GET /organizations/usage`. It previously
  used `/organizations/{id}/usage`, which is not a backend route, so every
  call 404'd.
- `Organizations().CheckSlug` now calls `GET /organizations/check-slug?slug=`.
  It previously requested `/organizations/check-slug/{slug}`, which is not a
  backend route, so every check 404'd. The response now reads `valid`,
  `error`, and `suggestion` instead of `slug`/`message`, which the API never
  sends.
- `Jobs().List` / `Jobs().DLQ().List` now map `attempt` onto `RetryCount`.
  List/DLQ summaries send `attempt`, not `retry_count`, so every listed job
  looked like it had never been retried. They also read the `job_type` and
  `last_error` that backend `0.1.112` adds to `JobSummary`.
- `Jobs().BatchStatus` now reads `queue_name`, `retry_count`, `created_at`,
  and `completed_at`. `GET /jobs/status` always sent those fields; the SDK
  previously decoded only `id` and `status`.
- `Queues().UpdateConfig` now sends `PUT /queues/{name}/config`. It previously
  PUT to `/queues/{name}`, which is not a backend route.
- `Workflows().Get` now reads the workflow's jobs from `GET /workflows/{id}`,
  and `Workflows().Jobs().GetDependencies` unmarshals
  `GET /jobs/{id}/dependencies` in the shape the API sends. Workflow progress
  counts are read from `progress`, which is where `total`/`completed`/`failed`
  live; there is no top-level `total_jobs`.
- `Schedules().Create` maps its response onto an active schedule instead of
  leaving `IsActive` false on a schedule the server had already started.
- `Admin().UpdateOrganization` now sends `PATCH /admin/organizations/{id}` (the
  route is PATCH, not PUT) and `Admin().DeleteOrganization` sends the
  `hard_delete` query parameter.
- `Admin().GetStats` now reads nested `{organizations, jobs, workers, system}`
  from `GET /admin/stats`. It previously typed flat `total_organizations` /
  `total_jobs` fields the API never sends, so every count unmarshalled as 0.
- `Admin().GetPlans` now decodes the flat `PlanLimits` array from
  `GET /admin/plans`. It previously typed a nested `{limits, price, description}`
  wrapper the API never sends, so every limit unmarshalled as 0.
- `Metrics()` scrapes `GET /metrics` as Prometheus text rather than trying to
  decode it as JSON.

### Changed

- Regenerated `internal/openapi` types from the current backend OpenAPI spec.

## [1.2.0] - 2026-08-16

### Added

- Optional stable `worker_id` on worker registration. Supplying the same id
  across restarts makes registration an upsert, so a restarting worker reuses
  its row instead of leaving the old one against the plan worker cap until the
  stale-worker reaper clears it (~2 minutes). Omitting it keeps the previous
  behaviour of a server-minted UUID. An id owned by another organization
  returns 409.
- `auto_disabled` in the outgoing-webhook `last_status` domain. The backend now
  disables a webhook after 20 consecutive failed deliveries; re-enable it by
  setting `enabled: true`, which is charged against the plan webhook cap and can
  therefore return `429 QUOTA_EXCEEDED`.

### Changed

- Webhook updates can now express clearing the signing secret distinctly from
  leaving it alone. Backend 0.1.111 treats an explicit `null` as a destructive
  clear, so an untouched secret must be omitted rather than serialised.
- `failure_count` on outgoing webhooks is now counted once per delivery rather
  than once per retry attempt, so for the same failures it is roughly 5x smaller
  than before.
- Documented that `last_used` on API keys is coarse (written at most once per
  key per five minutes) and that webhook delivery history is retained by plan
  rather than kept indefinitely.

### Note

- Backend 0.1.111 no longer accepts API keys in the query string on REST
  endpoints. This SDK sends credentials as an `Authorization` header on REST;
  SSE and WebSocket connections continue to use the query string, which the
  backend still supports for those routes.

## [1.1.0] - 2026-07-19

### Added

- Added `Workers().ListSummaries()` for the worker list endpoint's summary response shape; legacy `List()` remains for compatibility.
- Added `grpc.Int32()` helper for building the new pointer fields on `EnqueueRequest`.

### Changed

- **BREAKING (Go API):** gRPC `EnqueueRequest.MaxRetries` / `TimeoutSeconds` are now `*int32` so `nil` explicitly means "use server `QUEUE_DEFAULT_*`". This is a source-level clarity change only — plain proto3 `int32` zero values were never serialized, so wire bytes are unchanged, and an explicit `0` remains inexpressible over gRPC. Migration: replace `MaxRetries: 3` with `MaxRetries: grpc.Int32(3)`.

### Fixed

- Worker detail decoding now covers `queue_names` and `updated_at`, matching the backend's stable public worker detail response.
- `Workers().Deregister()` now calls `POST /api/v1/workers/{id}/deregister` (the route the backend serves) instead of `DELETE /api/v1/workers/{id}`, which always returned 405 and left the worker registered.

## [1.0.21] - 2026-07-12

### Fixed

- Removed two stale macOS executables that were tracked at the repository root and therefore distributed inside Go module archives.
- Added ignore rules preventing those local build outputs from being recommitted.
- Added release identity validation for strict SemVer tags, the embedded SDK version, and dated changelog entries.
- Expanded maintainer release guidance with runtime/User-Agent, both worker paths, proxy, checksum, and module-archive verification.
- Clarified the `v1.0.10` retraction as tag-mutation provenance ambiguity rather than asserting a currently observable proxy-content mismatch.

## [1.0.20] - 2026-07-12

### Fixed

- **Worker execution identity is immutable for the lifetime of each lease.**
  Heartbeat, completion, failure, cancellation, and cleanup now use the exact
  execution captured at claim time. An older execution of the same job cannot
  borrow a replacement lease token or delete the replacement from active work.
- **Lease expiry cancels handlers immediately.** A typed `LEASE_EXPIRED`
  heartbeat response cancels that exact handler context, stops renewal, and
  emits `job:lease_lost` with the rejected operation and lease identity.
- **Settlement events reflect backend confirmation.** `job:completed` and
  `job:failed` are emitted only after the backend accepts settlement. An
  execution canceled by lease loss skips settlement after its handler returns,
  avoiding stale requests and duplicate events. Rejected settlement emits
  `job:lease_lost` for lease conflicts or `worker:error` for other errors, and
  confirmed failure events populate `WillRetry` from the backend response or
  claim-time retry state when that response field is unavailable.
- Added same-job/two-lease ordering, stale-heartbeat cancellation, rejected
  settlement, and in-process gRPC wire-field regression tests.

## [1.0.19] - 2026-07-11

### Added

- **Lease fencing token support** (backend v0.1.94, audit F9). Claim/dequeue
  responses now carry a `lease_id` fencing token, and the SDK echoes it back on
  complete/fail/heartbeat/renew so an operation succeeds only if the worker
  still holds the job's current lease (a stale token is rejected with 409
  `LEASE_EXPIRED` over REST, `FAILED_PRECONDITION` over gRPC). REST:
  `ClaimedJob.LeaseID` plus optional `LeaseID` on `CompleteJobRequest`,
  `FailJobRequest`, `HeartbeatRequest`, and `RenewLeaseRequest`; the polling
  worker captures the token at claim time and sends it automatically. gRPC:
  regenerated stubs with the new `lease_id` fields; the wrapper `Job` exposes
  `LeaseID`, and `CompleteRequest`/`FailRequest`/`RenewLeaseRequest` accept it.
  Omitting the token preserves the legacy worker_id-only fence, so existing
  code keeps working unchanged.

## [1.0.18] - 2026-07-09

### Changed

- No functional/library changes over 1.0.17. Test-only lint fix (`noctx`): the
  credential-trim test now uses `http.NewRequestWithContext`. Published as a new
  version because pkg.go.dev tags are immutable (a re-tag of 1.0.17 is not
  possible), so the CI-green tree ships as 1.0.18.

## [1.0.17] - 2026-07-09

### Fixed

- **Real-time events now dispatch to typed handlers.** The server tags events
  with PascalCase variant names (`JobCreated`, `JobStatusChange`, `QueueStats`,
  `WorkerHeartbeat`, …), but the SDK only recognized dotted names, so typed
  `OnJobEvent`/`OnQueueEvent`/`OnWorkerEvent` handlers never fired (only the
  catch-all `OnEvent` did). Incoming event types are now normalized to the SDK's
  canonical dotted names (`job.created`, `job.status_changed`, `queue.stats`,
  `worker.heartbeat`, `worker.registered`, `worker.deregistered`,
  `system.health`, `ping`, `error`) on both the WebSocket and SSE transports
  before dispatch. Unknown/future types still pass through to `OnEvent`.
- **WebSocket subscribe/unsubscribe no longer stall.** The client sent
  `{"type":"subscribe",...}` and then blocked up to 10s waiting for a
  `"subscribed"` acknowledgement the server never sends — hanging every reconnect
  resubscribe. It now sends the server's expected
  `{"cmd":"subscribe","queue","job_id"}` (and the `unsubscribe` equivalent)
  fire-and-forget, recording the filter for replay on reconnect without waiting
  on a reply.
- **Validation errors with array `details` are parsed correctly.** A 400 body of
  the backend's shape `{"code":"VALIDATION_ERROR","details":[{"field":…}]}` has
  `details` as an ARRAY. The decoder previously typed `details` as an object, so
  the whole JSON decode failed and silently dropped `Code`, `Message`, and
  `Details`. The decoder now tolerates `details` being either an array or an
  object: an object is used as-is and an array is exposed under
  `err.Details["errors"]`, with `Code`/`Message` populated either way.
  `spooled.IsValidationError` and `spooled.AsSpooledError` work as expected.

## [1.0.16] - 2026-07-09

### Fixed

- **Credentials are trimmed of surrounding whitespace.** API keys, access tokens,
  and refresh tokens read from a file or environment variable often carry a
  trailing newline; the client now trims them at config resolution (an
  all-whitespace value is treated as unset). Prevents a cryptic failure such as
  Go's `net/http: invalid header field value` on a newline-tainted key.

## [1.0.15] - 2026-07-08

### Fixed

- **Realtime no longer logs in on every WebSocket (re)connect.** The WebSocket
  client exchanged its API key for a JWT via `POST /api/v1/auth/login` on each
  connect and reconnect, so a reconnect storm could hammer the rate-limited
  login endpoint into a 429 and prevent realtime from recovering. The JWT is
  now cached together with its decoded `exp` claim and reused across
  reconnects; the client only re-logs in when no token is cached, the cached
  token is at or near expiry (60s leeway), or the server rejects it (401/403 on
  the WebSocket upgrade). Concurrent reconnects coalesce into a single login
  instead of stampeding the endpoint. A statically configured access token is
  still used verbatim without any login.

## [1.0.14] - 2026-07-08

### Fixed

- **Typed error helpers now match the errors the client actually returns.** The
  public `spooled.*Error` types were a parallel hierarchy the client never
  produced, so `spooled.IsNotFoundError`, `IsValidationError`,
  `IsAuthenticationError`, `IsRateLimitError`, `IsSpooledError`, and
  `AsSpooledError` always reported no match against real API errors (only the
  interface-based `IsRetryable` worked). The public error types are now aliases
  for the concrete types the transport returns, so every `Is*Error` helper,
  `AsSpooledError`, and the documented `errors.As(err, &spooled.RateLimitError{})`
  pattern classify real 4xx/5xx responses correctly.

### Added

- `spooled.IsAuthorizationError` (403), `spooled.IsConflictError` (409),
  `spooled.IsPayloadTooLargeError` (413), and `spooled.IsServerError` (5xx)
  classifiers to round out the public error API.

### Changed

- `examples/error-handling` no longer imports the unreachable `internal/httpx`
  package; it now demonstrates error classification using only the public
  `spooled` API.

## [1.0.13] - 2026-07-08

### Fixed

- **Realtime WebSocket authentication.** The client sent auth in an
  `Authorization`/`X-API-Key` header the `/ws` endpoint ignores, so realtime never
  connected. It now exchanges an API key for a JWT via `POST /api/v1/auth/login`
  and dials `?token=<jwt>`.
- **SSE** authenticates with the `?api_key=` query param (the backend does not read
  `X-API-Key`).
- **Worker heartbeat** sends a valid status (`healthy`/`draining`/`offline`) instead
  of the rejected `active`/`stopping`.
- **Data race** on the access token: reads/writes are now guarded by a mutex.
- **Circuit breaker** no longer counts non-retryable 4xx as failures and records one
  outcome per call instead of one per retry attempt; half-open probes are bounded.
- **429** handling honors the `Retry-After` header.
- **`WithRetry`** no longer resets the other retry fields when only `MaxRetries` is set.
- **Reconnect** backoff can no longer integer-overflow to zero, and a scheduled
  reconnect no longer fires after `Disconnect()`.

## [1.0.12] - 2026-07-07

### Changed

- Migrated the WebSocket dependency from the deprecated `nhooyr.io/websocket`
  to the maintained `coder/websocket` fork.
- The default worker version now reports the SDK release (`1.0.12`) instead of
  a hardcoded `1.0.0`.

### Fixed

- Corrected the API key prefix in the config comment (`sp_`, not `sk_`).

## [1.0.0] - 2025-01-18

### Added

- **Core SDK**
  - `spooled.NewClient()` with functional options pattern
  - Full REST API coverage for all Spooled endpoints
  - Type-safe request/response structures
  - Context propagation for all operations

- **Jobs**
  - Create, get, list, cancel jobs
  - Bulk enqueue operations
  - Job priority and scheduling
  - Idempotency key support
  - Retry configuration
  - Dead Letter Queue (DLQ) management

- **Workers**
  - Worker registration and heartbeat
  - High-level `Worker` runtime with job processing
  - Concurrent job processing with configurable concurrency
  - Graceful shutdown support
  - Progress reporting and logging

- **Queues**
  - List and get queue details
  - Queue statistics (pending, processing, completed, failed)
  - Pause/resume queues
  - Queue configuration updates

- **Workflows**
  - Create workflows with DAG dependencies
  - Fan-out/fan-in patterns
  - Workflow status tracking
  - Cancel and retry workflows

- **Schedules**
  - Cron-based job scheduling
  - Timezone support
  - Pause/resume schedules
  - Manual trigger execution
  - Execution history

- **Webhooks**
  - Outgoing webhook configuration
  - Event filtering by queue
  - Webhook testing
  - Delivery history and retries

- **Real-time Events**
  - WebSocket client for bidirectional events
  - SSE client for server-sent events
  - Automatic reconnection with backoff
  - Event filtering and subscriptions

- **gRPC**
  - High-performance gRPC client
  - Enqueue/dequeue operations
  - Worker registration via gRPC
  - Queue statistics

- **Authentication**
  - API key authentication
  - JWT token support with automatic refresh
  - Admin key support for admin endpoints

- **Reliability**
  - Automatic retries with exponential backoff
  - Circuit breaker for fault tolerance
  - Configurable timeouts
  - Request ID tracking

- **Error Handling**
  - Typed errors (NotFoundError, ValidationError, etc.)
  - Error inspection helpers (IsRetryableError, etc.)
  - Rate limit handling with retry-after

### Documentation

- Comprehensive README with examples
- Package-level godoc documentation
- Runnable examples for all major features
- Integration test suite

## [1.0.3] - 2025-01-18

### Fixed

- Fixed all golangci-lint errors for clean CI builds
- Removed unused code (functions, variables, imports)
- Fixed code formatting across all files (gofmt)
- Removed deprecated `rand.Seed` call (auto-seeded in Go 1.20+)
- Updated linter exclusions for test files, scripts, and deprecation warnings

## [1.0.2] - 2025-01-18

### Fixed

- SDK validation now accepts both `sk_live_`/`sk_test_` (production keys) and `sp_live_`/`sp_test_` (for documentation examples that avoid GitHub secret scanning)
- Removed deprecated `check-shadowing` option from golangci-lint config (v1.64+ compatibility)

## [1.0.11] - 2026-05-05

### Fixed

- CI workflow: scope coverage to packages with tests via `-coverpkg`,
  drop Go 1.24 from matrix to match the module's minimum Go version
  (avoids `covdata` toolchain error during `go test -coverprofile`)

### Retracted

- v1.0.10 — release activity occurred on more than one tag target, making
  provenance ambiguous after the externally visible tag was moved; use v1.0.11+

## [1.0.10] - 2026-05-05 [RETRACTED]

### Added

- Client `Realtime()` method returning `RealtimeClient` (WebSocket)
- Client `RealtimeSSE()` method returning `*SSEClient`
- Auth helper preferring access token over API key for realtime connections
- `normalizeRealtimeWSURL` for smart WebSocket URL resolution

## [1.0.9] - 2025-12-21

### Changed

- Added Live Demo (SpriteForge) link to README

## [1.0.8] - 2025-12-20

### Added

- Tag filtering support for job listing

## [1.0.7] - 2025-12-19

### Fixed

- Removed trailing newlines from CI, linter, changelog, contributing, and security files

## [1.0.6] - 2025-12-18

### Changed

- Linked backend real-world examples from documentation

## [1.0.4] - 2025-12-18

### Fixed

- Use fake test keys to avoid GitHub push protection false positives

## Planned

- Batch operations optimization
- Streaming job results
- Enhanced metrics integration
- OpenTelemetry tracing support

[1.1.0]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.1.0
[1.0.21]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.21
[1.0.20]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.20
[1.0.19]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.19
[1.0.18]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.18
[1.0.17]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.17
[1.0.16]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.16
[1.0.15]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.15
[1.0.14]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.14
[1.0.13]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.13
[1.0.12]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.12
[1.0.11]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.11
[1.0.10]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.10
[1.0.9]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.9
[1.0.8]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.8
[1.0.7]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.7
[1.0.6]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.6
[1.0.4]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.4
[1.0.3]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.3
[1.0.2]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.2
[1.0.0]: https://github.com/spooled-cloud/spooled-sdk-go/releases/tag/v1.0.0
[Unreleased]: https://github.com/spooled-cloud/spooled-sdk-go/compare/v1.9.1...HEAD
