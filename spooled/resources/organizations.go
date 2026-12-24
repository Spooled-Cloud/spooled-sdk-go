package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// OrganizationsResource provides access to organization operations.
type OrganizationsResource struct {
	base *Base
}

// NewOrganizationsResource creates a new OrganizationsResource.
func NewOrganizationsResource(transport *httpx.Transport) *OrganizationsResource {
	return &OrganizationsResource{base: NewBase(transport)}
}

// PlanTier represents a subscription plan tier.
type PlanTier string

const (
	PlanTierFree       PlanTier = "free"
	PlanTierStarter    PlanTier = "starter"
	PlanTierPro        PlanTier = "pro"
	PlanTierEnterprise PlanTier = "enterprise"
)

// Organization represents an organization.
type Organization struct {
	ID                       string         `json:"id"`
	Name                     string         `json:"name"`
	Slug                     string         `json:"slug"`
	PlanTier                 PlanTier       `json:"plan_tier"`
	BillingEmail             *string        `json:"billing_email,omitempty"`
	Settings                 map[string]any `json:"settings"`
	CustomLimits             map[string]any `json:"custom_limits,omitempty"`
	StripeCustomerID         *string        `json:"stripe_customer_id,omitempty"`
	StripeSubscriptionID     *string        `json:"stripe_subscription_id,omitempty"`
	StripeSubscriptionStatus *string        `json:"stripe_subscription_status,omitempty"`
	StripeCurrentPeriodEnd   *time.Time     `json:"stripe_current_period_end,omitempty"`
	StripeCancelAtPeriodEnd  *bool          `json:"stripe_cancel_at_period_end,omitempty"`
	CreatedAt                time.Time      `json:"created_at"`
	UpdatedAt                time.Time      `json:"updated_at"`

	// Usage is filled by Admin().ListOrganizations only.
	Usage *AdminUsage `json:"usage,omitempty"`
	// UsageInfo, APIKeysCount and TotalJobs are filled by Admin().GetOrganization
	// only.
	UsageInfo    *UsageInfo `json:"usage_info,omitempty"`
	APIKeysCount *int64     `json:"api_keys_count,omitempty"`
	TotalJobs    *int64     `json:"total_jobs,omitempty"`
}

// AdminUsage is what an organization uses now, as the admin list shows it.
type AdminUsage struct {
	JobsToday  int64 `json:"jobs_today"`
	ActiveJobs int64 `json:"active_jobs"`
	Queues     int64 `json:"queues"`
	Workers    int64 `json:"workers"`
	APIKeys    int64 `json:"api_keys"`
}

