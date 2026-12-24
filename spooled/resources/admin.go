package resources

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// AdminResource provides access to admin operations.
// All operations require the X-Admin-Key header.
type AdminResource struct {
	base *Base
}

// NewAdminResource creates a new AdminResource.
func NewAdminResource(transport *httpx.Transport) *AdminResource {
	return &AdminResource{base: NewBase(transport)}
}

// AdminPlanCount is one plan's organization count from GET /admin/stats.
type AdminPlanCount struct {
	Plan  string `json:"plan"`
	Count int    `json:"count"`
}

// AdminOrgStats is organization counts from GET /admin/stats.
type AdminOrgStats struct {
	Total           int              `json:"total"`
	ByPlan          []AdminPlanCount `json:"by_plan"`
	CreatedToday    int              `json:"created_today"`
	CreatedThisWeek int              `json:"created_this_week"`
}

// AdminJobStats is job counts from GET /admin/stats.
type AdminJobStats struct {
	TotalActive  int `json:"total_active"`
	Pending      int `json:"pending"`
	Processing   int `json:"processing"`
	Completed24h int `json:"completed_24h"`
	Failed24h    int `json:"failed_24h"`
}

// AdminWorkerStats is worker counts from GET /admin/stats.
type AdminWorkerStats struct {
	Total    int `json:"total"`
	Healthy  int `json:"healthy"`
	Degraded int `json:"degraded"`
}

