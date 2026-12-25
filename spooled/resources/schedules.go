package resources

import (
	"context"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// SchedulesResource provides access to schedule operations.
type SchedulesResource struct {
	base *Base
	// knowsOffset is set when the server has shown that it applies an offset.
	knowsOffset atomic.Bool
}

// NewSchedulesResource creates a new SchedulesResource.
func NewSchedulesResource(transport *httpx.Transport) *SchedulesResource {
	return &SchedulesResource{base: NewBase(transport)}
}

// Schedule represents a scheduled job.
type Schedule struct {
	ID              string     `json:"id"`
	OrganizationID  string     `json:"organization_id"`
	Name            string     `json:"name"`
	Description     *string    `json:"description,omitempty"`
	CronExpression  string     `json:"cron_expression"`
	Timezone        string     `json:"timezone"`
	QueueName       string     `json:"queue_name"`
	PayloadTemplate any        `json:"payload_template"`
	Priority        int        `json:"priority"`
	MaxRetries      int        `json:"max_retries"`
	TimeoutSeconds  int        `json:"timeout_seconds"`
	IsActive        bool       `json:"is_active"`
	LastRunAt       *time.Time `json:"last_run_at,omitempty"`
	// LastRunStatus is "running" (the job of the last run has not ended),
	// "success", or "failed" (the job was dead-lettered or cancelled, or the run
	// could not create one). It is nil for a schedule that never ran, and from a
	// server older than 0.1.135.
	LastRunStatus *ScheduleRunStatus `json:"last_run_status,omitempty"`
	NextRunAt     *time.Time         `json:"next_run_at,omitempty"`
	RunCount      int                `json:"run_count"`
	Tags          any                `json:"tags,omitempty"`
	Metadata      any                `json:"metadata,omitempty"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`
}

// ListSchedulesParams are parameters for listing schedules. The filters are applied
// before the paging.
type ListSchedulesParams struct {
	QueueName *string `json:"queue_name,omitempty"`
	IsActive  *bool   `json:"is_active,omitempty"`
	// Limit is the page size, at most 500. Unset it is 100, or 500 when a filter or
	// an Offset is given.
	Limit  *int `json:"limit,omitempty"`
	Offset *int `json:"offset,omitempty"`
}

func (p *ListSchedulesParams) matches(s *Schedule) bool {
	return (p.QueueName == nil || s.QueueName == *p.QueueName) && (p.IsActive == nil || s.IsActive == *p.IsActive)
}

// maxScheduleListLimit is the largest page GET /schedules returns.
const maxScheduleListLimit = 500

// List retrieves schedules, newest first.
//
// Servers before 0.1.121 know the limit only. List then applies the filters and the
// Offset itself, to the newest 500 schedules, which are all that such a server
// returns.
func (r *SchedulesResource) List(ctx context.Context, params *ListSchedulesParams) ([]Schedule, error) {
	if params == nil {
		params = &ListSchedulesParams{}
	}
	filters := url.Values{}
	if params.QueueName != nil {
		filters.Set("queue_name", *params.QueueName)
	}
	if params.IsActive != nil {
		filters.Set("is_active", strconv.FormatBool(*params.IsActive))
	}
	get := func(limit, offset *int) (list []Schedule, err error) {
		query := maps.Clone(filters)
		AddPaginationParams(query, limit, offset)
		err = r.base.GetWithQuery(ctx, "/api/v1/schedules", query, &list)
		return list, err
	}

	limit, largest, one := params.Limit, maxScheduleListLimit, 1
	if limit == nil && (len(filters) > 0 || params.Offset != nil) {
		limit = &largest
	}
	// The newest schedule is not on a page with an offset. An answer does not say
	// which offset it has, so the first time, the newest one is asked for.
	var newest []Schedule
	paged := params.Offset != nil && *params.Offset > 0
	if paged && !r.knowsOffset.Load() {
		var err error
		if newest, err = get(&one, nil); err != nil {
			return nil, err
		}
	}
	list, err := get(limit, params.Offset)
	if err != nil {
		return nil, err
	}
	older := slices.ContainsFunc(list, func(s Schedule) bool {
		return !params.matches(&s) || len(newest) > 0 && s.ID == newest[0].ID
	})
	if !older {
		if len(newest) > 0 {
			r.knowsOffset.Store(true)
		}
		return list, nil
	}

	if list, err = get(&largest, nil); err != nil {
		return nil, err
	}
	list = slices.DeleteFunc(list, func(s Schedule) bool { return !params.matches(&s) })
	return paginate(list, params.Offset, params.Limit), nil
}

// CreateScheduleRequest is the request to create a schedule.
type CreateScheduleRequest struct {
	Name            string  `json:"name"`
	Description     *string `json:"description,omitempty"`
	CronExpression  string  `json:"cron_expression"`
	Timezone        *string `json:"timezone,omitempty"`
	QueueName       string  `json:"queue_name"`
	PayloadTemplate any     `json:"payload_template"`
	Priority        *int    `json:"priority,omitempty"`
	MaxRetries      *int    `json:"max_retries,omitempty"`
	TimeoutSeconds  *int    `json:"timeout_seconds,omitempty"`
	Tags            any     `json:"tags,omitempty"`
	Metadata        any     `json:"metadata,omitempty"`
}

// createScheduleResponse is POST /schedules. The body is id/name/cron/next_run
// only — unmarshalling it into Schedule left IsActive false (zero value) even
// though the row is inserted active, and dropped queue/timezone/payload.
type createScheduleResponse struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	CronExpression string     `json:"cron_expression"`
	NextRunAt      *time.Time `json:"next_run_at,omitempty"`
}

