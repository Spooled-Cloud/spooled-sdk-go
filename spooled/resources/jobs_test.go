package resources

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

func strPtr(s string) *string { return &s }

func intPtr(i int) *int { return &i }

func TestJob_UnmarshalAttemptFromListJSON(t *testing.T) {
	body := `{
		"id":"job_1","queue_name":"emails","status":"pending","priority":0,
		"attempt":2,"max_retries":5,"job_type":"send_email","created_at":"2024-01-01T00:00:00Z"
	}`
	var job Job
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if job.RetryCount != 2 {
		t.Errorf("RetryCount = %d, want 2 (from attempt)", job.RetryCount)
	}
	if job.MaxRetries != 5 {
		t.Errorf("MaxRetries = %d, want 5", job.MaxRetries)
	}
	if job.JobType != "send_email" {
		t.Errorf("JobType = %q, want send_email", job.JobType)
	}
}

func TestJob_UnmarshalJobTypeFromPayloadOnGet(t *testing.T) {
	body := `{
		"id":"job_1","organization_id":"org_1","queue_name":"emails","status":"pending",
		"payload":{"job_type":"send_email","to":"a@b.c"},"retry_count":1,"max_retries":3,
		"priority":0,"timeout_seconds":300,
		"created_at":"2024-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z"
	}`
	var job Job
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if job.JobType != "send_email" {
		t.Errorf("JobType = %q, want send_email (from payload)", job.JobType)
	}
}

func TestJob_UnmarshalRetryCountFromDetailJSON(t *testing.T) {
	body := `{
		"id":"job_1","organization_id":"org_1","queue_name":"emails","status":"pending",
		"payload":{},"retry_count":1,"max_retries":3,"priority":0,"timeout_seconds":300,
		"created_at":"2024-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z"
	}`
	var job Job
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if job.RetryCount != 1 {
		t.Errorf("RetryCount = %d, want 1 (from retry_count)", job.RetryCount)
	}
}

func TestJob_UnmarshalNonObjectPayloadAndResult(t *testing.T) {
	body := `{
		"id":"job_1","organization_id":"org_1","queue_name":"emails","status":"completed",
		"payload":["a","b"],"result":"ok","retry_count":0,"max_retries":3,"priority":0,
		"timeout_seconds":300,"tags":["urgent"],
		"created_at":"2024-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z"
	}`
	var job Job
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	payload, ok := job.Payload.([]any)
	if !ok || len(payload) != 2 {
		t.Errorf("Payload = %#v, want [a b]", job.Payload)
	}
	if job.Result != "ok" {
		t.Errorf("Result = %#v, want ok", job.Result)
	}
	tags, ok := job.Tags.([]any)
	if !ok || len(tags) != 1 {
		t.Errorf("Tags = %#v, want [urgent]", job.Tags)
	}
}

func TestClaimedJob_UnmarshalNonObjectPayload(t *testing.T) {
	body := `{"id":"job_1","queue_name":"emails","payload":["item"],"retry_count":0,"max_retries":3,"timeout_seconds":30}`
	var job ClaimedJob
	if err := json.Unmarshal([]byte(body), &job); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	payload, ok := job.Payload.([]any)
	if !ok || len(payload) != 1 {
		t.Errorf("Payload = %#v, want [item]", job.Payload)
	}
}

func TestBatchJobStatus_UnmarshalRetryCountFromStatusJSON(t *testing.T) {
	body := `{
		"id":"job_1","status":"failed","queue_name":"emails",
		"retry_count":3,"created_at":"2024-01-01T00:00:00Z",
		"completed_at":"2024-01-01T00:01:00Z"
	}`
	var got BatchJobStatus
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if got.ID != "job_1" {
		t.Errorf("ID = %q, want job_1", got.ID)
	}
	if got.QueueName != "emails" {
		t.Errorf("QueueName = %q, want emails", got.QueueName)
	}
	if got.RetryCount != 3 {
		t.Errorf("RetryCount = %d, want 3 (from retry_count)", got.RetryCount)
	}
	if got.CompletedAt == nil {
		t.Fatal("CompletedAt is nil")
	}
}

