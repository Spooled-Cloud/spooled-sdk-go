// Package grpc provides a gRPC client for the Spooled API.
package grpc

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/spooled-cloud/spooled-sdk-go/spooled/grpc/pb"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
)

// Client is the gRPC client for Spooled.
type Client struct {
	conn         *grpc.ClientConn
	queueClient  pb.QueueServiceClient
	workerClient pb.WorkerServiceClient
	apiKey       string
}

// ClientOptions configures the gRPC client.
type ClientOptions struct {
	// Address is the gRPC server address (e.g., "grpc.spooled.cloud:443")
	Address string
	// APIKey is the API key for authentication
	APIKey string
	// UseTLS forces TLS on or off. When nil, TLS is used when TLSConfig is set and
	// for port 443 (and for an address with no port, which gRPC dials on 443).
	// Every other port, localhost:50051 included, and a unix socket get plaintext.
	// For a TLS endpoint on another port, such as ":8443", set UseTLS or a
	// TLSConfig: without them the API key is sent there in clear text.
	UseTLS *bool
	// TLSConfig is custom TLS configuration (optional). Setting it turns TLS on,
	// unless UseTLS says otherwise.
	TLSConfig *tls.Config
	// DialOptions are additional gRPC dial options
	DialOptions []grpc.DialOption
	// Timeout is how long one attempt to connect may take (default: 30s). NewClient
	// does not wait for the connection: a server that cannot be reached is an error
	// of the first call.
	Timeout time.Duration
	// CallTimeout ends a unary call whose context has no deadline of its own
	// (default: 30s; negative: no limit). Streams are not limited.
	CallTimeout time.Duration
}

// DefaultCallTimeout is the default ClientOptions.CallTimeout.
const DefaultCallTimeout = 30 * time.Second

// DefaultAddress is the default gRPC server address.
const DefaultAddress = "grpc.spooled.cloud:443"

// NewClient creates a new gRPC client.
func NewClient(opts ClientOptions) (*Client, error) {
	if opts.Address == "" {
		opts.Address = DefaultAddress
	}
	if opts.Timeout == 0 {
		opts.Timeout = 30 * time.Second
	}

	if opts.CallTimeout == 0 {
		opts.CallTimeout = DefaultCallTimeout
	}

	// Determine TLS setting. A caller who gives a TLS configuration wants TLS: it
	// used to be ignored on every port but 443, and the key went out in clear text.
	useTLS := opts.TLSConfig != nil || defaultUseTLS(opts.Address)
	if opts.UseTLS != nil {
		useTLS = *opts.UseTLS
	}

	params := grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: opts.Timeout}
	dialOpts := []grpc.DialOption{grpc.WithConnectParams(params)}
	if opts.CallTimeout > 0 {
		dialOpts = append(dialOpts, grpc.WithChainUnaryInterceptor(limitCall(opts.CallTimeout)))
	}

	// Add TLS credentials
	if useTLS {
		tlsConfig := opts.TLSConfig
		if tlsConfig == nil {
			tlsConfig = &tls.Config{
				MinVersion: tls.VersionTLS12,
			}
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)))
	} else {
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	// Add custom dial options
	dialOpts = append(dialOpts, opts.DialOptions...)

	conn, err := grpc.DialContext(context.Background(), opts.Address, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC client: %w", err)
	}

	return &Client{
		conn:         conn,
		queueClient:  pb.NewQueueServiceClient(conn),
		workerClient: pb.NewWorkerServiceClient(conn),
		// gRPC metadata (like HTTP headers) rejects '\r' / '\n' at the transport
		// layer with an opaque error. Trim here so callers who construct
		// `ClientOptions` directly (bypassing spooled.resolveConfig) don't get
		// an inscrutable failure from a stray newline in their API key.
		apiKey: strings.TrimSpace(opts.APIKey),
	}, nil
}

