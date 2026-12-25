package spooled

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/grpc"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/realtime"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/resources"
	"github.com/spooled-cloud/spooled-sdk-go/spooled/worker"
)

// SpooledWorkerOptions configures a Spooled worker.
type SpooledWorkerOptions struct {
	// QueueName is the name of the queue to process jobs from.
	QueueName string
	// Concurrency is the maximum number of jobs to process concurrently (1-100, default: 5).
	Concurrency int
	// PollInterval is how often to poll for new jobs (default: 1s). At most
	// Concurrency jobs are started per PollInterval, unless DrainBacklog is set.
	PollInterval time.Duration
	// DrainBacklog claims the next jobs of a backlog as soon as a slot is free. See
	// worker.Options.DrainBacklog.
	DrainBacklog bool
	// LeaseDuration is the job lease duration in seconds (5-3600, default: 30).
	LeaseDuration int
	// Hostname is the worker hostname (default: auto-detected).
	Hostname string
	// WorkerType identifies the type of worker (default: "go").
	WorkerType string
	// Version is the worker version (default: SDK version).
	Version string
	// ShutdownTimeout is how long Stop lets running handlers finish before they
	// are canceled and their jobs failed with "Worker shutdown timeout"
	// (default: 30s).
	ShutdownTimeout time.Duration
	// Metadata contains additional worker metadata.
	Metadata map[string]string
	// WorkerID is an optional stable worker id, see worker.Options.WorkerID. Leave
	// it empty unless you have a reason.
	WorkerID string
	// OnEvent is called for every worker event: jobs claimed, completed and failed,
	// and worker.EventWorkerError when a poll fails, for example because the key
	// was revoked or the queue does not exist. See worker.EventHandler.
	OnEvent worker.EventHandler
	// Logger receives debug messages; Debug alone prints them to stdout.
	Logger func(msg string, args ...any)
	Debug  bool
	// handler is the job handler function (internal)
	handler func(context.Context, *resources.Job) (any, error)
}

// SpooledWorker is a high-level worker for processing jobs.
type SpooledWorker struct {
	jobs    *resources.JobsResource
	workers *resources.WorkersResource
	opts    SpooledWorkerOptions

	startMu  sync.Mutex // held through Start, so that a second Start waits for its result
	mu       sync.Mutex
	worker   *worker.Worker // the worker that is starting or running
	stopping bool           // Stop was called for this worker
}

// Start starts the worker. It returns nil without doing anything if the worker
// is already running. If registration fails it returns the error and leaves the
// worker stopped, so calling Start again retries registration. After Stop, Start
// registers the worker again.
func (w *SpooledWorker) Start() error {
	w.startMu.Lock()
	defer w.startMu.Unlock()

	w.mu.Lock()
	if w.worker != nil {
		w.mu.Unlock()
		return nil // Already started
	}
	opts := w.opts
	lowLevel := worker.NewWorker(w.jobs, w.workers, worker.Options{
		QueueName:       opts.QueueName,
		WorkerID:        opts.WorkerID,
		Concurrency:     opts.Concurrency,
		PollInterval:    opts.PollInterval,
		DrainBacklog:    opts.DrainBacklog,
		LeaseDuration:   opts.LeaseDuration,
		Hostname:        opts.Hostname,
		WorkerType:      opts.WorkerType,
		Version:         opts.Version,
		ShutdownTimeout: opts.ShutdownTimeout,
		Metadata:        opts.Metadata,
		Debug:           opts.Debug,
		Logger:          opts.Logger,
	})
	if opts.OnEvent != nil {
		lowLevel.OnEvent(opts.OnEvent)
	}
	if opts.handler != nil {
		lowLevel.Process(func(ctx *worker.JobContext) (map[string]any, error) {
			// RawPayload, not Payload: Payload is a nil map for an array/string/number
			// payload, and a nil map stored in an `any` is not equal to nil.
			job := &resources.Job{
				ID:             ctx.JobID,
				QueueName:      ctx.QueueName,
				Status:         resources.JobStatusProcessing,
				Payload:        ctx.RawPayload,
				RetryCount:     ctx.RetryCount,
				MaxRetries:     ctx.MaxRetries,
				TimeoutSeconds: ctx.TimeoutSeconds,
			}
			result, err := opts.handler(ctx.Context, job)
			if resultMap, ok := result.(map[string]any); ok {
				return resultMap, err
			}
			// If result is not a map, wrap it
			return map[string]any{"result": result}, err
		})
	}
	w.worker, w.stopping = lowLevel, false // Stop can end it from here on
	w.mu.Unlock()

	// A worker that did not start must not look started, or the next Start would
	// return nil and nothing would poll.
	err := lowLevel.Start(context.Background())
	w.mu.Lock()
	stopping := w.stopping
	w.mu.Unlock()
	if err == nil && stopping {
		_ = lowLevel.Stop() // the first Stop may have come before the worker had begun
		err = errors.New("the worker was stopped before it had started")
	}
	if err != nil {
		w.forget(lowLevel)
	}
	return err
}

