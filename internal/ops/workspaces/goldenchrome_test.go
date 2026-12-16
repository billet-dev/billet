package workspaces

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/workspace"
)

// A BROWSER GOLDEN SHOWS WHAT ITS BUILDER SAID OF CHROME'S DIRECTORY AS ITS GUEST'S WORD (#1109),
// never as billet's proof, and says what nothing said means; a golden that is no browser golden's
// says nothing of Chrome.
func TestAGoldenShowsWhatItsBuilderSaidOfChrome(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		kind   workspace.GoldenKind
		chrome workspace.GoldenChrome
		want   string
	}{
		"verified":     {workspace.GoldenBrowser, workspace.GoldenChromeVerified, "chrome:       verified, as its builder's guest said at its hold"},
		"unverified":   {workspace.GoldenBrowser, workspace.GoldenChromeUnverified, "chrome:       unverified: its builder compared Chrome's directory with nothing"},
		"nothing said": {workspace.GoldenBrowser, "", "chrome:       nothing said: built before billet checked Chrome's directory"},
		"repository":   {workspace.GoldenRepository, workspace.GoldenChromeVerified, ""},
	} {
		var out strings.Builder

		printGolden(&out, workspace.Golden{ID: "g", Kind: c.kind, Chrome: c.chrome})

		switch {
		case c.want == "" && strings.Contains(out.String(), "chrome:"):
			t.Errorf("%s: a golden that is no browser golden's said %q", name, out.String())
		case c.want != "" && !strings.Contains(out.String(), c.want):
			t.Errorf("%s: the golden showed %q, want %q", name, out.String(), c.want)
		}

		if c.chrome == workspace.GoldenChromeVerified && c.kind == workspace.GoldenBrowser &&
			!strings.Contains(out.String(), "the guest's word, not billet's proof") {
			t.Errorf("%s: a verified golden did not say whose word it is: %q", name, out.String())
		}
	}
}
