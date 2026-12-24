package httpx

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
)

// CodeInvalidPathParameter is the APIError.Code of the ValidationError for an id
// or a name that cannot be sent in a URL path.
const CodeInvalidPathParameter = "INVALID_PATH_PARAMETER"

// IDSegment returns an id as one segment of a URL path. It refuses, before any
// request is sent, what no id of the API contains and what could make the path
// name another resource: an id such as "../queues/orders?delete_jobs=true" used
// to reach the queue instead of a job. what names the parameter in the error.
func IDSegment(what, id string) (string, error) {
	if i := strings.IndexFunc(id, func(r rune) bool {
		return strings.ContainsRune(`/\?#%`, r) || unicode.IsControl(r)
	}); i >= 0 {
		return "", invalidPathParameter(what, id, `it may not contain "/", "\", "?", "#", "%" or a control character`)
	}
	return NameSegment(what, id)
}

// NameSegment returns a name the user chose (a queue name) as one segment of a
// URL path. A name may hold any character, so everything is escaped; only an
// empty name, "." and ".." are refused, because no escaping keeps them a segment.
func NameSegment(what, name string) (string, error) {
	switch name {
	case "":
		return "", invalidPathParameter(what, name, "it is empty")
	case ".", "..":
		return "", invalidPathParameter(what, name, "it would name another path")
	}
	return url.PathEscape(name), nil
}

func invalidPathParameter(what, value, why string) error {
	return &ValidationError{APIError: &APIError{
		Code:    CodeInvalidPathParameter,
		Message: fmt.Sprintf("invalid %s %q: %s", what, value, why),
	}}
}