// Create creates a new schedule.
//
// POST /schedules answers with the id, name, cron expression and next run
// only, so Create reads the new schedule back with one GET (a single attempt,
// without retries) and returns the stored values (server defaults for
// max_retries and timeout_seconds, organization_id, created_at...). If that
// read fails the schedule still exists, so Create does not report an error: it
// returns the create response with the request's fields filled in, and
// OrganizationID, CreatedAt and UpdatedAt stay zero (as do MaxRetries and
// TimeoutSeconds when the request left them unset). If ctx is done by then,
// Create returns that same schedule together with ctx.Err().
func (r *SchedulesResource) Create(ctx context.Context, req *CreateScheduleRequest) (*Schedule, error) {
	var created createScheduleResponse
	if err := r.base.Post(ctx, "/api/v1/schedules", req, &created); err != nil {
		return nil, err
	}
	if path, err := idPath("/api/v1/schedules/%s", "schedule id", created.ID); err == nil {
		var stored Schedule
		err := r.base.getOnce(ctx, path, &stored)
		if err == nil && stored.ID != "" {
			return &stored, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return scheduleFromCreate(created, req), ctxErr
		}
	}
	return scheduleFromCreate(created, req), nil
}

func scheduleFromCreate(created createScheduleResponse, req *CreateScheduleRequest) *Schedule {
	s := &Schedule{
		ID:             created.ID,
		Name:           created.Name,
		CronExpression: created.CronExpression,
		NextRunAt:      created.NextRunAt,
		Timezone:       "UTC",
		IsActive:       true,
	}
	if req == nil {
		return s
	}
	s.QueueName = req.QueueName
	s.PayloadTemplate = req.PayloadTemplate
	s.Description = req.Description
	s.Tags = req.Tags
	s.Metadata = req.Metadata
	if req.Timezone != nil && *req.Timezone != "" {
		s.Timezone = *req.Timezone
	}
	if req.Priority != nil {
		s.Priority = *req.Priority
	}
	if req.MaxRetries != nil {
		s.MaxRetries = *req.MaxRetries
	}
	if req.TimeoutSeconds != nil {
		s.TimeoutSeconds = *req.TimeoutSeconds
	}
	return s
}