// Stop gracefully stops the worker: it stops claiming jobs, waits up to
// ShutdownTimeout for running handlers to finish and acknowledges them, then
// deregisters. It blocks until that is done. Start starts the worker again. A Start
// that is under way is ended and returns an error.
func (w *SpooledWorker) Stop() error {
	w.mu.Lock()
	lowLevel := w.worker
	w.stopping = lowLevel != nil
	w.mu.Unlock()

	if lowLevel == nil {
		return nil
	}
	err := lowLevel.Stop()
	if lowLevel.State() == worker.StateStopped {
		w.forget(lowLevel)
		return err
	}
	// Start has this worker in hand and it had not begun yet, or it failed to
	// register. Start sees stopping and ends it.
	w.startMu.Lock()
	defer w.startMu.Unlock()
	return err
}

func (w *SpooledWorker) forget(lowLevel *worker.Worker) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.worker == lowLevel {
		w.worker = nil
	}
}

// Process registers a job handler function.
//
// The job holds what a claim returns: ID, QueueName, Status, Payload, RetryCount,
// MaxRetries and TimeoutSeconds. The other fields, Priority among them, stay
// empty; read them with Jobs().Get if you need them. A map the handler returns is
// stored as the job result; any other value v, nil included, is stored as
// {"result": v}.
func (w *SpooledWorker) Process(handler func(context.Context, *resources.Job) (any, error)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.worker != nil {
		panic("cannot set handler after starting worker")
	}
	// Store handler for when worker is created
	w.opts.handler = handler
}

// Client is the main Spooled SDK client.
type Client struct {
	cfg       *Config
	transport *httpx.Transport
	mu        sync.RWMutex
	closed    bool

	// Resource accessors
	jobs          *resources.JobsResource
	queues        *resources.QueuesResource
	workers       *resources.WorkersResource
	schedules     *resources.SchedulesResource
	workflows     *resources.WorkflowsResource
	webhooks      *resources.WebhooksResource
	organizations *resources.OrganizationsResource
	apiKeys       *resources.APIKeysResource
	billing       *resources.BillingResource
	dashboard     *resources.DashboardResource
	health        *resources.HealthResource
	metrics       *resources.MetricsResource
	auth          *resources.AuthResource
	admin         *resources.AdminResource
	ingest        *resources.IngestResource

	// Lazy-loaded clients
	grpcClient *grpc.Client
}

// NewClient creates a new Spooled client with the given options.
//
// Settings not given as options are read from the environment:
// SPOOLED_API_KEY when neither WithAPIKey nor WithAccessToken is given,
// SPOOLED_BASE_URL when WithBaseURL is not given, and SPOOLED_GRPC_ADDRESS when
// WithGRPCAddress is not given. An option wins over the environment, but an
// empty WithAPIKey or WithAccessToken (after trimming) counts as unset, so
// SPOOLED_API_KEY still applies.
func NewClient(opts ...Option) (*Client, error) {
	cfg := resolveConfig(opts...)

	// Validate configuration
	if cfg.APIKey == "" && cfg.AccessToken == "" {
		return nil, ErrNoAuth
	}
	if cfg.APIKey != "" {
		if err := ValidateAPIKey(cfg.APIKey); err != nil {
			return nil, err
		}
	}

	// Create transport
	transport := httpx.NewTransport(httpx.Config{
		BaseURL:          cfg.BaseURL,
		APIKey:           cfg.APIKey,
		AccessToken:      cfg.AccessToken,
		RefreshToken:     cfg.RefreshToken,
		AdminKey:         cfg.AdminKey,
		UserAgent:        cfg.UserAgent,
		Headers:          cfg.Headers,
		Timeout:          cfg.Timeout,
		AutoRefreshToken: cfg.AutoRefreshToken,
		Retry: httpx.RetryConfig{
			MaxRetries: cfg.Retry.MaxRetries,
			BaseDelay:  cfg.Retry.BaseDelay,
			MaxDelay:   cfg.Retry.MaxDelay,
			Factor:     cfg.Retry.Factor,
			Jitter:     cfg.Retry.Jitter,
		},
		CircuitBreaker: httpx.CircuitBreakerConfig{
			Enabled:          cfg.CircuitBreaker.Enabled,
			FailureThreshold: cfg.CircuitBreaker.FailureThreshold,
			SuccessThreshold: cfg.CircuitBreaker.SuccessThreshold,
			Timeout:          cfg.CircuitBreaker.Timeout,
		},
		Logger: wrapLogger(cfg.Logger),
	})

	c := &Client{
		cfg:       cfg,
		transport: transport,
	}

	// Initialize resources
	c.initResources()

	return c, nil
}

