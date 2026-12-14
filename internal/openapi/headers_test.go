package openapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A RETRY-AFTER IS DESCRIBED ON THE REFUSALS A ROUTE NAMES, AND ONLY THERE (#1244): a whole number of
// seconds from one, and an answer carrying one anywhere else, or one that is not that, is refused.
func TestARetryAfterIsDescribedOnlyWhereARouteNamesIt(t *testing.T) {
	t.Parallel()

	doc, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
		Routes: []Route{{Method: "POST", Pattern: "/x", OperationID: "postX", Summary: "x", Response: sampleAnswer{},
			Refusals: []int{http.StatusConflict, http.StatusTooManyRequests}, RetryAfter: []int{http.StatusTooManyRequests}}}})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	header := func(v ...string) http.Header {
		h := http.Header{}
		for _, s := range v {
			h.Add("Retry-After", s)
		}

		return h
	}

	for name, c := range map[string]struct {
		status int
		header http.Header
		ok     bool
	}{
		"described, whole seconds":   {http.StatusTooManyRequests, header("2"), true},
		"described, not sent":        {http.StatusTooManyRequests, header(), true},
		"not sent where undescribed": {http.StatusConflict, header(), true},
		"sent where undescribed":     {http.StatusConflict, header("2"), false},
		"sent on the success":        {http.StatusOK, header("2"), false},
		"zero":                       {http.StatusTooManyRequests, header("0"), false},
		"a date":                     {http.StatusTooManyRequests, header("Wed, 21 Oct 2026 07:28:00 GMT"), false},
		"a fraction":                 {http.StatusTooManyRequests, header("1.5"), false},
		"a leading zero":             {http.StatusTooManyRequests, header("02"), false},
		"twice":                      {http.StatusTooManyRequests, header("2", "3"), false},
		"lower case, undescribed":    {http.StatusConflict, http.Header{"retry-after": {"2"}}, false},
		"twice, in two casings":      {http.StatusTooManyRequests, http.Header{"Retry-After": {"2"}, "retry-after": {"3"}}, false},
	} {
		err := ValidateHeaders(doc, "POST", "/x", c.status, c.header)
		if (err == nil) != c.ok {
			t.Errorf("%s: ValidateHeaders = %v, want ok %t", name, err, c.ok)
		}
	}

	if strings.Count(string(doc), `"Retry-After"`) != 1 {
		t.Errorf("the document names Retry-After %d times, want once:\n%s", strings.Count(string(doc), `"Retry-After"`),
			doc)
	}
	// WHAT A CLIENT GENERATED FROM IT IS TOLD: an integer of at least one.
	var d map[string]any
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatalf("the document is not JSON: %v", err)
	}
	schema, ok := dig(d, "paths", "/x", "post", "responses", "429", "headers", "Retry-After", "schema").(map[string]any)
	if !ok || schema["type"] != "integer" || schema["minimum"] != float64(1) {
		t.Errorf("the header's schema is %v, want an integer from 1", schema)
	}

	// A RETRY-AFTER ON A STATUS THE ROUTE DOES NOT REFUSE WITH IS A ROUTE WRITTEN WRONG: one it never answers,
	// and one only the edge answers, whose answer the route does not write.
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		if _, err := Generate(Document{Title: "t", Version: "1", Error: sampleError{}, SessionCookie: "s",
			Routes: []Route{{Method: "POST", Pattern: "/x", OperationID: "postX", Summary: "x", Response: sampleAnswer{},
				Refusals: []int{http.StatusConflict}, RetryAfter: []int{status}}}}); err == nil ||
			!strings.Contains(err.Error(), "not one of its refusals") {
			t.Errorf("a Retry-After on %d, which the route does not refuse with, was written: %v", status, err)
		}
	}
}