// List retrieves all organizations for the current user.
func (r *OrganizationsResource) List(ctx context.Context) ([]Organization, error) {
	var result []Organization
	if err := r.base.Get(ctx, "/api/v1/organizations", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// CreateOrganizationRequest is the request to create an organization.
type CreateOrganizationRequest struct {
	Name         string  `json:"name"`
	Slug         string  `json:"slug"`
	BillingEmail *string `json:"billing_email,omitempty"`
}

// CreateOrganizationResponse is the response from creating an organization.
type CreateOrganizationResponse struct {
	Organization Organization         `json:"organization"`
	APIKey       CreateAPIKeyResponse `json:"api_key"`
}

// Create creates a new organization.
func (r *OrganizationsResource) Create(ctx context.Context, req *CreateOrganizationRequest) (*CreateOrganizationResponse, error) {
	var result CreateOrganizationResponse
	if err := r.base.Post(ctx, "/api/v1/organizations", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Get retrieves a specific organization.
func (r *OrganizationsResource) Get(ctx context.Context, id string) (*Organization, error) {
	var result Organization
	path, err := organizationPath("/api/v1/organizations/%s", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateOrganizationRequest is the request to update an organization.
type UpdateOrganizationRequest struct {
	Name         *string `json:"name,omitempty"`
	BillingEmail *string `json:"billing_email,omitempty"`
	// Settings replaces the settings. An empty map is not sent; set ClearSettings
	// to remove all settings (the webhook token stays).
	Settings      map[string]any `json:"settings,omitempty"`
	ClearSettings bool           `json:"-"`
}

// MarshalJSON encodes the request, turning ClearSettings into the explicit empty
// object that removes the settings.
func (r UpdateOrganizationRequest) MarshalJSON() ([]byte, error) {
	type payload UpdateOrganizationRequest
	if !r.ClearSettings {
		return json.Marshal(payload(r))
	}
	if len(r.Settings) > 0 {
		return nil, errors.New("spooled: UpdateOrganizationRequest sets both Settings and ClearSettings; set exactly one")
	}
	return json.Marshal(struct {
		payload
		Settings struct{} `json:"settings"`
	}{payload: payload(r)})
}

// Update updates an organization.
func (r *OrganizationsResource) Update(ctx context.Context, id string, req *UpdateOrganizationRequest) (*Organization, error) {
	var result Organization
	path, err := organizationPath("/api/v1/organizations/%s", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Put(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Delete deletes an organization.
func (r *OrganizationsResource) Delete(ctx context.Context, id string) error {
	path, err := organizationPath("/api/v1/organizations/%s", id)
	if err != nil {
		return err
	}
	return r.base.Delete(ctx, path)
}

// UsageInfo represents organization usage information.
type UsageInfo struct {
	Plan            string         `json:"plan"`
	PlanDisplayName string         `json:"plan_display_name"`
	Limits          PlanLimits     `json:"limits"`
	Usage           ResourceUsage  `json:"usage"`
	Warnings        []UsageWarning `json:"warnings,omitempty"`
}

// PlanLimits represents the limits for a plan.
type PlanLimits struct {
	Tier                       string `json:"tier"`
	DisplayName                string `json:"display_name"`
	MaxJobsPerDay              *int   `json:"max_jobs_per_day,omitempty"`
	MaxActiveJobs              *int   `json:"max_active_jobs,omitempty"`
	MaxQueues                  *int   `json:"max_queues,omitempty"`
	MaxWorkers                 *int   `json:"max_workers,omitempty"`
	MaxAPIKeys                 *int   `json:"max_api_keys,omitempty"`
	MaxSchedules               *int   `json:"max_schedules,omitempty"`
	MaxWorkflows               *int   `json:"max_workflows,omitempty"`
	MaxWebhooks                *int   `json:"max_webhooks,omitempty"`
	MaxPayloadSizeBytes        int    `json:"max_payload_size_bytes"`
	RateLimitRequestsPerSecond int    `json:"rate_limit_requests_per_second"`
	RateLimitBurst             int    `json:"rate_limit_burst"`
	JobRetentionDays           int    `json:"job_retention_days"`
	HistoryRetentionDays       int    `json:"history_retention_days"`
}

// ResourceUsage represents current resource usage.
type ResourceUsage struct {
	JobsToday  UsageItem `json:"jobs_today"`
	ActiveJobs UsageItem `json:"active_jobs"`
	Queues     UsageItem `json:"queues"`
	Workers    UsageItem `json:"workers"`
	APIKeys    UsageItem `json:"api_keys"`
	Schedules  UsageItem `json:"schedules"`
	Workflows  UsageItem `json:"workflows"`
	Webhooks   UsageItem `json:"webhooks"`
}

// UsageItem represents usage for a single resource type.
type UsageItem struct {
	Current    int      `json:"current"`
	Limit      *int     `json:"limit,omitempty"`
	Percentage *float64 `json:"percentage,omitempty"`
	IsDisabled bool     `json:"is_disabled"`
}

// UsageWarning represents a usage warning.
type UsageWarning struct {
	Resource string `json:"resource"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

// Usage retrieves usage information for the authenticated organization.
// id is unused; the backend route is GET /organizations/usage (org from the
// API key), not /organizations/{id}/usage.
func (r *OrganizationsResource) Usage(ctx context.Context, id string) (*UsageInfo, error) {
	_ = id
	var result UsageInfo
	if err := r.base.Get(ctx, "/api/v1/organizations/usage", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// OrganizationMember represents a member of an organization.
type OrganizationMember struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	JoinedAt  time.Time `json:"joined_at"`
	InvitedBy *string   `json:"invited_by,omitempty"`
}

// Members retrieves members of an organization.
func (r *OrganizationsResource) Members(ctx context.Context, id string) ([]OrganizationMember, error) {
	var result []OrganizationMember
	path, err := organizationPath("/api/v1/organizations/%s/members", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// BillingEmailVerification is the state of the organization's billing email.
type BillingEmailVerification struct {
	// Status is "code_sent" or "verified".
	Status string `json:"status"`
	// EmailSentTo is the masked address the code went to.
	EmailSentTo *string `json:"email_sent_to,omitempty"`
}

// StartBillingEmailVerification sends a code to the organization's billing email
// (or to the address it is about to be changed to). An address that is verified
// already gets none.
func (r *OrganizationsResource) StartBillingEmailVerification(ctx context.Context) (*BillingEmailVerification, error) {
	var result BillingEmailVerification
	if err := r.base.Post(ctx, "/api/v1/organizations/billing-email/verification", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// VerifyBillingEmail confirms the billing email with the code sent to it.
func (r *OrganizationsResource) VerifyBillingEmail(ctx context.Context, code string) (*BillingEmailVerification, error) {
	var result BillingEmailVerification
	if err := r.base.Post(ctx, "/api/v1/organizations/billing-email/verify", map[string]string{"code": code}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CheckSlugResponse is the response from checking slug availability.
type CheckSlugResponse struct {
	Available  bool    `json:"available"`
	Valid      bool    `json:"valid"`
	Error      *string `json:"error,omitempty"`
	Suggestion *string `json:"suggestion,omitempty"`
}

// CheckSlug checks if a slug is available (GET /organizations/check-slug?slug=).
func (r *OrganizationsResource) CheckSlug(ctx context.Context, slug string) (*CheckSlugResponse, error) {
	var result CheckSlugResponse
	query := url.Values{}
	query.Set("slug", slug)
	if err := r.base.GetWithQuery(ctx, "/api/v1/organizations/check-slug", query, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GenerateSlugResponse is the response from generating a slug.
type GenerateSlugResponse struct {
	Slug string `json:"slug"`
}

// GenerateSlug generates a slug from a name.
func (r *OrganizationsResource) GenerateSlug(ctx context.Context, name string) (*GenerateSlugResponse, error) {
	var result GenerateSlugResponse
	if err := r.base.Post(ctx, "/api/v1/organizations/generate-slug", map[string]string{"name": name}, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// WebhookTokenResponse is the response for webhook token operations.
type WebhookTokenResponse struct {
	WebhookToken *string `json:"webhook_token,omitempty"`
	WebhookURL   *string `json:"webhook_url,omitempty"`
}

// GetWebhookToken retrieves the webhook token for the authenticated organization.
// id is unused; the backend route is GET /organizations/webhook-token (org from
// the API key), not /organizations/{id}/webhook-token.
func (r *OrganizationsResource) GetWebhookToken(ctx context.Context, id string) (*WebhookTokenResponse, error) {
	_ = id
	var result WebhookTokenResponse
	if err := r.base.Get(ctx, "/api/v1/organizations/webhook-token", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// RegenerateWebhookToken regenerates the webhook token for the authenticated organization.
// id is unused; the backend route is POST /organizations/webhook-token/regenerate.
func (r *OrganizationsResource) RegenerateWebhookToken(ctx context.Context, id string) (*WebhookTokenResponse, error) {
	_ = id
	var result WebhookTokenResponse
	if err := r.base.Post(ctx, "/api/v1/organizations/webhook-token/regenerate", nil, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// ClearWebhookToken always returns an UnsupportedError and makes no request.
//
// Deprecated: the API refuses to clear the webhook token (POST
// /organizations/webhook-token/clear answers 422 every time) because an
// unauthenticated ingestion endpoint is unsafe in a multi-tenant service. Use
// RegenerateWebhookToken to rotate it. id is unused.
func (r *OrganizationsResource) ClearWebhookToken(_ context.Context, _ string) error {
	return &UnsupportedError{
		Operation: "Organizations.ClearWebhookToken",
		Reason:    "the API does not allow clearing the webhook token; rotate it with RegenerateWebhookToken",
	}
}