// wrapLogger wraps a spooled.Logger to an httpx.Logger.
func wrapLogger(l Logger) httpx.Logger {
	if l == nil {
		return nil
	}
	return &loggerWrapper{l}
}

type loggerWrapper struct {
	Logger
}

func (w *loggerWrapper) Debug(msg string, keysAndValues ...any) {
	w.Logger.Debug(msg, keysAndValues...)
}

// initResources initializes all resource accessors.
func (c *Client) initResources() {
	c.jobs = resources.NewJobsResource(c.transport)
	c.queues = resources.NewQueuesResource(c.transport)
	c.workers = resources.NewWorkersResource(c.transport)
	c.schedules = resources.NewSchedulesResource(c.transport)
	c.workflows = resources.NewWorkflowsResource(c.transport)
	c.webhooks = resources.NewWebhooksResource(c.transport)
	c.organizations = resources.NewOrganizationsResource(c.transport)
	c.apiKeys = resources.NewAPIKeysResource(c.transport)
	c.billing = resources.NewBillingResource(c.transport)
	c.dashboard = resources.NewDashboardResource(c.transport)
	c.health = resources.NewHealthResource(c.transport)
	c.metrics = resources.NewMetricsResource(c.transport)
	c.auth = resources.NewAuthResource(c.transport)
	c.admin = resources.NewAdminResource(c.transport)
	c.ingest = resources.NewIngestResource(c.transport)
}

// Close closes the gRPC connection that GRPC opened; GRPC returns
// ErrClientClosed from then on. Workers and realtime clients have a life of their
// own: end them with Stop and Disconnect.
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	// The gRPC connection is dialed lazily by GRPC() and owned by this client.
	if c.grpcClient != nil {
		err := c.grpcClient.Close()
		c.grpcClient = nil
		return err
	}
	return nil
}

// GetConfig returns a copy of the client configuration.
func (c *Client) GetConfig() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return *c.cfg
}

// Jobs returns the Jobs resource.
func (c *Client) Jobs() *resources.JobsResource {
	return c.jobs
}

// Queues returns the Queues resource.
func (c *Client) Queues() *resources.QueuesResource {
	return c.queues
}

// Workers returns the Workers resource.
func (c *Client) Workers() *resources.WorkersResource {
	return c.workers
}

// Schedules returns the Schedules resource.
func (c *Client) Schedules() *resources.SchedulesResource {
	return c.schedules
}

// Workflows returns the Workflows resource.
func (c *Client) Workflows() *resources.WorkflowsResource {
	return c.workflows
}

// Webhooks returns the Webhooks resource.
func (c *Client) Webhooks() *resources.WebhooksResource {
	return c.webhooks
}

// Organizations returns the Organizations resource.
func (c *Client) Organizations() *resources.OrganizationsResource {
	return c.organizations
}

// APIKeys returns the API Keys resource.
func (c *Client) APIKeys() *resources.APIKeysResource {
	return c.apiKeys
}

// Billing returns the Billing resource.
func (c *Client) Billing() *resources.BillingResource {
	return c.billing
}

// Dashboard returns the Dashboard resource.
func (c *Client) Dashboard() *resources.DashboardResource {
	return c.dashboard
}

// Health returns the Health resource.
func (c *Client) Health() *resources.HealthResource {
	return c.health
}

// Metrics returns the Metrics resource.
func (c *Client) Metrics() *resources.MetricsResource {
	return c.metrics
}

// Auth returns the Auth resource.
func (c *Client) Auth() *resources.AuthResource {
	return c.auth
}