// Get retrieves a specific schedule.
func (r *SchedulesResource) Get(ctx context.Context, id string) (*Schedule, error) {
	var result Schedule
	path, err := idPath("/api/v1/schedules/%s", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateScheduleRequest is the request to update a schedule.
type UpdateScheduleRequest struct {
	Name           *string `json:"name,omitempty"`
	Description    *string `json:"description,omitempty"`
	CronExpression *string `json:"cron_expression,omitempty"`
	Timezone       *string `json:"timezone,omitempty"`
	// QueueName cannot be changed: the API has no such field in an update. Update
	// saves the other changes, and the schedule it returns has the old queue. Delete
	// and recreate the schedule to move it to another queue.
	//
	// Deprecated: has no effect.
	QueueName       *string `json:"queue_name,omitempty"`
	PayloadTemplate any     `json:"payload_template,omitempty"`
	Priority        *int    `json:"priority,omitempty"`
	MaxRetries      *int    `json:"max_retries,omitempty"`
	TimeoutSeconds  *int    `json:"timeout_seconds,omitempty"`
	IsActive        *bool   `json:"is_active,omitempty"`
	Tags            any     `json:"tags,omitempty"`
	Metadata        any     `json:"metadata,omitempty"`
}

// Update updates a schedule.
func (r *SchedulesResource) Update(ctx context.Context, id string, req *UpdateScheduleRequest) (*Schedule, error) {
	var result Schedule
	path, err := idPath("/api/v1/schedules/%s", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Put(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Delete deletes a schedule.
func (r *SchedulesResource) Delete(ctx context.Context, id string) error {
	path, err := idPath("/api/v1/schedules/%s", "schedule id", id)
	if err != nil {
		return err
	}
	return r.base.Delete(ctx, path)
}

// Pause pauses a schedule.
func (r *SchedulesResource) Pause(ctx context.Context, id string) (*Schedule, error) {
	var result Schedule
	path, err := idPath("/api/v1/schedules/%s/pause", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Resume resumes a paused schedule.
func (r *SchedulesResource) Resume(ctx context.Context, id string) (*Schedule, error) {
	var result Schedule
	path, err := idPath("/api/v1/schedules/%s/resume", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// TriggerScheduleResponse is the response from triggering a schedule.
type TriggerScheduleResponse struct {
	JobID       string    `json:"job_id"`
	TriggeredAt time.Time `json:"triggered_at"`
}

// Trigger manually triggers a schedule.
func (r *SchedulesResource) Trigger(ctx context.Context, id string) (*TriggerScheduleResponse, error) {
	var result TriggerScheduleResponse
	path, err := idPath("/api/v1/schedules/%s/trigger", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ScheduleRunStatus represents the status of a schedule run.
type ScheduleRunStatus string

const (
	ScheduleRunStatusPending   ScheduleRunStatus = "pending"
	ScheduleRunStatusRunning   ScheduleRunStatus = "running"
	ScheduleRunStatusCompleted ScheduleRunStatus = "completed"
	ScheduleRunStatusFailed    ScheduleRunStatus = "failed"
	// ScheduleRunStatusSuccess is how Schedule.LastRunStatus says that the job of
	// the last run completed.
	ScheduleRunStatusSuccess ScheduleRunStatus = "success"
)

// ScheduleRun represents a schedule execution run.
type ScheduleRun struct {
	ID           string            `json:"id"`
	ScheduleID   string            `json:"schedule_id"`
	JobID        *string           `json:"job_id,omitempty"`
	Status       ScheduleRunStatus `json:"status"`
	ErrorMessage *string           `json:"error_message,omitempty"`
	StartedAt    time.Time         `json:"started_at"`
	CompletedAt  *time.Time        `json:"completed_at,omitempty"`
	// JobStatus is the current status of the run's job, nil when there is no job
	// (any more).
	JobStatus *JobStatus `json:"job_status,omitempty"`
}

// History retrieves the run history for a schedule.
func (r *SchedulesResource) History(ctx context.Context, id string, limit *int) ([]ScheduleRun, error) {
	query := url.Values{}
	if limit != nil {
		AddPaginationParams(query, limit, nil)
	}

	var result []ScheduleRun
	path, err := idPath("/api/v1/schedules/%s/history", "schedule id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.GetWithQuery(ctx, path, query, &result); err != nil {
		return nil, err
	}
	return result, nil
}
