package host

import (
	"context"
	"fmt"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/workspace"
)

// passkeysLedger is what reportGoldenPasskeys reads.
type passkeysLedger interface {
	UncheckedPasskeys(ctx context.Context) ([]workspace.Golden, error)
}

// reportGoldenPasskeys says which published browser goldens are not proved to refuse passkeys (#2452):
// one that does not runs no interactive session, and one that could not be asked runs every session,
// a passkey dialog that would freeze its live view not ruled out. It decides nothing: a read that
// fails is said, never failed, and none is nothing said.
func reportGoldenPasskeys(ctx context.Context, env cli.Env, a passkeysLedger) {
	goldens, err := a.UncheckedPasskeys(ctx)
	if err != nil {
		fmt.Fprintf(env.Stdout, "goldens  whether the browser goldens refuse passkeys could not be read: %v\n", err)

		return
	}

	for i := range goldens {
		if i == goldensWaitingNamed {
			fmt.Fprintf(env.Stdout, "goldens  and %d more not proved to refuse passkeys\n", len(goldens)-i)

			return
		}

		g := &goldens[i]

		switch g.Passkeys {
		case workspace.GoldenPasskeysNotRefused:
			chrome := g.PasskeysProduct
			if chrome == "" {
				chrome = "a Chrome"
			}

			fmt.Fprintf(env.Stdout, "goldens  WARNING: browser golden %s runs %s that does not refuse passkeys, so no "+
				"new interactive session and no live view of a new session runs on it; build another from an image whose "+
				"Chrome refuses them, and retire this one, or have it asked again with billet workspaces goldens "+
				"recheck-passkeys\n", g.ID, chrome)
		case workspace.GoldenPasskeysTooOld:
			fmt.Fprintf(env.Stdout, "goldens  WARNING: browser golden %s is too old to say whether its Chrome refuses "+
				"passkeys, whose dialog would freeze a live view; build it again from this release's image\n", g.ID)
		default:
			fmt.Fprintf(env.Stdout, "goldens  whether browser golden %s refuses passkeys is not known yet: the next "+
				"session started from it asks; if this stays, build it again from this release's image\n", g.ID)
		}
	}
}
