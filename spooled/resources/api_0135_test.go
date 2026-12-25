package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// The fields and the paging that API 0.1.135 added, all optional.
func TestAPI0135(t *testing.T) {
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/workers":
			query = r.URL.RawQuery
			w.Header().Set("X-Has-More", "true")
			_, _ = w.Write([]byte(`[{"id":"w1"}]`))
		case "/api/v1/schedules/s1":
			_, _ = w.Write([]byte(`{"id":"s1","last_run_status":"success"}`))
		case "/api/v1/schedules/never":
			_, _ = w.Write([]byte(`{"id":"never","last_run_status":null}`))
		case "/api/v1/jobs":
			_, _ = w.Write([]byte(`[{"id":"j1","updated_at":"2026-12-24T10:00:00Z"}]`))
		}
	}))
	defer server.Close()
	transport := httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key"})
	ctx := context.Background()

	limit, offset := 1, 2
	page, err := NewWorkersResource(transport).ListPage(ctx, &ListWorkersParams{Limit: &limit, Offset: &offset})
	if err != nil || len(page.Workers) != 1 || page.Workers[0].ID != "w1" || !page.HasMore || query != "limit=1&offset=2" {
		t.Errorf("page = %+v, query = %q, err = %v", page, query, err)
	}

	schedules := NewSchedulesResource(transport)
	ran, err := schedules.Get(ctx, "s1")
	if err != nil || ran.LastRunStatus == nil || *ran.LastRunStatus != ScheduleRunStatusSuccess {
		t.Errorf("schedule = %+v, err = %v", ran, err)
	}
	never, err := schedules.Get(ctx, "never")
	if err != nil || never.LastRunStatus != nil {
		t.Errorf("schedule = %+v, err = %v", never, err)
	}

	jobs, err := NewJobsResource(transport).List(ctx, nil)
	if err != nil || len(jobs) != 1 || jobs[0].UpdatedAt.IsZero() {
		t.Errorf("jobs = %+v, err = %v", jobs, err)
	}
}
