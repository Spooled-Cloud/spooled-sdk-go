package resources

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// WorkflowsResource provides access to workflow operations.
type WorkflowsResource struct {
	base *Base
	jobs *WorkflowJobsResource
}

// NewWorkflowsResource creates a new WorkflowsResource.
func NewWorkflowsResource(transport *httpx.Transport) *WorkflowsResource {
	base := NewBase(transport)
	return &WorkflowsResource{
		base: base,
		jobs: &WorkflowJobsResource{base: base},
	}
}

// Jobs returns the workflow jobs sub-resource.
func (r *WorkflowsResource) Jobs() *WorkflowJobsResource {
	return r.jobs
}

// WorkflowStatus represents the status of a workflow.
type WorkflowStatus string

const (
	WorkflowStatusPending   WorkflowStatus = "pending"
	WorkflowStatusRunning   WorkflowStatus = "running"
	WorkflowStatusCompleted WorkflowStatus = "completed"
	WorkflowStatusFailed    WorkflowStatus = "failed"
	WorkflowStatusCancelled WorkflowStatus = "cancelled"
)

// Workflow represents a workflow.
type Workflow struct {
	ID             string         `json:"id"`
	OrganizationID string         `json:"organization_id"`
	Name           string         `json:"name"`
	Description    *string        `json:"description,omitempty"`
	Status         WorkflowStatus `json:"status"`
	TotalJobs      int            `json:"total_jobs"`
	CompletedJobs  int            `json:"completed_jobs"`
	FailedJobs     int            `json:"failed_jobs"`
	CreatedAt      time.Time      `json:"created_at"`
	StartedAt      *time.Time     `json:"started_at,omitempty"`
	CompletedAt    *time.Time     `json:"completed_at,omitempty"`
	// Metadata is the workflow's metadata when it is a JSON object, and nil
	// otherwise. RawMetadata has it whatever its JSON type.
	Metadata    map[string]any `json:"metadata,omitempty"`
	RawMetadata any            `json:"-"`
}

// UnmarshalJSON maps GET /workflows/{id} progress counts onto TotalJobs.
// List/cancel/retry send top-level total_jobs; GET detail does not.
func (w *Workflow) UnmarshalJSON(data []byte) error {
	type workflowAlias Workflow
	aux := struct {
		*workflowAlias
		// Hides the field of the alias. An array or a string there used to fail the
		// workflow, and with it every list that contained it.
		Metadata any `json:"metadata"`
		Progress *struct {
			Total     int `json:"total"`
			Completed int `json:"completed"`
			Failed    int `json:"failed"`
		} `json:"progress"`
	}{workflowAlias: (*workflowAlias)(w)}
	if err := unmarshalJSON(data, &aux); err != nil {
		return err
	}
	w.RawMetadata = aux.Metadata
	w.Metadata, _ = aux.Metadata.(map[string]any)
	restoreNumbers(reflect.ValueOf(w)) // also for callers that json.Unmarshal a Workflow directly
	if aux.Progress != nil {
		if w.TotalJobs == 0 {
			w.TotalJobs = aux.Progress.Total
		}
		if w.CompletedJobs == 0 {
			w.CompletedJobs = aux.Progress.Completed
		}
		if w.FailedJobs == 0 {
			w.FailedJobs = aux.Progress.Failed
		}
	}
	return nil
}

// ListWorkflowsParams are parameters for listing workflows.
type ListWorkflowsParams struct {
	Status *WorkflowStatus `json:"status,omitempty"`
	Limit  *int            `json:"limit,omitempty"`
	Offset *int            `json:"offset,omitempty"`
}

