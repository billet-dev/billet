package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A PERSON'S REQUESTS ARE PRINTED WITH EVERY WORD THEY OR THE CONTROL PLANE WROTE QUOTED OR PLAIN
// (#1588): a note and a detail always quoted, never a raw escape.
func TestGoldenRequestsArePrintedSafely(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	if err := printGoldenRequests(&out, []apiwire.GoldenRequest{
		{ID: "0123456789abcdef0123456789abcdef", Repository: "acme/web", State: "refused",
			RequestedAt: "2026-12-07T09:00:00Z", Note: "please\x1b[2J", Detail: "build it from the monorepo's"},
		{ID: "abcdef0123456789abcdef0123456789", Repository: "acme/api", State: "building",
			RequestedAt: "2026-12-07T10:00:00Z", Golden: "fedcba9876543210fedcba9876543210"},
	}); err != nil {
		t.Fatal(err)
	}

	got := out.String()

	for _, want := range []string{"acme/web", "refused", `"please\x1b[2J"`, `"build it from the monorepo's"`,
		"fedcba9876543210fedcba9876543210", "building"} {
		if !strings.Contains(got, want) {
			t.Errorf("the listing does not say %q:\n%s", want, got)
		}
	}

	if strings.ContainsRune(got, '\x1b') {
		t.Fatalf("the listing printed a raw escape: %q", got)
	}

	out.Reset()

	if err := printGoldenRequests(&out, nil); err != nil || !strings.Contains(out.String(), "No golden requests") {
		t.Fatalf("an empty listing: %q, %v", out.String(), err)
	}
}

// A SHOW SAYS ITS REPOSITORY'S REQUEST, OR HOW TO ASK.
func TestAShowSaysHowToAskForAGolden(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		r    apiwire.RepositoryGoldenRequest
		want []string
		not  string
	}{
		{apiwire.RepositoryGoldenRequest{Requestable: true}, []string{"none asked for acme/web",
			"billet ws golden request acme/web"}, ""},
		{apiwire.RepositoryGoldenRequest{ID: "0123456789abcdef0123456789abcdef", State: "requested",
			RequestedAt: "2026-12-07T09:00:00Z"}, []string{"request 0123456789abcdef0123456789abcdef",
			"requested since 2026-12-07T09:00:00Z"}, "ask again"},
		{apiwire.RepositoryGoldenRequest{ID: "0123456789abcdef0123456789abcdef", State: "refused",
			RequestedAt: "2026-12-07T09:00:00Z", Requestable: true}, []string{"refused", "ask again"}, ""},
		{apiwire.RepositoryGoldenRequest{ID: "x\x1b", State: "y"}, []string{`"x\x1b"`}, "\x1b"},
	} {
		got := describeGoldenRequest("acme/web", tc.r)

		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v is said %q, which does not say %q", tc.r, got, w)
			}
		}

		if tc.not != "" && strings.Contains(got, tc.not) {
			t.Errorf("%+v is said %q, which says %q", tc.r, got, tc.not)
		}
	}
}