// limitCall gives a call without a deadline one, so that a server that accepts it
// and never answers does not block the caller for ever.
func limitCall(limit time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// defaultUseTLS decides whether to use TLS when the caller did not say. Only the
// standard TLS port, or no port at all (gRPC then dials 443), gets TLS; a
// development server on any other port, "localhost:50051" included, is plaintext.
//
// The earlier check meant to skip TLS for localhost but had the condition
// inverted, so "localhost:50051" was dialed with TLS and failed its first RPC
// with "first record does not look like a TLS handshake".
func defaultUseTLS(address string) bool {
	if strings.HasPrefix(address, "unix:") || strings.HasPrefix(address, "unix-abstract:") {
		return false // the socket never leaves this machine
	}
	target := address
	// Strip a resolver scheme such as "dns:///host:443".
	if i := strings.LastIndex(target, "/"); i >= 0 {
		target = target[i+1:]
	}
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		// No port (or an unparsable one): gRPC dials 443.
		return true
	}
	return port == "443"
}

// Close closes the gRPC connection.
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// withAuth adds authentication metadata to the context.
func (c *Client) withAuth(ctx context.Context) context.Context {
	if c.apiKey != "" {
		return metadata.AppendToOutgoingContext(ctx, "x-api-key", c.apiKey)
	}
	return ctx
}

// errNilRequest is what a method answers when it is called without a request.
func errNilRequest(method string) error {
	return fmt.Errorf("spooled/grpc: %s: request is nil", method)
}

// Queue Service Methods

// EnqueueRequest is the request for enqueueing a job.
//
// MaxRetries and TimeoutSeconds are optional pointers:
//   - nil → field omitted on the wire; backend applies QUEUE_DEFAULT_*
//   - non-nil → value sent (backend still maps <=0 to QUEUE_DEFAULT_*)
//
// Explicit zero retries cannot be expressed over gRPC proto3 int32 (same as
// REST omit vs 0 distinction on the server).
//
// Payload travels as a google.protobuf.Struct, so it is always a JSON object,
// and Struct numbers are doubles: an integer of 2^53 or more (a Discord or
// Snowflake ID, for example) arrives rounded. A job that a REST client created
// with a non-object payload (an array, string or number) is delivered over gRPC
// with an empty payload. Use the REST API for those payloads.
type EnqueueRequest struct {
	QueueName      string
	Payload        map[string]any
	Priority       int32
	MaxRetries     *int32
	TimeoutSeconds *int32
	ScheduledAt    *time.Time
	IdempotencyKey string
	// Tags are the job's tags. Over gRPC their values are strings.
	Tags map[string]string
}

// Int32 returns a pointer to v, for the optional *int32 fields on
// EnqueueRequest (e.g. MaxRetries: grpc.Int32(3)).
func Int32(v int32) *int32 {
	return &v
}

// EnqueueResponse is the response from enqueueing a job.
type EnqueueResponse struct {
	JobID   string
	Created bool
}

// Enqueue enqueues a new job.
func (c *Client) Enqueue(ctx context.Context, req *EnqueueRequest) (*EnqueueResponse, error) {
	if req == nil {
		return nil, errNilRequest("Enqueue")
	}
	ctx = c.withAuth(ctx)

	pbReq := &pb.EnqueueRequest{
		QueueName:      req.QueueName,
		Priority:       req.Priority,
		IdempotencyKey: req.IdempotencyKey,
		Tags:           req.Tags,
	}
	if req.MaxRetries != nil {
		pbReq.MaxRetries = *req.MaxRetries
	}
	if req.TimeoutSeconds != nil {
		pbReq.TimeoutSeconds = *req.TimeoutSeconds
	}

	// Convert payload to protobuf Struct. An error here must reach the caller: the
	// server treats a missing payload as {}, so swallowing it created the job with
	// an empty payload and reported success.
	payload, err := toStruct(req.Payload)
	if err != nil {
		return nil, fmt.Errorf("invalid payload: %w", err)
	}
	pbReq.Payload = payload

	// Convert scheduled time
	if req.ScheduledAt != nil {
		pbReq.ScheduledAt = timestamppb.New(*req.ScheduledAt)
	}

	resp, err := c.queueClient.Enqueue(ctx, pbReq)
	if err != nil {
		return nil, err
	}

	return &EnqueueResponse{
		JobID:   resp.JobId,
		Created: resp.Created,
	}, nil
}

