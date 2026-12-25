package resources

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// WebhooksResource provides access to outgoing webhook operations.
type WebhooksResource struct {
	base *Base
}

// NewWebhooksResource creates a new WebhooksResource.
func NewWebhooksResource(transport *httpx.Transport) *WebhooksResource {
	return &WebhooksResource{base: NewBase(transport)}
}

// WebhookEvent represents a webhook event type.
//
// It is a string type: an event the API adds later decodes as its name, so
// compare against the constants rather than switching exhaustively.
type WebhookEvent string

const (
	WebhookEventJobCreated         WebhookEvent = "job.created"
	WebhookEventJobStarted         WebhookEvent = "job.started"
	WebhookEventJobCompleted       WebhookEvent = "job.completed"
	WebhookEventJobFailed          WebhookEvent = "job.failed"
	WebhookEventJobCancelled       WebhookEvent = "job.cancelled"
	WebhookEventQueuePaused        WebhookEvent = "queue.paused"
	WebhookEventQueueResumed       WebhookEvent = "queue.resumed"
	WebhookEventWorkerRegistered   WebhookEvent = "worker.registered"
	WebhookEventWorkerDeregistered WebhookEvent = "worker.deregistered"
	WebhookEventScheduleTriggered  WebhookEvent = "schedule.triggered"
	// WebhookEventJobDeadlettered fires when a job moves to the dead-letter
	// queue (retries used up, or failed without retry).
	WebhookEventJobDeadlettered WebhookEvent = "job.deadlettered"
	// WebhookEventJobRetried fires when a failed, dead-lettered or cancelled
	// job is put back to pending by Jobs().Retry, a DLQ retry or a workflow
	// retry.
	WebhookEventJobRetried WebhookEvent = "job.retried"
	// WebhookEventWorkflowCompleted fires when every job of a workflow completed.
	WebhookEventWorkflowCompleted WebhookEvent = "workflow.completed"
	// WebhookEventWorkflowFailed fires when a workflow fails.
	WebhookEventWorkflowFailed WebhookEvent = "workflow.failed"
	// WebhookEventWorkflowCancelled fires once when a workflow is cancelled
	// (API 0.1.135 or later). The body is that of workflow.failed, with status
	// "cancelled".
	WebhookEventWorkflowCancelled WebhookEvent = "workflow.cancelled"
)

// WebhookFormat is the body an outgoing webhook is delivered as.
//
// It is a string type: a format the API adds later decodes as its name.
type WebhookFormat string

const (
	// WebhookFormatJSON is the signed JSON envelope (id, event, created_at,
	// data). It is the default.
	WebhookFormatJSON WebhookFormat = "json"
	// WebhookFormatSlack posts {"text": ...} for a Slack incoming webhook URL.
	WebhookFormatSlack WebhookFormat = "slack"
	// WebhookFormatDiscord posts {"content": ...} for a Discord webhook URL.
	WebhookFormatDiscord WebhookFormat = "discord"
	// WebhookFormatTeams posts a MessageCard for a Microsoft Teams incoming
	// webhook URL.
	WebhookFormatTeams WebhookFormat = "teams"
)