// List retrieves all workflows.
func (r *WorkflowsResource) List(ctx context.Context, params *ListWorkflowsParams) ([]Workflow, error) {
	query := url.Values{}
	if params != nil {
		if params.Status != nil {
			query.Set("status", string(*params.Status))
		}
		AddPaginationParams(query, params.Limit, params.Offset)
	}

	var result []Workflow
	if err := r.base.GetWithQuery(ctx, "/api/v1/workflows", query, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// DependencyMode specifies how job dependencies are evaluated.
type DependencyMode string

const (
	DependencyModeAll DependencyMode = "all"
	DependencyModeAny DependencyMode = "any"
)

// WorkflowJobDefinition defines a job within a workflow.
//
// Payload is `any`: `WorkflowJobDefinition.payload` on the API is
// `serde_json::Value`, so an array or scalar is a valid job payload.
type WorkflowJobDefinition struct {
	Key            string          `json:"key"`
	QueueName      string          `json:"queue_name"`
	Payload        any             `json:"payload"`
	DependsOn      []string        `json:"depends_on,omitempty"`
	DependencyMode *DependencyMode `json:"dependency_mode,omitempty"`
	Priority       *int            `json:"priority,omitempty"`
	MaxRetries     *int            `json:"max_retries,omitempty"`
	TimeoutSeconds *int            `json:"timeout_seconds,omitempty"`
	// ExpiresAt removes the job if it has not started by then.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateWorkflowRequest is the request to create a workflow.
type CreateWorkflowRequest struct {
	Name        string                  `json:"name"`
	Description *string                 `json:"description,omitempty"`
	Jobs        []WorkflowJobDefinition `json:"jobs"`
	Metadata    map[string]any          `json:"metadata,omitempty"`
}

// WorkflowJobMapping maps a workflow job key to its job ID.
type WorkflowJobMapping struct {
	Key   string `json:"key"`
	JobID string `json:"job_id"`
}

// CreateWorkflowResponse is the response from creating a workflow.
//
// JobIDs is the only place the API returns the job keys: workflow details
// (Get, Jobs().ListJobs, Jobs().GetJob, Jobs().GetJobsStatus) carry job IDs
// but no keys. Keep this response, or the map from KeyByJobID, to translate.
type CreateWorkflowResponse struct {
	WorkflowID string               `json:"workflow_id"`
	JobIDs     []WorkflowJobMapping `json:"job_ids"`
}

// KeyByJobID maps each created job's ID to the key it was defined with.
func (r *CreateWorkflowResponse) KeyByJobID() map[string]string {
	keys := make(map[string]string, len(r.JobIDs))
	for _, m := range r.JobIDs {
		keys[m.JobID] = m.Key
	}
	return keys
}

// JobID returns the ID of the job created for key.
func (r *CreateWorkflowResponse) JobID(key string) (string, bool) {
	for _, m := range r.JobIDs {
		if m.Key == key {
			return m.JobID, true
		}
	}
	return "", false
}

// ApplyKeys fills in Key on jobs from this create response, matching by job
// ID. Jobs it does not know keep their Key.
func (r *CreateWorkflowResponse) ApplyKeys(jobs []WorkflowJob) {
	keys := r.KeyByJobID()
	for i := range jobs {
		if key, ok := keys[jobs[i].ID]; ok && jobs[i].Key == "" {
			jobs[i].Key = key
		}
	}
}

// Create creates a new workflow.
func (r *WorkflowsResource) Create(ctx context.Context, req *CreateWorkflowRequest) (*CreateWorkflowResponse, error) {
	var result CreateWorkflowResponse
	if err := r.base.Post(ctx, "/api/v1/workflows", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Get retrieves a specific workflow.
func (r *WorkflowsResource) Get(ctx context.Context, id string) (*Workflow, error) {
	var result Workflow
	path, err := idPath("/api/v1/workflows/%s", "workflow id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Cancel cancels a workflow.
func (r *WorkflowsResource) Cancel(ctx context.Context, id string) error {
	path, err := idPath("/api/v1/workflows/%s/cancel", "workflow id", id)
	if err != nil {
		return err
	}
	return r.base.Post(ctx, path, nil, nil)
}

// Retry retries a failed workflow.
func (r *WorkflowsResource) Retry(ctx context.Context, id string) (*Workflow, error) {
	var result Workflow
	path, err := idPath("/api/v1/workflows/%s/retry", "workflow id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// WorkflowJobsResource provides access to workflow job operations.
type WorkflowJobsResource struct {
	base *Base
}

// WorkflowJobError is the error object on a job in GET /workflows/{id}.
// The jobs table stores only last_error; the API wraps it as {type, message}.
type WorkflowJobError struct {
	Type    string  `json:"type"`
	Message string  `json:"message"`
	Stack   *string `json:"stack,omitempty"`
}

// WorkflowJob represents a job within a workflow with dependencies info.
type WorkflowJob struct {
	ID string `json:"id"`
	// Key is the key the job was defined with. Backend 0.1.129+ returns it on
	// workflow details (Jobs().ListJobs, Jobs().GetJob); it is empty for
	// workflows created earlier, where CreateWorkflowResponse.ApplyKeys (or
	// KeyByJobID) fills it from the create response.
	Key            string            `json:"key,omitempty"`
	QueueName      string            `json:"queue_name"`
	Status         JobStatus         `json:"status"`
	Payload        any               `json:"payload,omitempty"`
	Result         any               `json:"result,omitempty"`
	Error          *WorkflowJobError `json:"error,omitempty"`
	DependsOn      []string          `json:"depends_on,omitempty"`
	DependencyMode *string           `json:"dependency_mode,omitempty"`
	// Attempt is retry_count as the detail document reports it.
	Attempt int `json:"attempt,omitempty"`
	// TimeoutSeconds is the detail document's timeout_ms, converted to seconds.
	TimeoutSeconds int        `json:"timeout_seconds,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
}

type workflowDetailJob struct {
	ID          string            `json:"id"`
	Key         string            `json:"key"`
	Queue       string            `json:"queue"`
	QueueName   string            `json:"queue_name"`
	Status      JobStatus         `json:"status"`
	Payload     any               `json:"payload"`
	Result      any               `json:"result"`
	Error       *WorkflowJobError `json:"error"`
	Attempt     int               `json:"attempt"`
	TimeoutMs   *int64            `json:"timeout_ms"`
	CreatedAt   time.Time         `json:"created_at"`
	StartedAt   *time.Time        `json:"started_at"`
	CompletedAt *time.Time        `json:"completed_at"`
}

type workflowDetailDep struct {
	ParentJobID string `json:"parent_job_id"`
	ChildJobID  string `json:"child_job_id"`
}

type workflowDetail struct {
	ID           string              `json:"id"`
	Jobs         []workflowDetailJob `json:"jobs"`
	Dependencies []workflowDetailDep `json:"dependencies"`
}

func jobsFromWorkflowDetail(detail workflowDetail) []WorkflowJob {
	jobs := make([]WorkflowJob, 0, len(detail.Jobs))
	for _, raw := range detail.Jobs {
		queue := raw.QueueName
		if queue == "" {
			queue = raw.Queue
		}
		dependsOn := make([]string, 0)
		for _, edge := range detail.Dependencies {
			if edge.ChildJobID == raw.ID {
				dependsOn = append(dependsOn, edge.ParentJobID)
			}
		}
		jobs = append(jobs, WorkflowJob{
			ID:             raw.ID,
			Key:            raw.Key,
			QueueName:      queue,
			Status:         raw.Status,
			Payload:        raw.Payload,
			Result:         raw.Result,
			Error:          raw.Error,
			DependsOn:      dependsOn,
			Attempt:        raw.Attempt,
			TimeoutSeconds: timeoutSecondsFromMs(raw.TimeoutMs),
			CreatedAt:      raw.CreatedAt,
			StartedAt:      raw.StartedAt,
			CompletedAt:    raw.CompletedAt,
		})
	}
	return jobs
}

// timeoutSecondsFromMs converts the detail document's timeout_ms
// (timeout_seconds * 1000) back to seconds. A positive value under one
// second becomes 1, so it is not reported as unset.
func timeoutSecondsFromMs(ms *int64) int {
	if ms == nil || *ms <= 0 {
		return 0
	}
	secs := int(*ms / 1000)
	if secs < 1 {
		return 1
	}
	return secs
}

// ListJobs retrieves all jobs in a workflow.
//
// The backend has no /workflows/{id}/jobs route; job rows live on GET /workflows/{id}.
// Those rows carry no job key, so Key is empty: see CreateWorkflowResponse.ApplyKeys.
func (r *WorkflowJobsResource) ListJobs(ctx context.Context, workflowID string) ([]WorkflowJob, error) {
	var detail workflowDetail
	path, err := idPath("/api/v1/workflows/%s", "workflow id", workflowID)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &detail); err != nil {
		return nil, err
	}
	return jobsFromWorkflowDetail(detail), nil
}

// GetJob retrieves a specific job in a workflow.
func (r *WorkflowJobsResource) GetJob(ctx context.Context, workflowID, jobID string) (*WorkflowJob, error) {
	jobs, err := r.ListJobs(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		if jobs[i].ID == jobID {
			return &jobs[i], nil
		}
	}
	return nil, &httpx.NotFoundError{APIError: &httpx.APIError{
		StatusCode: http.StatusNotFound,
		Code:       "NOT_FOUND",
		Message:    fmt.Sprintf("Job %s not found in workflow %s", jobID, workflowID),
	}}
}

// WorkflowJobStatus represents the status of jobs in a workflow.
type WorkflowJobStatusResponse struct {
	Jobs []WorkflowJobStatus `json:"jobs"`
}

// WorkflowJobStatus represents a job's status in a workflow.
type WorkflowJobStatus struct {
	// Key is empty unless the API returns job keys, which it currently does
	// not; map JobID back to a key with CreateWorkflowResponse.KeyByJobID.
	Key       string    `json:"key,omitempty"`
	JobID     string    `json:"job_id"`
	Status    JobStatus `json:"status"`
	DependsOn []string  `json:"depends_on,omitempty"`
}

// GetJobsStatus retrieves the status of all jobs in a workflow.
func (r *WorkflowJobsResource) GetJobsStatus(ctx context.Context, workflowID string) (*WorkflowJobStatusResponse, error) {
	jobs, err := r.ListJobs(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	statuses := make([]WorkflowJobStatus, 0, len(jobs))
	for _, job := range jobs {
		statuses = append(statuses, WorkflowJobStatus{
			Key:       job.Key,
			JobID:     job.ID,
			Status:    job.Status,
			DependsOn: job.DependsOn,
		})
	}
	return &WorkflowJobStatusResponse{Jobs: statuses}, nil
}

// Job dependencies (can be used standalone)

// DependencyInfo is one edge on GET /jobs/{id}/dependencies.
type DependencyInfo struct {
	JobID     string `json:"job_id"`
	QueueName string `json:"queue_name"`
	Status    string `json:"status"`
}

// JobWithDependencies is GET /jobs/{id}/dependencies.
type JobWithDependencies struct {
	JobID           string           `json:"job_id"`
	Dependencies    []DependencyInfo `json:"dependencies"`
	Dependents      []DependencyInfo `json:"dependents"`
	DependenciesMet bool             `json:"dependencies_met"`
}

// GetJobDependencies retrieves dependencies for a job.
func (r *WorkflowsResource) GetJobDependencies(ctx context.Context, jobID string) (*JobWithDependencies, error) {
	var result JobWithDependencies
	path, err := jobPath("/api/v1/jobs/%s/dependencies", jobID)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// AddDependenciesRequest is the request to add job dependencies.
type AddDependenciesRequest struct {
	DependsOn      []string        `json:"depends_on"`
	DependencyMode *DependencyMode `json:"dependency_mode,omitempty"`
}

// AddDependenciesResponse is the response from adding dependencies.
type AddDependenciesResponse struct {
	DependenciesAdded int      `json:"dependencies_added"`
	DependenciesMet   bool     `json:"dependencies_met"`
	Success           bool     `json:"success"`
	Dependencies      []string `json:"dependencies,omitempty"`
}

// AddJobDependencies adds dependencies to a job.
func (r *WorkflowsResource) AddJobDependencies(ctx context.Context, jobID string, req *AddDependenciesRequest) (*AddDependenciesResponse, error) {
	var result AddDependenciesResponse
	path, err := jobPath("/api/v1/jobs/%s/dependencies", jobID)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, req, &result); err != nil {
		return nil, err
	}
	if !result.Success {
		result.Success = result.DependenciesAdded > 0
	}
	return &result, nil
}
