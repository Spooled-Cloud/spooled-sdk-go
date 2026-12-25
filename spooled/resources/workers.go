package resources

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// WorkersResource provides access to worker operations.
type WorkersResource struct {
	base *Base
}

// NewWorkersResource creates a new WorkersResource.
func NewWorkersResource(transport *httpx.Transport) *WorkersResource {
	return &WorkersResource{base: NewBase(transport)}
}

// WorkerStatus represents the status of a worker.
type WorkerStatus string

const (
	WorkerStatusHealthy  WorkerStatus = "healthy"
	WorkerStatusDegraded WorkerStatus = "degraded"
	WorkerStatusOffline  WorkerStatus = "offline"
	WorkerStatusDraining WorkerStatus = "draining"
)

// Worker represents a worker.
type Worker struct {
	ID             string       `json:"id"`
	OrganizationID string       `json:"organization_id"`
	QueueName      string       `json:"queue_name"`
	QueueNames     []string     `json:"queue_names,omitempty"`
	Hostname       string       `json:"hostname"`
	WorkerType     *string      `json:"worker_type,omitempty"`
	MaxConcurrency int          `json:"max_concurrency"`
	CurrentJobs    int          `json:"current_jobs"`
	Status         WorkerStatus `json:"status"`
	LastHeartbeat  time.Time    `json:"last_heartbeat"`
	// Metadata is nil when the stored value is not a JSON object.
	Metadata     map[string]any `json:"metadata"`
	Version      *string        `json:"version,omitempty"`
	RegisteredAt time.Time      `json:"registered_at"`
	UpdatedAt    time.Time      `json:"updated_at"`
	// JobsProcessed counts the jobs this worker completed (API 0.1.122 or
	// later; 0 from older servers).
	JobsProcessed int64 `json:"jobs_processed"`
	// JobsFailed counts the failures this worker reported, each retry it
	// scheduled or dead-letter it caused. Jobs released because a lease
	// expired or the worker went offline are not counted.
	JobsFailed int64 `json:"jobs_failed"`
}

// WorkerSummary represents the summary payload returned by the worker list endpoint.
type WorkerSummary struct {
	ID             string       `json:"id"`
	QueueName      string       `json:"queue_name"`
	Hostname       string       `json:"hostname"`
	Status         WorkerStatus `json:"status"`
	CurrentJobs    int          `json:"current_jobs"`
	MaxConcurrency int          `json:"max_concurrency"`
	LastHeartbeat  time.Time    `json:"last_heartbeat"`
	// JobsProcessed counts the jobs this worker completed (see Worker).
	JobsProcessed int64 `json:"jobs_processed"`
	// JobsFailed counts the failures this worker reported (see Worker).
	JobsFailed int64 `json:"jobs_failed"`
}

// ListWorkersParams choose a page of the worker list.
type ListWorkersParams struct {
	// Limit is the page size, 1 to 100 (the default).
	Limit  *int `json:"limit,omitempty"`
	Offset *int `json:"offset,omitempty"`
}

// WorkersPage is one page of the worker list.
type WorkersPage struct {
	Workers []WorkerSummary
	// HasMore is the API's X-Has-More header: true when more workers follow.
	HasMore bool
}

// ListPage retrieves one page of worker summaries together with the X-Has-More
// hint. A server older than 0.1.135 takes no limit or offset: it answers with
// every worker and HasMore false.
func (r *WorkersResource) ListPage(ctx context.Context, params *ListWorkersParams) (*WorkersPage, error) {
	query := url.Values{}
	if params != nil {
		if params.Limit != nil {
			query.Set("limit", strconv.Itoa(*params.Limit))
		}
		if params.Offset != nil {
			query.Set("offset", strconv.Itoa(*params.Offset))
		}
	}
	var page WorkersPage
	hasMore, err := r.base.getPage(ctx, "/api/v1/workers", query, &page.Workers)
	if err != nil {
		return nil, err
	}
	page.HasMore = hasMore
	return &page, nil
}

