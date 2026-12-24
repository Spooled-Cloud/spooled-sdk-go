package httpx

import (
	"net/http"
	"net/url"
)

// CodeRedirect is the APIError.Code of an answer that points to another address.
const CodeRedirect = "REDIRECT"

// RefuseRedirect is the CheckRedirect of every HTTP client in the SDK: the 3xx
// answer is returned as it is. Following it would turn a POST or DELETE into a
// GET that looks like a success, and hand the admin key or the webhook token to
// whatever host the answer names.
func RefuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// RedirectTarget returns where a 3xx answer points, without the query (it can
// repeat a token), and "" for any other answer.
func RedirectTarget(resp *http.Response) string {
	if resp == nil || resp.StatusCode < 300 || resp.StatusCode > 399 {
		return ""
	}
	location := resp.Header.Get("Location")
	target, err := url.Parse(location)
	if err != nil || location == "" {
		return "another address"
	}
	if resp.Request != nil && resp.Request.URL != nil {
		target = resp.Request.URL.ResolveReference(target)
	}
	target.RawQuery, target.Fragment, target.User = "", "", nil
	return target.String()
}
