package workspacectl

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/junioryono/billet/internal/nodeapi"
)

// AN UNFIT BUILD THAT SAID SOMETHING IS POINTED AT WHAT IT SAID FIRST (#1868): its detail says to
// read its build's output before anything its resolver refused, and names those after it as what
// may be its guest's own background lookups, a registry's host still noted as billet's; one that
// said nothing is described as before; and either fits the detail's bound with long names.
func TestAnUnfitBuildThatSaidSomethingIsPointedAtWhatItSaid(t *testing.T) {
	t.Parallel()

	hold := nodeapi.GoldenHold{State: nodeapi.HoldUnfit, Reason: nodeapi.UnfitBuild,
		Refused: []string{"production.cloudfront.docker.com", "ntp.ubuntu.com"}}

	said := unfitDetail(hold, true, nil, false, maxGoldenDetail)

	const want = `its guest refused at its hold: build; see what its build said, in billet workspaces goldens show; ` +
		`its build's resolver also refused, perhaps in its guest's own background lookups, ` +
		`"production.cloudfront.docker.com" (build.registries' docker-hub reaches it), "ntp.ubuntu.com"`
	if said != want {
		t.Errorf("an unfit build that said something is described\n%s\nwant\n%s", said, want)
	}

	silent := unfitDetail(hold, false, nil, false, maxGoldenDetail)
	if strings.Contains(silent, "see what its build said") || strings.Contains(silent, "background") ||
		!strings.HasPrefix(silent, `its guest refused at its hold: build; its build's resolver refused "production`) {
		t.Errorf("an unfit build that said nothing is described %q, want as before", silent)
	}

	// LONG NAMES, as a guest may ask for: within the bound, whole UTF-8, the pointer first.
	long := hold
	long.Refused = nil

	for i := range nodeapi.MaxHoldRefused {
		long.Refused = append(long.Refused, strings.Repeat(string(rune('a'+i)), 60)+".example.com")
	}

	bounded := unfitDetail(long, true, nil, false, maxGoldenDetail)
	if len(bounded) > maxGoldenDetail || !utf8.ValidString(bounded) ||
		!strings.HasPrefix(bounded, "its guest refused at its hold: build; see what its build said") ||
		!strings.Contains(bounded, "more") {
		t.Errorf("long names are described as %d bytes: %q", len(bounded), bounded)
	}

	// NAMES IT DOES NOT QUOTE are said as also refused, after the pointer.
	withheld := unfitDetail(hold, true, nil, true, maxGoldenDetail)
	if !strings.Contains(withheld, "goldens show; its build's resolver also refused") ||
		!strings.Contains(withheld, "it does not quote") {
		t.Errorf("names withheld are described %q", withheld)
	}
}
