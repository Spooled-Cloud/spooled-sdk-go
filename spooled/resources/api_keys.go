package resources

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// APIKeysResource provides access to API key operations.
type APIKeysResource struct {
	base *Base
}

// NewAPIKeysResource creates a new APIKeysResource.
func NewAPIKeysResource(transport *httpx.Transport) *APIKeysResource {
	return &APIKeysResource{base: NewBase(transport)}
}

// APIKey represents an API key.
type APIKey struct {
	ID             string    `json:"id"`
	OrganizationID *string   `json:"organization_id,omitempty"`
	Name           string    `json:"name"`
	KeyPrefix      *string   `json:"key_prefix,omitempty"`
	Queues         []string  `json:"queues,omitempty"`
	RateLimit      *int      `json:"rate_limit,omitempty"`
	IsActive       bool      `json:"is_active"`
	CreatedAt      time.Time `json:"created_at"`
	// LastUsed is coarse: the server records it at most once per key per five
	// minutes, not once per request, so it can trail real usage by that much
	// and stays nil for a key first used moments ago. Do not treat it as a
	// live timestamp or use it to confirm an individual request.
	LastUsed  *time.Time `json:"last_used,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// IsSystem marks a key that Spooled made itself, for the email login. It does
	// not count toward the plan's limit.
	IsSystem bool `json:"is_system,omitempty"`
}

// List retrieves all API keys.
func (r *APIKeysResource) List(ctx context.Context) ([]APIKey, error) {
	var result []APIKey
	if err := r.base.Get(ctx, "/api/v1/api-keys", &result); err != nil {
		return nil, err
	}
	return result, nil
}

// CreateAPIKeyRequest is the request to create an API key.
type CreateAPIKeyRequest struct {
	Name      string     `json:"name"`
	Queues    []string   `json:"queues,omitempty"`
	RateLimit *int       `json:"rate_limit,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreateAPIKeyResponse is the response from creating an API key.
type CreateAPIKeyResponse struct {
	ID        string    `json:"id"`
	Key       string    `json:"key"` // Raw key - only shown once!
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// ExpiresAt is when the key ends, nil for a key that does not. Nil although
	// you asked for an expiry means that the server did not apply it.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// RateLimit is the key's own limit in requests per minute, when the server
	// reports it.
	RateLimit *int `json:"rate_limit,omitempty"`
}

// Create creates a new API key.
func (r *APIKeysResource) Create(ctx context.Context, req *CreateAPIKeyRequest) (*CreateAPIKeyResponse, error) {
	var result CreateAPIKeyResponse
	if err := r.base.Post(ctx, "/api/v1/api-keys", req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Get retrieves a specific API key.
func (r *APIKeysResource) Get(ctx context.Context, id string) (*APIKey, error) {
	var result APIKey
	path, err := idPath("/api/v1/api-keys/%s", "API key id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Get(ctx, path, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateAPIKeyRequest is the request to update an API key. A field that is not set
// keeps its value.
type UpdateAPIKeyRequest struct {
	Name *string `json:"name,omitempty"`
	// Queues limits the key to these queues. An empty list is not sent: it would
	// give the key access to every queue. Set ClearQueues if you want that.
	Queues []string `json:"queues,omitempty"`
	// ClearQueues removes the limit: the key may use every queue. Setting it
	// together with Queues is an error.
	ClearQueues bool  `json:"-"`
	RateLimit   *int  `json:"rate_limit,omitempty"`
	IsActive    *bool `json:"is_active,omitempty"`
}

// MarshalJSON encodes the request, turning ClearQueues into the explicit empty
// list that removes the limit.
func (r UpdateAPIKeyRequest) MarshalJSON() ([]byte, error) {
	type payload UpdateAPIKeyRequest
	if !r.ClearQueues {
		return json.Marshal(payload(r))
	}
	if len(r.Queues) > 0 {
		return nil, errors.New("spooled: UpdateAPIKeyRequest sets both Queues and ClearQueues; set exactly one")
	}
	return json.Marshal(struct {
		payload
		Queues []string `json:"queues"`
	}{payload(r), []string{}})
}

// Update updates an API key.
func (r *APIKeysResource) Update(ctx context.Context, id string, req *UpdateAPIKeyRequest) (*APIKey, error) {
	var result APIKey
	path, err := idPath("/api/v1/api-keys/%s", "API key id", id)
	if err != nil {
		return nil, err
	}
	if err := r.base.Put(ctx, path, req, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// Delete deletes an API key.
func (r *APIKeysResource) Delete(ctx context.Context, id string) error {
	path, err := idPath("/api/v1/api-keys/%s", "API key id", id)
	if err != nil {
		return err
	}
	return r.base.Delete(ctx, path)
}
