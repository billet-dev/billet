package ws

import (
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/api/apiwire"
)

// A NEWER GOLDEN IS SAID WITH WHAT A NEW WORKSPACE STARTS FROM (#1588): its id, its commit and
// when it was published, its own repository's against the base's, and anything that is not
// plainly an id, a commit or a time quoted, never printed bare.
func TestANewerGoldenIsSaidInBilletsWords(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a", 40)

	for _, tc := range []struct {
		n    apiwire.NewerGolden
		want []string
	}{
		{apiwire.NewerGolden{ID: "g2", Commit: commit, PublishedAt: "2026-12-07T09:00:00.000000000Z"},
			[]string{"g2 (built at " + commit + ")", "published 2026-12-07T09:00:00.000000000Z",
				"restored from an older one", "a new one starts from it"}},
		{apiwire.NewerGolden{ID: "g3", PublishedAt: "2026-12-07T09:00:00Z", ReplacesBase: true},
			[]string{"acme/web has a golden of its own since 2026-12-07T09:00:00Z, g3",
				"started from the deployment's base golden"}},
		{apiwire.NewerGolden{ID: "g\x1b[2J", Commit: "x y", PublishedAt: ""},
			[]string{`"g\x1b[2J"`, `"x y"`, `published ""`}},
	} {
		got := describeNewerGolden("acme/web", tc.n)

		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%+v is said %q, which does not say %q", tc.n, got, w)
			}
		}

		if strings.ContainsRune(got, '\x1b') {
			t.Errorf("%+v is said with a raw escape: %q", tc.n, got)
		}
	}
}