func TestClaimedJob_UnmarshalLeaseID(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantLeaseID *string
	}{
		{
			name: "lease_id present",
			body: `{"id":"job-1","queue_name":"emails","payload":{"to":"a@b.c"},` +
				`"retry_count":0,"max_retries":3,"timeout_seconds":30,` +
				`"lease_expires_at":"2026-07-11T00:00:30Z","lease_id":"lease-abc123"}`,
			wantLeaseID: strPtr("lease-abc123"),
		},
		{
			name: "lease_id absent (legacy backend)",
			body: `{"id":"job-2","queue_name":"emails","payload":{},` +
				`"retry_count":0,"max_retries":3,"timeout_seconds":30}`,
			wantLeaseID: nil,
		},
		{
			name: "lease_id null",
			body: `{"id":"job-3","queue_name":"emails","payload":{},` +
				`"retry_count":0,"max_retries":3,"timeout_seconds":30,"lease_id":null}`,
			wantLeaseID: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var job ClaimedJob
			if err := json.Unmarshal([]byte(tt.body), &job); err != nil {
				t.Fatalf("Unmarshal failed: %v", err)
			}
			switch {
			case tt.wantLeaseID == nil && job.LeaseID != nil:
				t.Errorf("LeaseID = %q, want nil", *job.LeaseID)
			case tt.wantLeaseID != nil && job.LeaseID == nil:
				t.Errorf("LeaseID = nil, want %q", *tt.wantLeaseID)
			case tt.wantLeaseID != nil && *job.LeaseID != *tt.wantLeaseID:
				t.Errorf("LeaseID = %q, want %q", *job.LeaseID, *tt.wantLeaseID)
			}
		})
	}
}

func TestJobRequests_MarshalLeaseID(t *testing.T) {
	tests := []struct {
		name        string
		req         any
		wantLeaseID string // "" means the lease_id key must be omitted
	}{
		{
			name: "complete with lease_id",
			req: &CompleteJobRequest{
				WorkerID: "w-1",
				Result:   map[string]any{"ok": true},
				LeaseID:  strPtr("lease-abc123"),
			},
			wantLeaseID: "lease-abc123",
		},
		{
			name:        "complete without lease_id (legacy)",
			req:         &CompleteJobRequest{WorkerID: "w-1"},
			wantLeaseID: "",
		},
		{
			name: "fail with lease_id",
			req: &FailJobRequest{
				WorkerID: "w-1",
				Error:    "boom",
				LeaseID:  strPtr("lease-abc123"),
			},
			wantLeaseID: "lease-abc123",
		},
		{
			name:        "fail without lease_id (legacy)",
			req:         &FailJobRequest{WorkerID: "w-1", Error: "boom"},
			wantLeaseID: "",
		},
		{
			name: "heartbeat with lease_id",
			req: &HeartbeatRequest{
				WorkerID:         "w-1",
				LeaseDurationSec: intPtr(30),
				LeaseID:          strPtr("lease-abc123"),
			},
			wantLeaseID: "lease-abc123",
		},
		{
			name:        "heartbeat without lease_id (legacy)",
			req:         &HeartbeatRequest{WorkerID: "w-1"},
			wantLeaseID: "",
		},
		{
			name: "renew lease with lease_id",
			req: &RenewLeaseRequest{
				WorkerID:         "w-1",
				LeaseDurationSec: 30,
				LeaseID:          strPtr("lease-abc123"),
			},
			wantLeaseID: "lease-abc123",
		},
		{
			name:        "renew lease without lease_id (legacy)",
			req:         &RenewLeaseRequest{WorkerID: "w-1", LeaseDurationSec: 30},
			wantLeaseID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.req)
			if err != nil {
				t.Fatalf("Marshal failed: %v", err)
			}

			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatalf("re-Unmarshal failed: %v", err)
			}

			got, present := decoded["lease_id"]
			if tt.wantLeaseID == "" {
				if present {
					t.Errorf("lease_id should be omitted, got %v in %s", got, data)
				}
				return
			}
			if !present {
				t.Fatalf("lease_id missing from %s", data)
			}
			if got != tt.wantLeaseID {
				t.Errorf("lease_id = %v, want %q", got, tt.wantLeaseID)
			}
			// The wire key must be snake_case lease_id, never leaseId.
			if strings.Contains(string(data), "leaseId") {
				t.Errorf("payload contains camelCase leaseId: %s", data)
			}
		})
	}
}

