package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// replies answers every request with one body and keeps the last request.
type replies struct {
	transport *httpx.Transport
	body      string
	header    http.Header
	target    string
	sent      string
	requests  int
}

func replying(t *testing.T, body string) *replies {
	t.Helper()
	r := &replies{body: body, header: http.Header{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, _ := io.ReadAll(req.Body)
		r.sent, r.target = string(data), req.Method+" "+req.RequestURI
		r.requests++
		for k, v := range r.header {
			w.Header()[k] = v
		}
		_, _ = w.Write([]byte(r.body))
	}))
	t.Cleanup(server.Close)
	r.transport = httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "k", AdminKey: "a"})
	return r
}

var bg = context.Background()

// --- lists with one unusual row ----------------------------------------------

// Metadata and settings may hold any JSON value on the server. One row that is
// not an object made the whole list unreadable.
func TestDecode_FreeFormFieldsThatAreNoObjects(t *testing.T) {
	api := replying(t, `[{"id":"a","name":"first","metadata":[1,2],"total_jobs":3},{"id":"b","name":"second","metadata":{"k":"v"}},{"id":"c","metadata":"text"},{"id":"d","metadata":null}]`)
	workflows, err := NewWorkflowsResource(api.transport).List(bg, nil)
	if err != nil || len(workflows) != 4 {
		t.Fatalf("workflows = %+v, %v; want all four", workflows, err)
	}
	if workflows[0].Name != "first" || workflows[0].TotalJobs != 3 || workflows[0].Metadata != nil || workflows[1].Metadata["k"] != "v" {
		t.Errorf("workflows = %+v", workflows)
	}

	api.body = `{"id":"w","queue_name":"q","metadata":["a"],"max_concurrency":7,"registered_at":"2026-12-24T10:00:00Z"}`
	if w, err := NewWorkersResource(api.transport).Get(bg, "w"); err != nil || w.MaxConcurrency != 7 || w.RegisteredAt.IsZero() {
		t.Errorf("worker = %+v, %v", w, err)
	}
	api.body = `{"id":"c","queue_name":"q","settings":"x","enabled":true,"created_at":"2026-12-24T10:00:00Z"}`
	if q, err := NewQueuesResource(api.transport).Get(bg, "q"); err != nil || !q.Enabled || q.CreatedAt.IsZero() {
		t.Errorf("queue = %+v, %v", q, err)
	}
	api.body = `[{"id":"o1","settings":[],"custom_limits":3,"name":"one"},{"id":"o2","name":"two","settings":{"a":1}}]`
	if orgs, err := NewOrganizationsResource(api.transport).List(bg); err != nil || len(orgs) != 2 || orgs[0].Name != "one" || orgs[1].Settings["a"] == nil {
		t.Errorf("organizations = %+v, %v", orgs, err)
	}

	// Anything else that does not fit is still an error.
	api.body = `{"id":5,"queue_name":"q"}`
	if _, err := NewQueuesResource(api.transport).Get(bg, "q"); err == nil {
		t.Error("a number as an id was accepted")
	}
}

// --- request bodies ----------------------------------------------------------

// An empty list of ids used to leave the field out, and the server then retried up
// to 100 dead-lettered jobs of every queue.
func TestDLQRetry_AnEmptyListIsNotEverything(t *testing.T) {
	api := replying(t, `{"retried_count":0}`)
	dlq := NewJobsResource(api.transport).DLQ()
	for _, tc := range []struct {
		ids  []string
		want string
	}{{[]string{}, `{"job_ids":[]}`}, {nil, `{}`}, {[]string{"a"}, `{"job_ids":["a"]}`}} {
		if _, err := dlq.Retry(bg, &RetryDLQRequest{JobIDs: tc.ids}); err != nil || api.sent != tc.want {
			t.Errorf("JobIDs %#v: body = %s (%v), want %s", tc.ids, api.sent, err, tc.want)
		}
	}
}

func TestRenewLease_WithoutALengthKeepsIt(t *testing.T) {
	api := replying(t, `{"success":true}`)
	lease := "l"
	jobs := NewJobsResource(api.transport)
	for secs, want := range map[int]string{0: `{"worker_id":"w","lease_id":"l"}`, 60: `{"worker_id":"w","lease_duration_secs":60,"lease_id":"l"}`} {
		if _, err := jobs.RenewLease(bg, "j", &RenewLeaseRequest{WorkerID: "w", LeaseID: &lease, LeaseDurationSec: secs}); err != nil || api.sent != want {
			t.Errorf("%d seconds: body = %s (%v), want %s", secs, api.sent, err, want)
		}
	}
}