// Admin returns the Admin resource.
func (c *Client) Admin() *resources.AdminResource {
	return c.admin
}

// Ingest returns the Ingest resource.
func (c *Client) Ingest() *resources.IngestResource {
	return c.ingest
}

// GRPC returns the gRPC client for high-performance operations.
//
// The connection is made in the background: an address that does not answer shows
// as an error of the first call, not here. TLS is on for port 443, and on any
// port when GRPCOptions.TLSConfig is set; WithGRPCTLS turns it on or off
// explicitly. Without TLS the API key travels in clear text. Client.Close closes
// the connection.
//
// The gRPC API accepts API keys only, so a client that has just an access token
// gets an error. So does one with a base URL of its own and no gRPC address
// (WithGRPCAddress, SPOOLED_GRPC_ADDRESS): its key would go to Spooled Cloud.
func (c *Client) GRPC() (*grpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil, ErrClientClosed
	}
	if c.grpcClient != nil {
		return c.grpcClient, nil
	}
	if c.cfg.GRPCAddress == "" {
		return nil, fmt.Errorf("no gRPC address for the server at %s: set WithGRPCAddress or %s", c.cfg.BaseURL, EnvGRPCAddress)
	}
	if c.cfg.APIKey == "" && len(c.cfg.GRPC.DialOptions) == 0 {
		return nil, errors.New("the gRPC API accepts API keys only, not access tokens: set WithAPIKey")
	}

	timeout := c.cfg.GRPC.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}
	grpcClient, err := grpc.NewClient(grpc.ClientOptions{
		Address:     c.cfg.GRPCAddress,
		APIKey:      c.cfg.APIKey,
		UseTLS:      c.cfg.GRPC.UseTLS,
		TLSConfig:   c.cfg.GRPC.TLSConfig,
		DialOptions: c.cfg.GRPC.DialOptions,
		Timeout:     timeout,
		CallTimeout: c.cfg.Timeout,
	})
	if err != nil {
		return nil, err
	}

	c.grpcClient = grpcClient
	return c.grpcClient, nil
}

// Realtime returns a realtime client for WebSocket/SSE event streaming.
func (c *Client) Realtime() realtime.RealtimeClient {
	return realtime.NewWebSocketClient(c.realtimeConnectionOptions())
}

// RealtimeSSE returns an SSE realtime client for one-way event streaming.
func (c *Client) RealtimeSSE() *realtime.SSEClient {
	return realtime.NewSSEClient(c.realtimeConnectionOptions())
}

func (c *Client) realtimeConnectionOptions() realtime.ConnectionOptions {
	opts := realtime.ConnectionOptions{
		BaseURL: c.cfg.BaseURL,
		WSURL:   normalizeRealtimeWSURL(c.cfg.WSURL),
		Token:   c.cfg.AccessToken,
		APIKey:  c.cfg.APIKey,
	}
	if c.cfg.AccessToken != "" && c.cfg.AutoRefreshToken && (c.cfg.RefreshToken != "" || c.cfg.APIKey != "") {
		// The REST calls renew the token; a connection made days later needs the
		// current one, not the one the client was created with. A token that nothing
		// can renew is final once the API refuses it, so it has no source.
		opts.TokenSource = c.transport.AccessToken
	}
	return opts
}

func normalizeRealtimeWSURL(rawURL string) string {
	trimmed := strings.TrimSuffix(rawURL, "/")
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Path == "" || parsed.Path == "/" {
		return trimmed + DefaultAPIBasePath + "/ws"
	}
	if parsed.Path == DefaultAPIBasePath {
		return trimmed + "/ws"
	}
	return trimmed
}

// NewSpooledWorker creates a new Spooled worker for processing jobs.
//
// Example:
//
//	w := spooled.NewSpooledWorker(client, spooled.SpooledWorkerOptions{
//		QueueName:   "emails",
//		Concurrency: 10,
//	})
//	defer w.Stop()
//
//	w.Process(func(ctx context.Context, job *resources.Job) (any, error) {
//		// Process job
//		return map[string]any{"processed": true}, nil
//	})
//
//	if err := w.Start(); err != nil {
//		log.Fatal(err)
//	}
func NewSpooledWorker(c *Client, opts SpooledWorkerOptions) *SpooledWorker {
	return &SpooledWorker{
		jobs:    c.Jobs(),
		workers: c.Workers(),
		opts:    opts,
	}
}