func TestFailWithResponse_DecodesRetryDisposition(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		wantWillRetry *bool
	}{
		{name: "present true", body: `{"success":true,"will_retry":true}`, wantWillRetry: boolPtr(true)},
		{name: "present false", body: `{"success":true,"will_retry":false}`, wantWillRetry: boolPtr(false)},
		{name: "omitted", body: `{"success":true}`, wantWillRetry: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			jobs := NewJobsResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"}))
			response, err := jobs.FailWithResponse(context.Background(), "job-1", &FailJobRequest{
				WorkerID: "worker-1",
				Error:    "boom",
			})
			if err != nil {
				t.Fatalf("FailWithResponse failed: %v", err)
			}
			switch {
			case tt.wantWillRetry == nil && response.WillRetry != nil:
				t.Fatalf("WillRetry = %v, want nil", *response.WillRetry)
			case tt.wantWillRetry != nil && response.WillRetry == nil:
				t.Fatalf("WillRetry = nil, want %v", *tt.wantWillRetry)
			case tt.wantWillRetry != nil && *response.WillRetry != *tt.wantWillRetry:
				t.Fatalf("WillRetry = %v, want %v", *response.WillRetry, *tt.wantWillRetry)
			}
		})
	}
}

func boolPtr(value bool) *bool { return &value }

