package alloc

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// ErrPasskeysNotRefused is a session a person can take over, or a live view of one, on a browser
// golden whose Chrome does not refuse passkeys (#2452): its dialog would take their clicks and keys
// where no live view shows it. A *PasskeysNotRefused names the golden.
var ErrPasskeysNotRefused = errors.New("alloc: the browser golden's Chrome does not refuse passkeys")

// PasskeysNotRefused is ErrPasskeysNotRefused naming the golden and the Chrome that answered, empty
// where it named no build.
type PasskeysNotRefused struct{ GoldenID, Product string }

func (e *PasskeysNotRefused) Error() string {
	chrome := e.Product
	if chrome == "" {
		chrome = "a Chrome that named no build"
	}

	return fmt.Sprintf("%s: golden %s runs %s", ErrPasskeysNotRefused, e.GoldenID, chrome)
}

func (e *PasskeysNotRefused) Unwrap() error { return ErrPasskeysNotRefused }

// goldenTakesPeople refuses golden to a session a person can take over, as a *PasskeysNotRefused.
// COULD-NOT-TELL AND AN ENGINE TOO OLD TO ASK REFUSE NOTHING: every golden built before the question
// answers one of the two, and billet check says so.
func goldenTakesPeople(golden workspace.Golden) error {
	if golden.Passkeys != workspace.GoldenPasskeysNotRefused {
		return nil
	}

	return &PasskeysNotRefused{GoldenID: golden.ID, Product: golden.PasskeysProduct}
}

// chromeProduct is what Chrome calls itself, "Chrome/<build>". THE GUEST'S WORD, so anything else is
// recorded as none and never repeated.
var chromeProduct = regexp.MustCompile(`^Chrome/\d{1,5}(\.\d{1,6}){0,3}$`)

// recordGoldenPasskeysTx records on s's golden what its start found of its Chrome's passkeys, once a
// golden, and answers whether s may run: an interactive session of a golden whose Chrome does not
// refuse them, whichever start found it, is refused as a *PasskeysNotRefused.
func recordGoldenPasskeysTx(ctx context.Context, q state.WriteOps, s *browser.Session, started BrowserStarted) error {
	switch started.Passkeys {
	case workspace.GoldenPasskeysRefused, workspace.GoldenPasskeysNotRefused, workspace.GoldenPasskeysTooOld:
		product := started.Product
		if !chromeProduct.MatchString(product) {
			product = ""
		}

		if _, err := q.RecordGoldenPasskeys(ctx, ledgerdb.RecordGoldenPasskeysParams{
			Passkeys: string(started.Passkeys), Product: product, ID: s.GoldenID,
		}); err != nil {
			return fmt.Errorf("alloc: record whether golden %s refuses passkeys: %w", s.GoldenID, err)
		}
	}

	if !s.Interactive {
		return nil
	}

	golden, err := readGoldenTx(ctx, q, s.GoldenID)
	if err != nil {
		return err
	}

	return goldenTakesPeople(golden)
}

// UncheckedPasskeys is every published browser golden not proved to refuse passkeys, oldest first:
// one that does not, one whose engine is too old to ask, and one no session has asked yet.
func (a *Allocator) UncheckedPasskeys(ctx context.Context) ([]workspace.Golden, error) {
	var out []workspace.Golden

	err := a.db.View(ctx, func(tx querier) error {
		out = nil

		rows, err := state.ReadQueries(tx).ListPublishedGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the published goldens: %w", err)
		}

		for i := range rows {
			if g := goldenFrom(rows[i]); g.Kind == workspace.GoldenBrowser && g.Passkeys != workspace.GoldenPasskeysRefused {
				out = append(out, g)
			}
		}

		return nil
	})

	return out, err
}