// DequeueRequest is the request for dequeuing jobs.
type DequeueRequest struct {
	QueueName        string
	WorkerID         string
	BatchSize        int32
	LeaseDurationSec int32
}

// Job represents a job returned by Dequeue, StreamJobs or GetJob.
//
// Payload and Result come from a google.protobuf.Struct: a job created over
// REST with a non-object payload or result (array, string, number) arrives
// empty here, and integers of 2^53 or more arrive rounded. Read such jobs over
// REST.
type Job struct {
	ID             string
	OrganizationID string
	QueueName      string
	// Status is the job's status in the REST API's spelling ("pending",
	// "processing", "completed", ...). It is empty when the server sends
	// JOB_STATUS_UNSPECIFIED.
	Status  resources.JobStatus
	Payload map[string]any
	// Result is the job's result once it completed (nil before that).
	Result     map[string]any
	Priority   int32
	RetryCount int32
	MaxRetries int32
	// LastError is the error text of the job's latest failure ("" if none).
	LastError      string
	TimeoutSeconds int32
	CreatedAt      *time.Time
	ScheduledAt    *time.Time
	StartedAt      *time.Time
	CompletedAt    *time.Time
	LeaseExpiresAt *time.Time
	// AssignedWorkerID is the worker holding the job ("" if none).
	AssignedWorkerID string
	IdempotencyKey   string
	// LeaseID is the lease fencing token issued by the server for this
	// dequeue. Echo it back on Complete, Fail and RenewLease: the server
	// requires it there (a settlement without it fails with InvalidArgument
	// "lease_id is required for job settlement") and applies the call only to
	// the lease this worker actually holds.
	LeaseID string
}

// DequeueResponse is the response from dequeuing jobs.
type DequeueResponse struct {
	Jobs []*Job
}

// Dequeue dequeues jobs for a worker.
func (c *Client) Dequeue(ctx context.Context, req *DequeueRequest) (*DequeueResponse, error) {
	if req == nil {
		return nil, errNilRequest("Dequeue")
	}
	ctx = c.withAuth(ctx)

	pbReq := &pb.DequeueRequest{
		QueueName:         req.QueueName,
		WorkerId:          req.WorkerID,
		BatchSize:         req.BatchSize,
		LeaseDurationSecs: req.LeaseDurationSec,
	}

	resp, err := c.queueClient.Dequeue(ctx, pbReq)
	if err != nil {
		return nil, err
	}

	jobs := make([]*Job, len(resp.Jobs))
	for i, j := range resp.Jobs {
		jobs[i] = pbJobToJob(j)
	}

	return &DequeueResponse{Jobs: jobs}, nil
}

// CompleteRequest is the request to complete a job.
type CompleteRequest struct {
	JobID    string
	WorkerID string
	Result   map[string]any
	// LeaseID is the lease fencing token from the dequeued Job (Job.LeaseID).
	// It is required: the server answers a Complete without it with
	// InvalidArgument, and one that does not match the job's current lease is
	// rejected.
	LeaseID string
}

// Complete marks a job as completed.
func (c *Client) Complete(ctx context.Context, req *CompleteRequest) error {
	if req == nil {
		return errNilRequest("Complete")
	}
	ctx = c.withAuth(ctx)

	pbReq := &pb.CompleteRequest{
		JobId:    req.JobID,
		WorkerId: req.WorkerID,
		LeaseId:  req.LeaseID,
	}

	result, err := toStruct(req.Result)
	if err != nil {
		return fmt.Errorf("invalid result: %w", err)
	}
	pbReq.Result = result

	_, err = c.queueClient.Complete(ctx, pbReq)
	return err
}

// FailRequest is the request to fail a job.
type FailRequest struct {
	JobID    string
	WorkerID string
	Error    string
	// Retry has no effect any more: a failed job is retried, up to the job's
	// max_retries, unless NoRetry is set.
	//
	// Deprecated: the zero value used to mean "dead-letter now" because proto3
	// cannot tell an omitted bool from false, so a Fail without Retry skipped
	// every retry. Retrying is now the default; set NoRetry to opt out.
	Retry bool
	// NoRetry dead-letters the job immediately instead of scheduling a retry.
	NoRetry bool
	// LeaseID is the lease fencing token from the dequeued Job (Job.LeaseID).
	// It is required: the server answers a Fail without it with
	// InvalidArgument, and one that does not match the job's current lease is
	// rejected.
	LeaseID string
}