// OutgoingWebhook represents an outgoing webhook configuration.
type OutgoingWebhook struct {
	ID             string         `json:"id"`
	OrganizationID string         `json:"organization_id"`
	Name           string         `json:"name"`
	URL            string         `json:"url"`
	Events         []WebhookEvent `json:"events"`
	// Format is the delivery body: json (the default), slack, discord or
	// teams. Empty from servers older than 0.1.122, which only send JSON.
	Format WebhookFormat `json:"format,omitempty"`
	// Enabled turns false on its own after 20 consecutive failed deliveries:
	// the server auto-disables the webhook and it stops receiving events.
	// Re-enable it with Update and Enabled set to true - that counts against
	// the plan webhook cap, so it can fail with 429 QUOTA_EXCEEDED.
	Enabled bool `json:"enabled"`
	// FailureCount counts consecutive failed deliveries, one per delivery
	// rather than one per retry attempt, so it is roughly five times smaller
	// than a per-attempt count for the same real-world failures. A successful
	// delivery resets it to 0, including a successful manual RetryDelivery.
	FailureCount    int        `json:"failure_count"`
	LastTriggeredAt *time.Time `json:"last_triggered_at,omitempty"`
	// LastStatus is "success", "failed" or "auto_disabled". The last of those
	// means the webhook hit 20 consecutive failed deliveries and was disabled.
	LastStatus *string   `json:"last_status,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// List retrieves all outgoing webhooks.
func (r *WebhooksResource) List(ctx context.Context) ([]OutgoingWebhook, error) {
	var result []OutgoingWebhook
	// Parity with Node/Python: /outgoing-webhooks
	if err := r.base.Get(ctx, "/api/v1/outgoing-webhooks", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// CreateOutgoingWebhookRequest is the request to create an outgoing webhook.
type CreateOutgoingWebhookRequest struct {
	Name    string         `json:"name"`
	URL     string         `json:"url"`
	Events  []WebhookEvent `json:"events"`
	Secret  *string        `json:"secret,omitempty"`
	Enabled *bool          `json:"enabled,omitempty"`
	// Format is the delivery body (json, slack, discord or teams). Nil sends
	// nothing and the server uses json. An unknown value is a 400.
	Format *WebhookFormat `json:"format,omitempty"`
}

// Create creates a new outgoing webhook.
func (r *WebhooksResource) Create(ctx context.Context, req *CreateOutgoingWebhookRequest) (*OutgoingWebhook, error) {
	var result OutgoingWebhook
	if err := r.base.Post(ctx, "/api/v1/outgoing-webhooks", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Get retrieves a specific outgoing webhook.
func (r *WebhooksResource) Get(ctx context.Context, id string) (*OutgoingWebhook, error) {
	var result OutgoingWebhook
	path, err := idPath("/api/v1/outgoing-webhooks/%s", "webhook id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateOutgoingWebhookRequest is the request to update an outgoing webhook.
//
// A nil field is left out of the request body and the server keeps the current
// value. The signing secret is the exception: it is three-state, so leaving
// Secret nil keeps it, setting Secret replaces it, and setting ClearSecret
// removes it.
type UpdateOutgoingWebhookRequest struct {
	Name   *string         `json:"name,omitempty"`
	URL    *string         `json:"url,omitempty"`
	Events *[]WebhookEvent `json:"events,omitempty"`
	// Secret replaces the HMAC signing secret. Leave it nil to keep whatever
	// secret the webhook already has.
	Secret *string `json:"secret,omitempty"`
	// ClearSecret sends an explicit null secret, which DELETES the signing
	// secret: deliveries then go out unsigned, with no X-Spooled-Signature
	// header for the receiver to verify. Nothing restores the old value, so
	// set a new Secret to sign again. Setting Secret and ClearSecret together
	// is an error.
	ClearSecret bool `json:"-"`
	// Enabled is how an auto-disabled webhook is brought back: send true after
	// the server disabled it for 20 consecutive failed deliveries. The
	// re-enable counts against the plan webhook cap and can fail with 429
	// QUOTA_EXCEEDED.
	Enabled *bool `json:"enabled,omitempty"`
	// Format changes the delivery body (json, slack, discord or teams). Nil
	// keeps the current format.
	Format *WebhookFormat `json:"format,omitempty"`
}

// MarshalJSON encodes the update request, turning ClearSecret into the explicit
// JSON null that removes the signing secret. Without it the secret field is
// omitted entirely, which is what keeps the current secret - a nil *string
// alone can never express "clear this".
func (r UpdateOutgoingWebhookRequest) MarshalJSON() ([]byte, error) {
	type payload UpdateOutgoingWebhookRequest

	if !r.ClearSecret {
		return json.Marshal(payload(r))
	}
	if r.Secret != nil {
		return nil, errors.New("spooled: UpdateOutgoingWebhookRequest sets both Secret and ClearSecret; set exactly one")
	}

	body, err := json.Marshal(payload(r))
	if err != nil {
		return nil, err
	}

	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	fields["secret"] = json.RawMessage("null")
	return json.Marshal(fields)
}

// Update updates an outgoing webhook.
//
// Re-enabling an auto-disabled webhook (Enabled set to true) is charged against
// the plan webhook cap and can fail with 429 QUOTA_EXCEEDED.
func (r *WebhooksResource) Update(ctx context.Context, id string, req *UpdateOutgoingWebhookRequest) (*OutgoingWebhook, error) {
	var result OutgoingWebhook
	path, err := idPath("/api/v1/outgoing-webhooks/%s", "webhook id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Put(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Delete deletes an outgoing webhook.
func (r *WebhooksResource) Delete(ctx context.Context, id string) error {
	path, err := idPath("/api/v1/outgoing-webhooks/%s", "webhook id", id)
	if err != nil {
		return err
	}
	return r.base.Delete(ctx, path)
}

// TestWebhookResponse is the response from testing a webhook.
type TestWebhookResponse struct {
	Success        bool    `json:"success"`
	StatusCode     *int    `json:"status_code,omitempty"`
	ResponseTimeMs int     `json:"response_time_ms"`
	Error          *string `json:"error,omitempty"`
}

// Test sends a test request to a webhook.
func (r *WebhooksResource) Test(ctx context.Context, id string) (*TestWebhookResponse, error) {
	var result TestWebhookResponse
	path, err := idPath("/api/v1/outgoing-webhooks/%s/test", "webhook id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// WebhookDeliveryStatus represents the status of a webhook delivery.
type WebhookDeliveryStatus string

const (
	WebhookDeliveryStatusPending WebhookDeliveryStatus = "pending"
	WebhookDeliveryStatusSuccess WebhookDeliveryStatus = "success"
	WebhookDeliveryStatusFailed  WebhookDeliveryStatus = "failed"
)

// OutgoingWebhookDelivery represents a webhook delivery attempt.
type OutgoingWebhookDelivery struct {
	ID        string       `json:"id"`
	WebhookID string       `json:"webhook_id"`
	Event     WebhookEvent `json:"event"`
	// Payload is the delivered JSON object.
	Payload      map[string]any        `json:"payload"`
	Status       WebhookDeliveryStatus `json:"status"`
	StatusCode   *int                  `json:"status_code,omitempty"`
	ResponseBody *string               `json:"response_body,omitempty"`
	Error        *string               `json:"error,omitempty"`
	Attempts     int                   `json:"attempts"`
	CreatedAt    time.Time             `json:"created_at"`
	DeliveredAt  *time.Time            `json:"delivered_at,omitempty"`
}

// ListDeliveriesParams are parameters for listing webhook deliveries.
//
// GET /outgoing-webhooks/{id}/deliveries takes no query parameters: it always
// returns the newest 100 deliveries. Status, Offset and Limit are applied
// client-side to that list (they used to be sent and ignored).
type ListDeliveriesParams struct {
	Status *WebhookDeliveryStatus `json:"status,omitempty"`
	Limit  *int                   `json:"limit,omitempty"`
	Offset *int                   `json:"offset,omitempty"`
}

// Deliveries retrieves delivery attempts for a webhook, newest first.
//
// This is not a durable audit log. Only the newest 100 deliveries per webhook
// are readable, and rows are removed by the per-organization retention sweep
// once they pass the plan's history retention window: 1 day on free, 7 on
// starter, 30 on pro, 90 on enterprise. Copy anything you need to keep longer.
func (r *WebhooksResource) Deliveries(ctx context.Context, id string, params *ListDeliveriesParams) ([]OutgoingWebhookDelivery, error) {
	var result []OutgoingWebhookDelivery
	path, err := idPath("/api/v1/outgoing-webhooks/%s/deliveries", "webhook id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	if params == nil {
		return result, nil
	}

	if params.Status != nil {
		filtered := make([]OutgoingWebhookDelivery, 0, len(result))
		for _, d := range result {
			if d.Status == *params.Status {
				filtered = append(filtered, d)
			}
		}
		result = filtered
	}
	return paginate(result, params.Offset, params.Limit), nil
}

// RetryDeliveryResponse is the response from retrying a webhook delivery.
type RetryDeliveryResponse struct {
	Success bool    `json:"success"`
	Message *string `json:"message,omitempty"`
	Error   *string `json:"error,omitempty"`
}

// RetryDelivery retries a failed webhook delivery. A retry that succeeds resets
// the webhook's FailureCount to 0.
func (r *WebhooksResource) RetryDelivery(ctx context.Context, webhookID, deliveryID string) (*RetryDeliveryResponse, error) {
	var result RetryDeliveryResponse
	webhook, err := httpx.IDSegment("webhook id", webhookID)
	if err != nil {
		return nil, err
	}
	delivery, err := httpx.IDSegment("delivery id", deliveryID)
	if err != nil {
		return nil, err
	}
	path := "/api/v1/outgoing-webhooks/" + webhook + "/retry/" + delivery
	if err := r.base.Post(ctx, path, nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
