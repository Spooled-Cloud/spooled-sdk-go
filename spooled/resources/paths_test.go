package resources

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/spooled-cloud/spooled-sdk-go/internal/httpx"
)

// recorder answers every request with null and keeps its raw target.
func recorder(t *testing.T) (*httpx.Transport, func() []string) {
	t.Helper()
	targets := make(chan string, 1000)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targets <- r.Method + " " + r.RequestURI
		_, _ = w.Write([]byte(`null`))
	}))
	t.Cleanup(server.Close)
	transport := httpx.NewTransport(httpx.Config{BaseURL: server.URL, APIKey: "sp_test_key", AdminKey: "admin"})
	return transport, func() []string {
		var seen []string
		for {
			select {
			case target := <-targets:
				seen = append(seen, target)
			default:
				return seen
			}
		}
	}
}

func allResources(transport *httpx.Transport) []any {
	jobs, workflows := NewJobsResource(transport), NewWorkflowsResource(transport)
	return []any{jobs, jobs.DLQ(), workflows, workflows.Jobs(), NewQueuesResource(transport), NewWorkersResource(transport),
		NewSchedulesResource(transport), NewWebhooksResource(transport), NewOrganizationsResource(transport),
		NewAPIKeysResource(transport), NewBillingResource(transport), NewDashboardResource(transport),
		NewHealthResource(transport), NewMetricsResource(transport), NewAuthResource(transport), NewAdminResource(transport),
		NewIngestResource(transport)}
}

// takesText lists the methods whose string argument is not part of the path.
var takesText = map[string]bool{
	"AuthResource.Logout": true, "AuthResource.CheckEmail": true, "OrganizationsResource.CheckSlug": true,
	"OrganizationsResource.GenerateSlug": true, "OrganizationsResource.Usage": true,
	"OrganizationsResource.GetWebhookToken": true, "OrganizationsResource.RegenerateWebhookToken": true,
	"OrganizationsResource.ClearWebhookToken": true, "JobsResource.UpdateProgress": true,
	"IngestResource.GitHub": true, "IngestResource.Stripe": true, "JobsResource.BatchStatus": true,
	"JobsResource.GetStatsForQueue": true, "OrganizationsResource.VerifyBillingEmail": true,
}

// callWithText calls every method that has a string parameter, that parameter
// set to text, and reports the error of each call. A method added later is
// covered without a change here.
func callWithText(t *testing.T, transport *httpx.Transport, text string, check func(method string, err error)) {
	t.Helper()
	calls := 0
	for _, resource := range allResources(transport) {
		value := reflect.ValueOf(resource)
		for i := 0; i < value.NumMethod(); i++ {
			name := value.Type().Elem().Name() + "." + value.Type().Method(i).Name
			method := value.Method(i)
			if takesText[name] || method.Type().NumIn() < 2 {
				continue
			}
			args, hasText := []reflect.Value{reflect.ValueOf(context.Background())}, false
			for n := 1; n < method.Type().NumIn(); n++ {
				in := method.Type().In(n)
				arg := reflect.Zero(in)
				switch in.Kind() {
				case reflect.String:
					arg, hasText = reflect.ValueOf(text), true
				case reflect.Pointer:
					arg = reflect.New(in.Elem())
				}
				args = append(args, arg)
			}
			if !hasText {
				continue
			}
			calls++
			out := method.Call(args)
			err, _ := out[len(out)-1].Interface().(error)
			check(name, err)
		}
	}
	if calls < 40 {
		t.Fatalf("only %d methods were called", calls)
	}
}

// A crafted id used to change the request: Jobs().Cancel with
// "../queues/orders?delete_jobs=true" asked to delete a queue and its jobs.
func TestPaths_ADangerousIDNeverLeaves(t *testing.T) {
	transport, sent := recorder(t)
	for _, id := range []string{"", ".", "..", "../queues/orders?delete_jobs=true", "a/b", `..\queues\orders`, "a?b", "a#b", "%2e%2e", "a%2Fb", "a\nb", "a\x00b"} {
		callWithText(t, transport, id, func(method string, err error) {
			byName := strings.HasPrefix(method, "QueuesResource.")
			if byName && id != "" && id != "." && id != ".." {
				return // a queue name may hold any character; see the next test
			}
			if method == "IngestResource.Custom" && errors.Is(err, ErrWebhookTokenRequired) {
				return
			}
			var invalid *httpx.ValidationError
			if !errors.As(err, &invalid) || invalid.Code != httpx.CodeInvalidPathParameter {
				t.Errorf("%s(%q) = %v, want a ValidationError", method, id, err)
			}
		})
		for _, target := range sent() {
			if !strings.Contains(target, "/api/v1/queues/") {
				t.Errorf("id %q was sent: %s", id, target)
			}
		}
	}
}

func TestPaths_EveryOtherCharacterStaysOneSegment(t *testing.T) {
	transport, sent := recorder(t)
	callWithText(t, transport, "ä b;c&d=e+f", func(method string, err error) {
		if err != nil && !errors.Is(err, ErrWebhookTokenRequired) && !httpx.IsNotFoundError(err) {
			t.Errorf("%s: %v", method, err)
		}
	})
	const escaped = "%C3%A4%20b%3Bc&d=e+f"
	for _, target := range sent() {
		if !strings.Contains(target, "/"+escaped) {
			t.Errorf("not escaped as one segment: %s", target)
		}
	}

	if _, err := NewQueuesResource(transport).Get(context.Background(), "../jobs/1?x#y%"); err != nil {
		t.Fatalf("a queue name with unusual characters: %v", err)
	}
	if err := NewQueuesResource(transport).Delete(context.Background(), "orders?delete_jobs=true"); err != nil {
		t.Fatalf("a queue name with a question mark: %v", err)
	}
	got := strings.Join(sent(), "\n")
	want := "GET /api/v1/queues/..%2Fjobs%2F1%3Fx%23y%25\nDELETE /api/v1/queues/orders%3Fdelete_jobs=true"
	if got != want {
		t.Errorf("requests:\n%s\nwant:\n%s", got, want)
	}
}

func TestPaths_AnIDThatIsARouteIsNotAJob(t *testing.T) {
	transport, sent := recorder(t)
	if job, err := NewJobsResource(transport).Get(context.Background(), "stats"); err == nil {
		t.Errorf("Get(stats) = %+v, want an error: that route answers with counts", job)
	}
	if org, err := NewOrganizationsResource(transport).Get(context.Background(), "webhook-token"); err == nil {
		t.Errorf("Get(webhook-token) = %+v, want an error", org)
	}
	if targets := sent(); len(targets) != 0 {
		t.Errorf("requests: %v", targets)
	}
}

func TestAdmin_QueryParametersAreSent(t *testing.T) {
	transport, sent := recorder(t)
	admin := NewAdminResource(transport)
	search, plan, limit, offset := "a&b c", PlanTierPro, 5, 10
	if _, err := admin.ListOrganizations(context.Background(), &ListOrganizationsParams{Search: &search, PlanTier: &plan, Limit: &limit, Offset: &offset}); err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteOrganization(context.Background(), "org-1", true); err != nil {
		t.Fatal(err)
	}
	if err := admin.DeleteOrganization(context.Background(), "org-1", false); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"GET /api/v1/admin/organizations?limit=5&offset=10&plan_tier=pro&search=a%26b+c",
		"DELETE /api/v1/admin/organizations/org-1?hard_delete=true",
		"DELETE /api/v1/admin/organizations/org-1",
	}
	if got := sent(); !reflect.DeepEqual(got, want) {
		t.Errorf("requests = %q\nwant       %q", got, want)
	}
}