// FailResponse is what the server decided for a failed job.
type FailResponse struct {
	Success bool
	// WillRetry is true when the job went back to pending for another attempt,
	// false when it was dead-lettered (NoRetry, or max_retries used up).
	WillRetry bool
	// NextRetryDelaySecs is the backoff before the retry; 0 when the job was
	// dead-lettered.
	NextRetryDelaySecs int32
}

// Fail marks a job as failed. Unless req.NoRetry is set the job is retried with
// backoff until max_retries is used up, like a failure reported over REST.
// FailWithResponse also returns whether the job will be retried.
func (c *Client) Fail(ctx context.Context, req *FailRequest) error {
	if req == nil {
		return errNilRequest("Fail")
	}
	_, err := c.FailWithResponse(ctx, req)
	return err
}

// FailWithResponse marks a job as failed like Fail and returns the server's
// decision: whether the job will be retried and after what delay.
func (c *Client) FailWithResponse(ctx context.Context, req *FailRequest) (*FailResponse, error) {
	if req == nil {
		return nil, errNilRequest("FailWithResponse")
	}
	ctx = c.withAuth(ctx)

	resp, err := c.queueClient.Fail(ctx, newFailRequest(req))
	if err != nil {
		return nil, err
	}
	return &FailResponse{
		Success:            resp.GetSuccess(),
		WillRetry:          resp.GetWillRetry(),
		NextRetryDelaySecs: resp.GetNextRetryDelaySecs(),
	}, nil
}

// newFailRequest builds the wire request for Fail.
//
// The backend declares retry `optional bool` (omitted = retry per max_retries,
// false = dead-letter now), while pb.FailRequest keeps a plain bool, whose
// false proto3 never puts on the wire. So retry is always sent explicitly: true
// as the plain field (which also keeps "retry" the default on older servers,
// where an omitted field meant false), and false for NoRetry through
// SetNoRetry. SDK 1.4.0 sent nothing for NoRetry, and the server retried the
// job.
func newFailRequest(req *FailRequest) *pb.FailRequest {
	m := &pb.FailRequest{
		JobId:    req.JobID,
		WorkerId: req.WorkerID,
		// The server rejects (REST) or has to trim (gRPC) an empty or over-long
		// message; send one it accepts.
		Error:   resources.CoerceFailureMessage(req.Error),
		Retry:   !req.NoRetry,
		LeaseId: req.LeaseID,
	}
	if req.NoRetry {
		SetNoRetry(m)
	}
	return m
}

// failRequestRetryField is the field number of FailRequest.retry.
const failRequestRetryField protowire.Number = 4

// SetNoRetry makes a pb.FailRequest dead-letter the job instead of retrying
// it, and returns req. Use it when you build a pb.FailRequest yourself, for
// example to settle a job on a ProcessJobs stream; Client.Fail does the same
// for FailRequest.NoRetry.
//
// The backend declares FailRequest.retry `optional bool`: omitted means retry
// according to the job's max_retries, false means dead-letter now. The SDK's
// pb.FailRequest keeps Retry a plain bool so code written against earlier
// releases still compiles, and proto3 never puts a plain false on the wire:
// `Retry: false` alone reaches the server as "omitted", and the job is
// retried. SetNoRetry sets Retry to false and adds retry=false (field 4,
// varint 0) to the message's unknown fields, which are marshaled as they are.
// The server reads that as an explicit false, older servers as a plain false.
// Calling it twice changes nothing. A nil req is returned as is.
//
// SetNoRetry is one-way. Do not set Retry on the message afterwards: a known
// Retry of true is marshaled as field 4 = 1 and the unknown field 4 = 0 follows
// it, so two field 4 values go on the wire and the last one wins. The server
// still reads false, because the unknown fields are written last, but the
// message is then ambiguous to any reader that takes the first value. To undo
// it, build a new pb.FailRequest. The helper does not guard against the later
// assignment: nothing observes a write to Retry, and the wire result is
// defined (false) either way.
func SetNoRetry(req *pb.FailRequest) *pb.FailRequest {
	if req == nil {
		return nil
	}
	req.Retry = false
	m := req.ProtoReflect()
	// Keep any other unknown fields; drop an earlier retry so it is sent once.
	var unknown []byte
	for b := m.GetUnknown(); len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			unknown = append(unknown, b...)
			break
		}
		size := protowire.ConsumeFieldValue(num, typ, b[n:])
		if size < 0 {
			unknown = append(unknown, b...)
			break
		}
		if num != failRequestRetryField {
			unknown = append(unknown, b[:n+size]...)
		}
		b = b[n+size:]
	}
	unknown = protowire.AppendTag(unknown, failRequestRetryField, protowire.VarintType)
	unknown = protowire.AppendVarint(unknown, 0)
	m.SetUnknown(unknown)
	return req
}

