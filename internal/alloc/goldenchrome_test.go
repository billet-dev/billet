package alloc

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspace"
)

// WHAT A BROWSER GOLDEN'S BUILDER SAID OF CHROME IS RECORDED ONCE, ONLY ON A BROWSER GOLDEN AND ONLY
// AS A WORD OF THE CLOSED SET (#1109): a second answer changes nothing, a word outside the set and a
// golden that is no browser golden's record nothing, and every read says it.
func TestWhatABuilderSaidOfChromeIsRecordedOnce(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	a, epoch := newBrowserAllocator(t, time.Now)
	g := publishedBrowserGolden(t, a, epoch)

	if g.Chrome != "" {
		t.Fatalf("a browser golden captured without a word reads %q, want nothing said", g.Chrome)
	}

	for _, word := range []workspace.GoldenChrome{"", "maybe"} {
		if recorded, err := a.RecordGoldenChrome(ctx, g.ID, word); err != nil || recorded {
			t.Errorf("%q recorded %t (%v), want nothing", word, recorded, err)
		}
	}

	if recorded, err := a.RecordGoldenChrome(ctx, g.ID, workspace.GoldenChromeVerified); err != nil || !recorded {
		t.Fatalf("the first word recorded %t (%v), want it recorded", recorded, err)
	}

	if recorded, err := a.RecordGoldenChrome(ctx, g.ID, workspace.GoldenChromeUnverified); err != nil || recorded {
		t.Errorf("a second word recorded %t (%v), want nothing changed", recorded, err)
	}

	if back, err := a.Golden(ctx, g.ID); err != nil || back.Chrome != workspace.GoldenChromeVerified {
		t.Errorf("the golden reads %q (%v), want verified", back.Chrome, err)
	}

	listed, err := a.Goldens(ctx, false, 10)
	if err != nil || len(listed) != 1 || listed[0].Chrome != workspace.GoldenChromeVerified {
		t.Errorf("the goldens listed %+v (%v), want it verified", listed, err)
	}

	// A REPOSITORY'S GOLDEN RECORDS NOTHING OF CHROME.
	repo := publishedGolden(t, a, epoch)

	if recorded, err := a.RecordGoldenChrome(ctx, repo.ID, workspace.GoldenChromeVerified); err != nil || recorded {
		t.Errorf("a repository's golden recorded %t (%v), want nothing", recorded, err)
	}

	if back, err := a.Golden(ctx, repo.ID); err != nil || back.Chrome != "" {
		t.Errorf("a repository's golden reads %q (%v), want nothing said", back.Chrome, err)
	}
}