// ListSummaries retrieves worker summaries: the first 100, those that report first.
// ListPage reaches the others.
func (r *WorkersResource) ListSummaries(ctx context.Context) ([]WorkerSummary, error) {
	var result []WorkerSummary
	if err := r.base.Get(ctx, "/api/v1/workers", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// List retrieves worker summaries as legacy Worker values (since API 0.1.135 the
// first 100, see ListPage). The list has no
// OrganizationID, WorkerType, Metadata, Version, RegisteredAt and UpdatedAt; these
// fields stay empty.
//
// Deprecated: use ListSummaries for the exact list response shape, or Get for full details.
func (r *WorkersResource) List(ctx context.Context) ([]Worker, error) {
	summaries, err := r.ListSummaries(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]Worker, 0, len(summaries))
	for _, summary := range summaries {
		result = append(result, Worker{
			ID:             summary.ID,
			QueueName:      summary.QueueName,
			Hostname:       summary.Hostname,
			Status:         summary.Status,
			CurrentJobs:    summary.CurrentJobs,
			MaxConcurrency: summary.MaxConcurrency,
			LastHeartbeat:  summary.LastHeartbeat,
			JobsProcessed:  summary.JobsProcessed,
			JobsFailed:     summary.JobsFailed,
		})
	}
	return result, nil
}

// Get retrieves a specific worker.
func (r *WorkersResource) Get(ctx context.Context, id string) (*Worker, error) {
	var result Worker
	path, err := idPath("/api/v1/workers/%s", "worker id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RegisterWorkerRequest is the request to register a worker.
type RegisterWorkerRequest struct {
	// WorkerID is an optional stable worker identity: 1-128 characters from
	// [A-Za-z0-9._-]. Supplying the same value across restarts makes
	// registration an upsert, so the process reuses one worker row. Leave it
	// nil and the server mints a UUID instead, which means every restart
	// leaves the previous row counting against the plan worker cap until it
	// has been silent for 90 seconds - enough for a
	// crash-looping worker on a tight plan to 429 itself out of registering.
	// Re-registering an ID this organization already owns is not charged
	// against the cap. Worker ids belong to your organization (API 0.1.134 or
	// later).
	WorkerID       *string        `json:"worker_id,omitempty"`
	QueueName      string         `json:"queue_name"`
	Hostname       string         `json:"hostname"`
	WorkerType     *string        `json:"worker_type,omitempty"`
	MaxConcurrency *int           `json:"max_concurrency,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	Version        *string        `json:"version,omitempty"`
}

// RegisterWorkerResponse is the response from registering a worker.
type RegisterWorkerResponse struct {
	ID                   string `json:"id"`
	QueueName            string `json:"queue_name"`
	LeaseDurationSecs    int    `json:"lease_duration_secs"`
	HeartbeatIntervalSec int    `json:"heartbeat_interval_secs"`
}

// Register registers a new worker.
func (r *WorkersResource) Register(ctx context.Context, req *RegisterWorkerRequest) (*RegisterWorkerResponse, error) {
	var result RegisterWorkerResponse
	if err := r.base.Post(ctx, "/api/v1/workers/register", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// WorkerHeartbeatRequest is the request for a worker heartbeat.
type WorkerHeartbeatRequest struct {
	CurrentJobs int            `json:"current_jobs"`
	Status      *string        `json:"status,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// Heartbeat sends a heartbeat for a worker. It is retried on transient failures
// (see Base.PostAck): a worker that misses heartbeats for two minutes is marked
// offline and its jobs are released.
func (r *WorkersResource) Heartbeat(ctx context.Context, id string, req *WorkerHeartbeatRequest) error {
	path, err := idPath("/api/v1/workers/%s/heartbeat", "worker id", id)
	if err != nil {
		return err
	}
	return r.base.PostAck(ctx, path, req, nil)
}

// Deregister removes a worker registration.
func (r *WorkersResource) Deregister(ctx context.Context, id string) error {
	path, err := idPath("/api/v1/workers/%s/deregister", "worker id", id)
	if err != nil {
		return err
	}
	return r.base.Post(ctx, path, nil, nil)
}
