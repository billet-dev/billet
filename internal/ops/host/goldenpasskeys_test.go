package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/workspace"
)

type fakePasskeys struct {
	goldens []workspace.Golden
	err     error
}

func (f fakePasskeys) UncheckedPasskeys(context.Context) ([]workspace.Golden, error) {
	return f.goldens, f.err
}

// billet check SAYS WHICH BROWSER GOLDENS ARE NOT PROVED TO REFUSE PASSKEYS (#2452), each by what is known:
// none says nothing, an unread ledger is said, and a long list is bounded and counted.
func TestCheckSaysWhichGoldensTakePasskeys(t *testing.T) {
	t.Parallel()

	say := func(f fakePasskeys) string {
		var out bytes.Buffer

		reportGoldenPasskeys(t.Context(), cli.Env{Stdout: &out}, f)

		return out.String()
	}

	if got := say(fakePasskeys{}); got != "" {
		t.Errorf("with every golden proved it said %q", got)
	}

	if got := say(fakePasskeys{err: errors.New("the ledger is locked")}); !strings.Contains(got,
		"could not be read: the ledger is locked") {
		t.Errorf("an unread ledger was said as %q", got)
	}

	got := say(fakePasskeys{goldens: []workspace.Golden{
		{ID: "g1", Passkeys: workspace.GoldenPasskeysNotRefused, PasskeysProduct: "Chrome/160.0.1.2"},
		{ID: "g2", Passkeys: workspace.GoldenPasskeysNotRefused},
		{ID: "g3", Passkeys: workspace.GoldenPasskeysTooOld},
		{ID: "g4"},
	}})

	for _, want := range []string{
		"WARNING: browser golden g1 runs Chrome/160.0.1.2 that does not refuse passkeys",
		"WARNING: browser golden g2 runs a Chrome that does not refuse passkeys",
		"WARNING: browser golden g3 is too old to say",
		"whether browser golden g4 refuses passkeys is not known yet",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("check said %q, want it to say %q", got, want)
		}
	}

	many := make([]workspace.Golden, goldensWaitingNamed+3)
	for i := range many {
		many[i].ID = fmt.Sprintf("g%d", i)
	}

	if got := say(fakePasskeys{goldens: many}); !strings.Contains(got, "and 3 more") ||
		strings.Contains(got, "golden g10 ") || !strings.Contains(got, "golden g9 ") {
		t.Errorf("a long list was said as %q, want ten named and the rest counted", got)
	}
}