// RenewLeaseRequest is the request to renew a job lease.
type RenewLeaseRequest struct {
	JobID    string
	WorkerID string
	// ExtensionSecs is the length of the renewed lease, 5-3600 seconds. Always set
	// it: for 0, some servers use 300 seconds whatever the lease was.
	ExtensionSecs int32
	// LeaseID is the lease fencing token from the dequeued Job (Job.LeaseID).
	// It is required: the server answers a RenewLease without it with
	// InvalidArgument, and one that does not match the job's current lease is
	// rejected.
	LeaseID string
}

// RenewLeaseResponse is the response from renewing a lease.
type RenewLeaseResponse struct {
	Success      bool
	NewExpiresAt *time.Time
}

// RenewLease renews the lease on a job.
func (c *Client) RenewLease(ctx context.Context, req *RenewLeaseRequest) (*RenewLeaseResponse, error) {
	if req == nil {
		return nil, errNilRequest("RenewLease")
	}
	ctx = c.withAuth(ctx)

	pbReq := &pb.RenewLeaseRequest{
		JobId:         req.JobID,
		WorkerId:      req.WorkerID,
		ExtensionSecs: req.ExtensionSecs,
		LeaseId:       req.LeaseID,
	}

	resp, err := c.queueClient.RenewLease(ctx, pbReq)
	if err != nil {
		return nil, err
	}

	result := &RenewLeaseResponse{
		Success: resp.Success,
	}
	if resp.NewExpiresAt != nil {
		t := resp.NewExpiresAt.AsTime()
		result.NewExpiresAt = &t
	}

	return result, nil
}

// ReleaseRequest is the request to give a dequeued job back.
type ReleaseRequest struct {
	JobID    string
	WorkerID string
	// LeaseID is the lease fencing token from the dequeued Job (Job.LeaseID).
	// It is required.
	LeaseID string
}

// Release gives a dequeued job back without running it: it can be claimed again
// at once, and no retry is counted. It is for a worker that stops before it has
// begun a job.
//
// A server older than 0.1.134 answers Unimplemented. FailedPrecondition means
// that the lease is lost or the job was released already.
func (c *Client) Release(ctx context.Context, req *ReleaseRequest) error {
	if req == nil {
		return errNilRequest("Release")
	}
	// On the connection itself: pb.QueueServiceClient does not list the method,
	// so that code which implements that interface still compiles.
	return c.conn.Invoke(c.withAuth(ctx), pb.QueueService_Release_FullMethodName, &pb.ReleaseRequest{
		JobId:    req.JobID,
		WorkerId: req.WorkerID,
		LeaseId:  req.LeaseID,
	}, &pb.ReleaseResponse{}, grpc.StaticMethod())
}

// GetJob retrieves a job by ID.
func (c *Client) GetJob(ctx context.Context, jobID string) (*Job, error) {
	ctx = c.withAuth(ctx)

	resp, err := c.queueClient.GetJob(ctx, &pb.GetJobRequest{JobId: jobID})
	if err != nil {
		return nil, err
	}

	return pbJobToJob(resp.Job), nil
}