func TestRenewLease_ForwardsLeaseIDToHeartbeat(t *testing.T) {
	// RenewLease is implemented over the heartbeat endpoint; the fencing token
	// must survive the internal RenewLeaseRequest -> HeartbeatRequest mapping.
	var gotPath string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("invalid request body %s: %v", data, err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	jobs := NewJobsResource(httpx.NewTransport(httpx.Config{
		BaseURL: server.URL,
		APIKey:  "sp_test_key",
	}))

	_, err := jobs.RenewLease(context.Background(), "job-1", &RenewLeaseRequest{
		WorkerID:         "w-1",
		LeaseDurationSec: 30,
		LeaseID:          strPtr("lease-abc123"),
	})
	if err != nil {
		t.Fatalf("RenewLease failed: %v", err)
	}

	if gotPath != "/api/v1/jobs/job-1/heartbeat" {
		t.Errorf("path = %q, want /api/v1/jobs/job-1/heartbeat", gotPath)
	}
	if got := gotBody["lease_id"]; got != "lease-abc123" {
		t.Errorf("lease_id = %v, want %q", got, "lease-abc123")
	}
}

// The API rejects a DLQ purge whose body lacks "confirm": true, so Purge must
// always send it — including for a nil request — without mutating the caller's
// struct.
func TestDLQPurge_AlwaysSendsConfirm(t *testing.T) {
	var gotPath string
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("invalid request body %s: %v", data, err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"purged_count":3}`))
	}))
	defer server.Close()

	jobs := NewJobsResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"}))

	req := &PurgeDLQRequest{QueueName: strPtr("emails"), Limit: intPtr(10)}
	res, err := jobs.DLQ().Purge(context.Background(), req)
	if err != nil {
		t.Fatalf("Purge failed: %v", err)
	}
	if res.PurgedCount != 3 {
		t.Errorf("PurgedCount = %d, want 3", res.PurgedCount)
	}
	if gotPath != "/api/v1/jobs/dlq/purge" {
		t.Errorf("path = %s", gotPath)
	}
	if bodies[0]["confirm"] != true || bodies[0]["queue_name"] != "emails" || bodies[0]["limit"] != float64(10) {
		t.Errorf("body = %v, want confirm=true, queue_name=emails, limit=10", bodies[0])
	}
	if req.Confirm {
		t.Error("Purge mutated the caller's request")
	}

	if _, err := jobs.DLQ().Purge(context.Background(), nil); err != nil {
		t.Fatalf("Purge(nil) failed: %v", err)
	}
	if bodies[1]["confirm"] != true {
		t.Errorf("nil request body = %v, want confirm=true", bodies[1])
	}
}

// The completion callback is unsigned unless the create body carries
// completion_webhook_secret. An unset secret must stay off the wire.
func TestCreate_SendsCompletionWebhookSecret(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/jobs" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("invalid body %s: %v", data, err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"job_1","created":true}`))
	}))
	defer server.Close()

	jobs := NewJobsResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"}))
	webhook := "https://example.com/hooks/done"
	secret := "whsec_test"
	if _, err := jobs.Create(context.Background(), &CreateJobRequest{
		QueueName:               "emails",
		Payload:                 map[string]any{"n": 1},
		CompletionWebhook:       &webhook,
		CompletionWebhookSecret: &secret,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if bodies[0]["completion_webhook"] != webhook || bodies[0]["completion_webhook_secret"] != secret {
		t.Fatalf("body = %v, want webhook and secret", bodies[0])
	}

	if _, err := jobs.Create(context.Background(), &CreateJobRequest{
		QueueName: "emails",
		Payload:   map[string]any{},
	}); err != nil {
		t.Fatalf("Create without secret: %v", err)
	}
	if _, ok := bodies[1]["completion_webhook_secret"]; ok {
		t.Fatalf("unset secret was sent: %v", bodies[1])
	}
}

// A partial DLQ retry is HTTP 200. skipped_jobs are the ids left dead-lettered,
// and limit is what stops the call from always using the server default of 100.
func TestDLQRetry_SendsLimitAndReadsSkippedJobs(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/jobs/dlq/retry" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("invalid body %s: %v", data, err)
		}
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"retried_count":4,"retried_jobs":["a","b","c","d"],"skipped_jobs":["e","f"]}`))
	}))
	defer server.Close()

	jobs := NewJobsResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"}))
	limit := 4
	res, err := jobs.DLQ().Retry(context.Background(), &RetryDLQRequest{
		QueueName: strPtr("emails"),
		JobIDs:    []string{"a", "b", "c", "d", "e", "f"},
		Limit:     &limit,
	})
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if bodies[0]["limit"] != float64(4) || bodies[0]["queue_name"] != "emails" {
		t.Fatalf("body = %v, want limit=4 and queue_name=emails", bodies[0])
	}
	if res.RetriedCount != 4 || len(res.RetriedJobs) != 4 || res.RetriedJobs[0] != "a" {
		t.Fatalf("retried = %d %v", res.RetriedCount, res.RetriedJobs)
	}
	if len(res.SkippedJobs) != 2 || res.SkippedJobs[0] != "e" || res.SkippedJobs[1] != "f" {
		t.Fatalf("SkippedJobs = %v, want [e f]", res.SkippedJobs)
	}

	if _, err := jobs.DLQ().Retry(context.Background(), &RetryDLQRequest{}); err != nil {
		t.Fatalf("Retry without limit: %v", err)
	}
	if _, ok := bodies[1]["limit"]; ok {
		t.Fatalf("unset limit was sent: %v", bodies[1])
	}
}

func TestJobsRelease(t *testing.T) {
	var path string
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	jobs := NewJobsResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"}))
	lease := "l"
	if err := jobs.Release(context.Background(), "j1", &ReleaseJobRequest{WorkerID: "w", LeaseID: &lease}); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if path != "POST /api/v1/jobs/j1/release" || body["worker_id"] != "w" || body["lease_id"] != "l" {
		t.Errorf("sent %s %v", path, body)
	}
	if err := jobs.Release(context.Background(), "..", &ReleaseJobRequest{WorkerID: "w"}); err == nil {
		t.Error("an unsafe job id was accepted")
	}
}