// scheduleServer has 1200 schedules, newest first: every third one is in queue "a b",
// every second one is active. An older one knows the limit only.
func scheduleServer(t *testing.T, older bool) (*SchedulesResource, *[]string) {
	t.Helper()
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		requests = append(requests, r.URL.RawQuery)
		limit, offset := 100, 0
		if v := q.Get("limit"); v != "" {
			limit, _ = strconv.Atoi(v)
			limit = min(limit, 500)
		}
		if !older {
			offset, _ = strconv.Atoi(q.Get("offset"))
		}
		var page []string
		for i := range 1200 {
			queue, active := "other", i%2 == 0
			if i%3 == 0 {
				queue = "a b"
			}
			if !older && (q.Has("queue_name") && q.Get("queue_name") != queue || q.Has("is_active") && q.Get("is_active") != strconv.FormatBool(active)) {
				continue
			}
			if offset--; offset < 0 && len(page) < limit {
				page = append(page, fmt.Sprintf(`{"id":"s%d","queue_name":%q,"is_active":%v}`, i, queue, active))
			}
		}
		fmt.Fprintf(w, "[%s]", strings.Join(page, ","))
	}))
	t.Cleanup(server.Close)
	return NewSchedulesResource(httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "k"})), &requests
}

// Servers before 0.1.121 ignore the filters and the offset. "Delete every schedule of
// this queue" would delete all of them there, and a loop over the pages never end.
func TestSchedulesList_FiltersAndPagesOnEveryServer(t *testing.T) {
	queue, active := "a b", true
	ptr := func(n int) *int { return &n }
	for name, tc := range map[string]struct {
		params ListSchedulesParams
		newer  string // first, last and number of the schedules
		older  string // the newest 500 are all there is to see
	}{
		"limit":                {ListSchedulesParams{Limit: ptr(10)}, "s0 s9 10", "s0 s9 10"},
		"queue":                {ListSchedulesParams{QueueName: &queue}, "s0 s1197 400", "s0 s498 167"},
		"queue, limit":         {ListSchedulesParams{QueueName: &queue, Limit: ptr(10)}, "s0 s27 10", "s0 s27 10"},
		"active, offset":       {ListSchedulesParams{IsActive: &active, Offset: ptr(20), Limit: ptr(5)}, "s40 s48 5", "s40 s48 5"},
		"offset":               {ListSchedulesParams{Offset: ptr(7), Limit: ptr(3)}, "s7 s9 3", "s7 s9 3"},
		"offset past the 500":  {ListSchedulesParams{Offset: ptr(1000)}, "s1000 s1199 200", ""},
		"offset past the last": {ListSchedulesParams{Offset: ptr(5000)}, "", ""},
	} {
		for _, older := range []bool{false, true} {
			schedules, requests := scheduleServer(t, older)
			want := tc.newer
			if older {
				want = tc.older
			}
			list, err := schedules.List(bg, &tc.params)
			got := ""
			if len(list) > 0 {
				got = fmt.Sprintf("%s %s %d", list[0].ID, list[len(list)-1].ID, len(list))
			}
			if err != nil || got != want {
				t.Errorf("%s, older server %v: %q (%v), want %q; requests: %q", name, older, got, err, want, *requests)
			}
		}
	}
}

// A loop over the pages asks only once whether the server knows offsets.
func TestSchedulesList_AsksOncePerClient(t *testing.T) {
	schedules, requests := scheduleServer(t, false)
	seen, size := 0, 300
	for offset := 0; ; offset += size {
		page, err := schedules.List(bg, &ListSchedulesParams{Limit: &size, Offset: &offset})
		if err != nil {
			t.Fatal(err)
		}
		seen += len(page)
		if len(page) < size {
			break
		}
	}
	if seen != 1200 || len(*requests) != 6 {
		t.Errorf("%d schedules in %d requests, want 1200 in 5 pages and one question: %q", seen, len(*requests), *requests)
	}
}

// --- fields the server cannot apply ------------------------------------------