// QueueStats represents queue statistics.
type QueueStats struct {
	QueueName  string
	Pending    int64
	Scheduled  int64
	Processing int64
	Completed  int64
	Failed     int64
	Deadletter int64
	Total      int64
	MaxAgeMs   int64
}

// GetQueueStats retrieves queue statistics.
func (c *Client) GetQueueStats(ctx context.Context, queueName string) (*QueueStats, error) {
	ctx = c.withAuth(ctx)

	resp, err := c.queueClient.GetQueueStats(ctx, &pb.GetQueueStatsRequest{QueueName: queueName})
	if err != nil {
		return nil, err
	}

	return &QueueStats{
		QueueName:  resp.QueueName,
		Pending:    resp.Pending,
		Scheduled:  resp.Scheduled,
		Processing: resp.Processing,
		Completed:  resp.Completed,
		Failed:     resp.Failed,
		Deadletter: resp.Deadletter,
		Total:      resp.Total,
		MaxAgeMs:   resp.MaxAgeMs,
	}, nil
}

// StreamJobs opens a streaming connection to receive jobs.
func (c *Client) StreamJobs(ctx context.Context, queueName, workerID string) (pb.QueueService_StreamJobsClient, error) {
	ctx = c.withAuth(ctx)

	return c.queueClient.StreamJobs(ctx, &pb.StreamJobsRequest{
		QueueName: queueName,
		WorkerId:  workerID,
	})
}

// ProcessJobs opens a bidirectional stream for job processing.
//
// Settlements on the stream are pb messages you build yourself. Each needs the
// dequeued job's LeaseId. To fail a job without a retry, pass its
// pb.FailRequest through SetNoRetry: a plain `Retry: false` is not put on the
// wire, and the server retries the job.
func (c *Client) ProcessJobs(ctx context.Context) (pb.QueueService_ProcessJobsClient, error) {
	ctx = c.withAuth(ctx)
	return c.queueClient.ProcessJobs(ctx)
}

// Worker Service Methods

// RegisterWorkerRequest is the request to register a worker.
type RegisterWorkerRequest struct {
	QueueName      string
	Hostname       string
	MaxConcurrency int32
	Version        string
	Metadata       map[string]string
	// WorkerID is an optional stable worker id: 1-128 characters from
	// [A-Za-z0-9._-]. Send the same id after a restart and the server updates
	// that worker instead of adding one, so a restarting worker does not count
	// twice against the plan's worker limit. Empty: the server assigns a new
	// id. Worker ids belong to your organization (API 0.1.134 or later).
	WorkerID string
}

// RegisterWorkerResponse is the response from registering a worker.
type RegisterWorkerResponse struct {
	WorkerID             string
	HeartbeatIntervalSec int32
	LeaseDurationSec     int32
}

// RegisterWorker registers a new worker.
func (c *Client) RegisterWorker(ctx context.Context, req *RegisterWorkerRequest) (*RegisterWorkerResponse, error) {
	if req == nil {
		return nil, errNilRequest("RegisterWorker")
	}
	ctx = c.withAuth(ctx)

	pbReq := &pb.RegisterWorkerRequest{
		QueueName:      req.QueueName,
		Hostname:       req.Hostname,
		MaxConcurrency: req.MaxConcurrency,
		Version:        req.Version,
		Metadata:       req.Metadata,
	}
	if req.WorkerID != "" {
		workerID := req.WorkerID
		pbReq.WorkerId = &workerID
	}

	resp, err := c.workerClient.Register(ctx, pbReq)
	if err != nil {
		return nil, err
	}

	return &RegisterWorkerResponse{
		WorkerID:             resp.WorkerId,
		HeartbeatIntervalSec: resp.HeartbeatIntervalSecs,
		LeaseDurationSec:     resp.LeaseDurationSecs,
	}, nil
}

// WorkerHeartbeatRequest is the request for a worker heartbeat.
type WorkerHeartbeatRequest struct {
	WorkerID    string
	CurrentJobs int32
	Status      string
}

// WorkerHeartbeatResponse is the server's answer to a worker heartbeat.
type WorkerHeartbeatResponse struct {
	// Acknowledged is false when the server does not know the worker: register it
	// again.
	Acknowledged bool
	// ShouldDrain asks the worker to take no new jobs and finish the running ones.
	ShouldDrain bool
}