// AdminSystemStats is process info from GET /admin/stats.
type AdminSystemStats struct {
	APIVersion    string `json:"api_version"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

// AdminStats is GET /admin/stats — nested org/job/worker/system counts, not flat totals.
type AdminStats struct {
	Organizations AdminOrgStats    `json:"organizations"`
	Jobs          AdminJobStats    `json:"jobs"`
	Workers       AdminWorkerStats `json:"workers"`
	System        AdminSystemStats `json:"system"`
}

// GetStats retrieves platform-wide statistics.
func (r *AdminResource) GetStats(ctx context.Context) (*AdminStats, error) {
	var result AdminStats
	if err := r.base.AdminGet(ctx, "/api/v1/admin/stats", &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// PlanInfo contains information about a subscription plan.
type PlanInfo struct {
	Tier        PlanTier   `json:"tier"`
	DisplayName string     `json:"display_name"`
	Description string     `json:"description"`
	Limits      PlanLimits `json:"limits"`
	Price       *PlanPrice `json:"price,omitempty"`
}

// PlanPrice represents pricing information for a plan.
type PlanPrice struct {
	MonthlyUSD int    `json:"monthly_usd"`
	YearlyUSD  int    `json:"yearly_usd"`
	Currency   string `json:"currency"`
}

// GetPlans retrieves all available subscription plans.
//
// GET /admin/plans returns a flat PlanLimits array (tier, display_name, and
// the limit fields on the same object). It is not wrapped as {limits, price}.
func (r *AdminResource) GetPlans(ctx context.Context) ([]PlanLimits, error) {
	var result []PlanLimits
	if err := r.base.AdminGet(ctx, "/api/v1/admin/plans", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// ListOrganizationsParams are parameters for admin listing organizations.
type ListOrganizationsParams struct {
	PlanTier *PlanTier `json:"plan_tier,omitempty"`
	Search   *string   `json:"search,omitempty"`
	Limit    *int      `json:"limit,omitempty"`
	Offset   *int      `json:"offset,omitempty"`
}

// AdminOrganizationList is the paginated response for admin list organizations.
type AdminOrganizationList struct {
	Organizations []Organization `json:"organizations"`
	Total         int            `json:"total"`
	Limit         int            `json:"limit"`
	Offset        int            `json:"offset"`
}

// ListOrganizations retrieves all organizations (admin only).
func (r *AdminResource) ListOrganizations(ctx context.Context, params *ListOrganizationsParams) (*AdminOrganizationList, error) {
	query := url.Values{}
	if params != nil {
		if params.PlanTier != nil {
			query.Set("plan_tier", string(*params.PlanTier))
		}
		if params.Search != nil {
			query.Set("search", *params.Search)
		}
		AddPaginationParams(query, params.Limit, params.Offset)
	}

	var result AdminOrganizationList
	if err := r.base.adminGetWithQuery(ctx, "/api/v1/admin/organizations", query, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// CreateOrganizationRequest is the admin request to create an organization.
type AdminCreateOrganizationRequest struct {
	Name         string    `json:"name"`
	Slug         string    `json:"slug"`
	PlanTier     *PlanTier `json:"plan_tier,omitempty"`
	BillingEmail *string   `json:"billing_email,omitempty"`
	// CustomLimits is sent, but the API does not read it on creation: the new
	// organization has the limits of its plan. Set limits with UpdateOrganization.
	//
	// Deprecated: has no effect. Use UpdateOrganization.
	CustomLimits map[string]any `json:"custom_limits,omitempty"`
}

// CreateOrganization creates an organization (admin only).
func (r *AdminResource) CreateOrganization(ctx context.Context, req *AdminCreateOrganizationRequest) (*CreateOrganizationResponse, error) {
	var result CreateOrganizationResponse
	if err := r.base.AdminPost(ctx, "/api/v1/admin/organizations", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetOrganization retrieves a specific organization (admin only).
func (r *AdminResource) GetOrganization(ctx context.Context, id string) (*Organization, error) {
	var result Organization
	path, err := idPath("/api/v1/admin/organizations/%s", "organization id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.AdminGet(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateOrganizationRequest is the admin request to update an organization.
type AdminUpdateOrganizationRequest struct {
	// Name cannot be changed by the admin API. UpdateOrganization saves the other
	// changes; the organization it returns has the old name.
	//
	// Deprecated: has no effect. The organization itself changes its name with
	// Organizations().Update.
	Name         *string   `json:"-"`
	PlanTier     *PlanTier `json:"plan_tier,omitempty"`
	BillingEmail *string   `json:"billing_email,omitempty"`
	// CustomLimits replaces the limits that differ from the plan. An empty map is
	// not sent; set ClearCustomLimits to go back to the limits of the plan.
	CustomLimits      map[string]any `json:"custom_limits,omitempty"`
	ClearCustomLimits bool           `json:"-"`
	// IsActive: the API cannot suspend an organization. UpdateOrganization refuses
	// false with an UnsupportedError, because the tenant would go on working.
	//
	// Deprecated: has no effect.
	IsActive *bool `json:"-"`
}

// MarshalJSON encodes the request, turning ClearCustomLimits into the explicit
// null that resets the limits.
func (r AdminUpdateOrganizationRequest) MarshalJSON() ([]byte, error) {
	type payload AdminUpdateOrganizationRequest
	if !r.ClearCustomLimits {
		return json.Marshal(payload(r))
	}
	if len(r.CustomLimits) > 0 {
		return nil, errors.New("spooled: AdminUpdateOrganizationRequest sets both CustomLimits and ClearCustomLimits; set exactly one")
	}
	return json.Marshal(struct {
		payload
		CustomLimits *struct{} `json:"custom_limits"`
	}{payload: payload(r)})
}

// UpdateOrganization updates an organization (admin only).
func (r *AdminResource) UpdateOrganization(ctx context.Context, id string, req *AdminUpdateOrganizationRequest) (*Organization, error) {
	var result Organization
	path, err := idPath("/api/v1/admin/organizations/%s", "organization id", id)
	if err != nil {
		return nil, err
	}
	if req != nil && req.IsActive != nil && !*req.IsActive {
		return nil, &UnsupportedError{
			Operation: "Admin.UpdateOrganization with IsActive false",
			Reason:    "the API cannot suspend an organization, nothing was changed; revoke its API keys or delete it",
		}
	}
	if err := r.base.AdminPatch(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// DeleteOrganization deletes an organization (admin only).
func (r *AdminResource) DeleteOrganization(ctx context.Context, id string, hard bool) error {
	path, err := idPath("/api/v1/admin/organizations/%s", "organization id", id)
	if err != nil {
		return err
	}
	req := &httpx.Request{Method: http.MethodDelete, Path: path, UseAdminKey: true}
	if hard {
		req.Query = map[string]string{"hard_delete": "true"}
	}
	_, err = r.base.transport.Do(ctx, req)
	return err
}

// ResetUsage resets usage counters for an organization.
func (r *AdminResource) ResetUsage(ctx context.Context, orgID string) error {
	path, err := idPath("/api/v1/admin/organizations/%s/reset-usage", "organization id", orgID)
	if err != nil {
		return err
	}
	return r.base.AdminPost(ctx, path, nil, nil)
}

// CreateAPIKeyRequest is the admin request to create an API key for an org.
//
// Older servers ignore RateLimit and ExpiresAt; see CreateAPIKey.
type AdminCreateAPIKeyRequest struct {
	Name      string     `json:"name"`
	Queues    []string   `json:"queues,omitempty"`
	RateLimit *int       `json:"rate_limit,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateAPIKey creates an API key for an organization (admin only).
//
// Older servers ignore ExpiresAt and RateLimit and make a permanent key without a
// limit of its own. That is no error, because the key exists and is shown only
// this once. Compare the answer with what you asked for: a field that is nil there
// was not applied. The organization can revoke the key with APIKeys().Delete.
func (r *AdminResource) CreateAPIKey(ctx context.Context, orgID string, req *AdminCreateAPIKeyRequest) (*CreateAPIKeyResponse, error) {
	var result CreateAPIKeyResponse
	path, err := idPath("/api/v1/admin/organizations/%s/api-keys", "organization id", orgID)
	if err != nil {
		return nil, err
	}
	if err := r.base.AdminPost(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}