func TestAdmin_FieldsTheServerIgnoresAreErrors(t *testing.T) {
	api := replying(t, `{"id":"o","name":"Old","api_key":{}}`)
	admin := NewAdminResource(api.transport)
	yes, no, same, plan := true, false, "Old", PlanTierPro

	_, err := admin.UpdateOrganization(bg, "o", &AdminUpdateOrganizationRequest{PlanTier: &plan, IsActive: &no})
	if !errors.Is(err, ErrUnsupported) || api.requests != 0 {
		t.Errorf("suspending = %v after %d requests, want ErrUnsupported and none: the tenant goes on working", err, api.requests)
	}
	if _, err := admin.UpdateOrganization(bg, "o", &AdminUpdateOrganizationRequest{PlanTier: &plan, Name: &same, IsActive: &yes}); err != nil || api.sent != `{"plan_tier":"pro"}` {
		t.Errorf("values the organization has already: %v, body %s", err, api.sent)
	}

}

// A program written for 1.7.0 goes on creating organizations when it gives limits
// the server does not read on creation.
func TestAdminCreateOrganization_WithCustomLimitsCreatesIt(t *testing.T) {
	api := replying(t, `{"organization":{"id":"o1","name":"n"},"api_key":{}}`)

	res, err := NewAdminResource(api.transport).CreateOrganization(bg, &AdminCreateOrganizationRequest{Name: "n", Slug: "s", CustomLimits: map[string]any{"max_queues": 1}})

	if err != nil || res == nil || api.requests != 1 {
		t.Fatalf("result = %+v, error = %v after %d requests; want the organization after one", res, err, api.requests)
	}
}

// A key is shown once. Older servers answer 201 to a key with an expiry or a limit
// of its own and make a permanent, unlimited one: the caller must get the key, and
// see from the answer what it is.
func TestAdminCreateAPIKey_AlwaysReturnsTheKeyThatWasMade(t *testing.T) {
	api := replying(t, `{"id":"key-1","key":"sp_live_x","name":"n","created_at":"2026-12-24T10:00:00Z"}`)
	admin := NewAdminResource(api.transport)
	expires, limit := time.Now().Add(time.Hour), 60
	req := &AdminCreateAPIKeyRequest{Name: "n", ExpiresAt: &expires, RateLimit: &limit}

	key, err := admin.CreateAPIKey(bg, "o", req)
	if err != nil || key == nil || key.Key != "sp_live_x" {
		t.Fatalf("key = %+v, error = %v; want the key and no error", key, err)
	}
	if key.ExpiresAt != nil || key.RateLimit != nil {
		t.Errorf("expiry = %v, limit = %v, want nil: the server applied neither", key.ExpiresAt, key.RateLimit)
	}

	api.body = `{"id":"key-1","key":"sp_live_x","name":"n","expires_at":"2026-12-25T10:00:00Z","rate_limit":60}`
	key, err = admin.CreateAPIKey(bg, "o", req)
	if err != nil || key.ExpiresAt == nil || key.RateLimit == nil || *key.RateLimit != 60 {
		t.Errorf("key = %+v, error = %v; want the expiry and the limit the server applied", key, err)
	}
}