// WorkerHeartbeat sends a worker heartbeat. WorkerHeartbeatWithResponse also
// returns what the server answers.
func (c *Client) WorkerHeartbeat(ctx context.Context, req *WorkerHeartbeatRequest) error {
	if req == nil {
		return errNilRequest("WorkerHeartbeat")
	}
	_, err := c.WorkerHeartbeatWithResponse(ctx, req)
	return err
}

// WorkerHeartbeatWithResponse sends a worker heartbeat and returns the server's
// answer.
func (c *Client) WorkerHeartbeatWithResponse(ctx context.Context, req *WorkerHeartbeatRequest) (*WorkerHeartbeatResponse, error) {
	if req == nil {
		return nil, errNilRequest("WorkerHeartbeatWithResponse")
	}
	resp, err := c.workerClient.Heartbeat(c.withAuth(ctx), &pb.HeartbeatRequest{
		WorkerId:    req.WorkerID,
		CurrentJobs: req.CurrentJobs,
		Status:      req.Status,
	})
	if err != nil {
		return nil, err
	}
	return &WorkerHeartbeatResponse{Acknowledged: resp.GetAcknowledged(), ShouldDrain: resp.GetShouldDrain()}, nil
}

// DeregisterWorker deregisters a worker.
func (c *Client) DeregisterWorker(ctx context.Context, workerID string) error {
	ctx = c.withAuth(ctx)

	_, err := c.workerClient.Deregister(ctx, &pb.DeregisterRequest{
		WorkerId: workerID,
	})
	return err
}

// Helper functions

// toStruct converts a Go map to a protobuf Struct through JSON.
//
// structpb.NewStruct accepts only the exact dynamic types the protobuf JSON
// mapping uses (map[string]any, []any, string, float64, bool, nil), so a
// []string, a map[string]string, a time.Time or a struct anywhere in the map was
// rejected. Encoding to JSON first accepts everything encoding/json can encode.
// protobuf Struct numbers are doubles, so integers above 2^53 lose precision
// over gRPC; use REST for those.
func toStruct(m map[string]any) (*structpb.Struct, error) {
	if m == nil {
		return nil, nil
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	s := &structpb.Struct{}
	if err := s.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return s, nil
}

func pbJobToJob(j *pb.Job) *Job {
	if j == nil {
		return nil
	}

	job := &Job{
		ID:               j.Id,
		OrganizationID:   j.OrganizationId,
		QueueName:        j.QueueName,
		Status:           jobStatusFromProto(j.Status),
		Priority:         j.Priority,
		RetryCount:       j.RetryCount,
		MaxRetries:       j.MaxRetries,
		LastError:        j.LastError,
		TimeoutSeconds:   j.TimeoutSeconds,
		CreatedAt:        timeFromProto(j.CreatedAt),
		ScheduledAt:      timeFromProto(j.ScheduledAt),
		StartedAt:        timeFromProto(j.StartedAt),
		CompletedAt:      timeFromProto(j.CompletedAt),
		LeaseExpiresAt:   timeFromProto(j.LeaseExpiresAt),
		AssignedWorkerID: j.AssignedWorkerId,
		IdempotencyKey:   j.IdempotencyKey,
		LeaseID:          j.LeaseId,
	}

	if j.Payload != nil {
		job.Payload = j.Payload.AsMap()
	}
	if j.Result != nil {
		job.Result = j.Result.AsMap()
	}

	return job
}

// jobStatusFromProto maps the proto enum onto the REST status names
// (JOB_STATUS_PENDING -> "pending"). Unspecified or unknown values are "".
func jobStatusFromProto(s pb.JobStatus) resources.JobStatus {
	if s == pb.JobStatus_JOB_STATUS_UNSPECIFIED {
		return ""
	}
	name, ok := pb.JobStatus_name[int32(s)]
	if !ok {
		return ""
	}
	return resources.JobStatus(strings.ToLower(strings.TrimPrefix(name, "JOB_STATUS_")))
}

func timeFromProto(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}