// Programs compare these answers with ==.
func TestResponses_StayComparable(t *testing.T) {
	one, same := CreateAPIKeyResponse{ID: "a"}, CreateAPIKeyResponse{ID: "a"}
	if one != same {
		t.Error("two equal answers differ")
	}

	// A monitor logs when the health has changed.
	api := replying(t, `{"status":"healthy","database":true,"cache":true,"grpc":true,"scheduler":false,"version":"0.1.131"}`)
	health := NewHealthResource(api.transport)
	first, err := health.Get(bg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := health.Get(bg)
	if err != nil || *first != *second {
		t.Errorf("%+v and %+v differ (%v)", first, second, err)
	}
	if first.GRPC == nil || !*first.GRPC || first.Scheduler == nil || *first.Scheduler {
		t.Errorf("grpc = %v, scheduler = %v, want true, false", first.GRPC, first.Scheduler)
	}
	api.body = `{"status":"healthy","database":true,"cache":true}`
	if old, err := health.Get(bg); err != nil || old.GRPC != nil || old.Scheduler != nil || *old == *first {
		t.Errorf("a server that does not report them: %+v (%v)", old, err)
	}
}

// The other changes are saved, so an error would tell a program that nothing was.
func TestUpdate_ANameTheServerKeepsIsSeenInTheAnswer(t *testing.T) {
	api := replying(t, `{"id":"o","name":"Old","queue_name":"old"}`)
	plan, other := PlanTierPro, "other"
	org, err := NewAdminResource(api.transport).UpdateOrganization(bg, "o", &AdminUpdateOrganizationRequest{PlanTier: &plan, Name: &other})
	if err != nil || org.Name != "Old" || api.sent != `{"plan_tier":"pro"}` {
		t.Errorf("renaming = %+v, %v, body %s", org, err, api.sent)
	}
	s, err := NewSchedulesResource(api.transport).Update(bg, "s", &UpdateScheduleRequest{QueueName: &other})
	if err != nil || s.QueueName != "old" {
		t.Errorf("moving a schedule = %+v, %v", s, err)
	}
}

// --- new in this version -----------------------------------------------------

func TestUpdate_ClearFlagsSendTheEmptyValue(t *testing.T) {
	limits := map[string]any{"a": 1}
	for name, tc := range map[string]struct {
		req  any
		want string // "" for an error
	}{
		"queues kept":          {UpdateAPIKeyRequest{Queues: []string{}}, `{}`},
		"queues cleared":       {&UpdateAPIKeyRequest{ClearQueues: true}, `{"queues":[]}`},
		"queues contradictory": {UpdateAPIKeyRequest{ClearQueues: true, Queues: []string{"q"}}, ""},
		"settings kept":        {UpdateOrganizationRequest{Settings: map[string]any{}}, `{}`},
		"settings cleared":     {UpdateOrganizationRequest{ClearSettings: true}, `{"settings":{}}`},
		"settings both":        {UpdateOrganizationRequest{ClearSettings: true, Settings: limits}, ""},
		"limits kept":          {AdminUpdateOrganizationRequest{CustomLimits: map[string]any{}}, `{}`},
		"limits cleared":       {AdminUpdateOrganizationRequest{ClearCustomLimits: true}, `{"custom_limits":null}`},
		"limits both":          {AdminUpdateOrganizationRequest{ClearCustomLimits: true, CustomLimits: limits}, ""},
	} {
		body, err := json.Marshal(tc.req)
		if (err != nil) != (tc.want == "") || err == nil && string(body) != tc.want {
			t.Errorf("%s: %s, %v; want %q", name, body, err, tc.want)
		}
	}
}

func TestDecode_FieldsThatWereDropped(t *testing.T) {
	api := replying(t, "")
	check := func(what string, err error, ok bool) {
		t.Helper()
		if err != nil || !ok {
			t.Errorf("%s: %v", what, err)
		}
	}
	api.body = `{"queue_name":"q","deadletter_jobs":4}`
	stats, err := NewQueuesResource(api.transport).GetStats(bg, "q")
	check("queue stats", err, err == nil && stats.DeadletterJobs == 4)
	api.body = `{"jobs":{"scheduled":5}}`
	dashboard, err := NewDashboardResource(api.transport).Get(bg)
	check("dashboard", err, err == nil && dashboard.Jobs.Scheduled == 5)
	api.body = `{"status":"healthy","database":true,"cache":true,"grpc":true,"scheduler":false}`
	health, err := NewHealthResource(api.transport).Get(bg)
	check("health", err, err == nil && *health.GRPC && !*health.Scheduler)
	api.body = `{"organization_id":"o","organization":{"id":"o","name":"N","plan_tier":"pro"}}`
	me, err := NewAuthResource(api.transport).Me(bg)
	check("me", err, err == nil && me.Organization.Name == "N" && me.Organization.PlanTier == PlanTierPro)
	api.body = `{"id":"k","key":"x","rate_limit":5}`
	key, err := NewAPIKeysResource(api.transport).Create(bg, &CreateAPIKeyRequest{Name: "n"})
	check("created key", err, err == nil && key.RateLimit != nil && *key.RateLimit == 5)
	api.body = `[{"id":"k","is_system":true}]`
	keys, err := NewAPIKeysResource(api.transport).List(bg)
	check("keys", err, err == nil && keys[0].IsSystem)
	api.body = `{"organizations":[{"id":"o","usage":{"jobs_today":1,"active_jobs":2,"queues":3,"workers":4,"api_keys":5}}],"total":1}`
	orgs, err := NewAdminResource(api.transport).ListOrganizations(bg, nil)
	check("admin list", err, err == nil && orgs.Organizations[0].Usage.APIKeys == 5)
	api.body = `{"id":"o","usage_info":{"plan":"pro"},"api_keys_count":2,"total_jobs":9}`
	org, err := NewAdminResource(api.transport).GetOrganization(bg, "o")
	check("admin detail", err, err == nil && org.UsageInfo.Plan == "pro" && *org.APIKeysCount == 2 && *org.TotalJobs == 9)
	api.body = `[{"id":"r","status":"completed","job_status":"deadletter"}]`
	runs, err := NewSchedulesResource(api.transport).History(bg, "s", nil)
	check("schedule history", err, err == nil && *runs[0].JobStatus == JobStatusDeadletter)
	api.body = `{"id":"w","metadata":[1]}`
	workflow, err := NewWorkflowsResource(api.transport).Get(bg, "w")
	check("workflow metadata", err, err == nil && len(workflow.RawMetadata.([]any)) == 1)
	api.body = `[{"id":"d"}]`
	api.header.Set("X-Has-More", "true")
	page, err := NewIngestResource(api.transport).ListDeliveriesPage(bg, nil)
	check("inbound deliveries", err, err == nil && page.HasMore && len(page.Deliveries) == 1)
}

func TestNewMethods_SendWhatTheAPIExpects(t *testing.T) {
	api := replying(t, `{"url":"https://pay.example","status":"code_sent","api_key":"sp_live_x","organization":{"id":"o"}}`)
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		call   func() error
		target string
		body   string
	}{
		{"checkout", func() error {
			_, err := NewBillingResource(api.transport).CreateCheckoutSession(bg, &CreateCheckoutRequest{Plan: PlanTierStarter})
			return err
		}, "POST /api/v1/billing/checkout", `{"plan":"starter"}`},
		{"signup", func() error {
			_, err := NewAuthResource(api.transport).CompleteSignup(bg, &CompleteSignupRequest{SignupToken: "t", Name: "n", Slug: "s"})
			return err
		}, "POST /api/v1/auth/signup/complete", `{"signup_token":"t","name":"n","slug":"s"}`},
		{"start verification", func() error {
			_, err := NewOrganizationsResource(api.transport).StartBillingEmailVerification(bg)
			return err
		}, "POST /api/v1/organizations/billing-email/verification", ``},
		{"verify", func() error {
			_, err := NewOrganizationsResource(api.transport).VerifyBillingEmail(bg, "123456")
			return err
		}, "POST /api/v1/organizations/billing-email/verify", `{"code":"123456"}`},
		{"turnstile", func() error {
			_, err := NewAuthResource(api.transport).StartEmailLogin(bg, &StartEmailLoginRequest{Email: "a@example.com", TurnstileToken: "t"})
			return err
		}, "POST /api/v1/auth/email/start", `{"email":"a@example.com","turnstile_token":"t"}`},
		{"queue stats", func() error {
			_, err := NewJobsResource(api.transport).GetStatsForQueue(bg, "a b")
			return err
		}, "GET /api/v1/jobs/stats?queue_name=a+b", ``},
		{"queue settings", func() error {
			_, err := NewQueuesResource(api.transport).UpdateConfig(bg, "q", &UpdateQueueConfigRequest{Settings: map[string]any{"a": 1}})
			return err
		}, "PUT /api/v1/queues/q/config", `{"settings":{"a":1}}`},
		{"workflow expiry", func() error {
			_, err := NewWorkflowsResource(api.transport).Create(bg, &CreateWorkflowRequest{Name: "n", Jobs: []WorkflowJobDefinition{{Key: "k", QueueName: "q", ExpiresAt: &expires}}})
			return err
		}, "POST /api/v1/workflows", `{"name":"n","jobs":[{"key":"k","queue_name":"q","payload":null,"expires_at":"2027-01-02T03:04:05Z"}]}`},
	} {
		if err := tc.call(); err != nil || api.target != tc.target || api.sent != tc.body {
			t.Errorf("%s: %v\n got %s %s\nwant %s %s", tc.name, err, api.target, api.sent, tc.target, tc.body)
		}
	}
	if _, err := NewJobsResource(api.transport).GetStatsForQueue(bg, ""); err == nil {
		t.Error("GetStatsForQueue without a name counted every queue")
	}
}

func TestRenewLease_NilRequestDoesNotPanic(t *testing.T) {
	api := replying(t, `{"success":true}`)
	if _, err := NewJobsResource(api.transport).RenewLease(bg, "j", nil); err != nil || api.sent != `{"worker_id":""}` {
		t.Errorf("body = %s, %v; want that of an empty request", api.sent, err)
	}
}
