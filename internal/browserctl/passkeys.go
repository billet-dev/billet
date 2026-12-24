package browserctl

import (
	"errors"
	"fmt"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/workspace"
)

// Whether a golden's Chrome refuses passkeys (#2452): asked of the first session started from it,
// since every fork of a golden runs the same Chrome and a Firecracker golden's build starts none,
// and recorded on the golden, which the ledger then refuses to a person where it does not.

// passkeysAskAgain is how long a golden whose engine could not tell waits before another start asks
// it: a question that cannot be answered may hold a start for the engine's whole bound.
const passkeysAskAgain = time.Hour

// passkeysAsk is one kind of asking of a golden: a session held to a list and one that is not are
// told apart, since an engine that knows no lists still answers for a session without one, and so are
// the rounds an operator had it asked in.
type passkeysAsk struct {
	golden string
	round  int64
	listed bool
}

// asksPasskeys says whether a start on cmp asks its engine: the golden records no answer, its host
// runs a process that asks, and no start of its kind, listed or not, could not tell within
// passkeysAskAgain of the round it is in. NEVER A RECORDING SESSION'S (#1587), whose record the check's
// own page would be in.
func (c *Controller) asksPasskeys(g workspace.Golden, cmp workspace.Compute, record, listed bool) bool {
	if g.Passkeys != "" || record {
		return false
	}

	if target, ok := c.wire.WorkspaceTargetOf(cmp.Node); !ok || target.Wire < nodeapi.VersionBrowserPasskeys {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	at, untold := c.passkeysUntold[passkeysAsk{golden: g.ID, round: g.PasskeysRound, listed: listed}]

	return !untold || !c.now().Before(at.Add(passkeysAskAgain))
}

// passkeysSaid is what b says of the passkeys s's start was asked of, empty for could-not-tell, a
// word outside the closed set among it.
func (c *Controller) passkeysSaid(s browser.Session, round int64, b *nodeapi.BrowserStarted) workspace.GoldenPasskeys {
	switch b.Passkeys {
	case nodeapi.BrowserPasskeysRefused:
		return workspace.GoldenPasskeysRefused
	case nodeapi.BrowserPasskeysNotRefused:
		c.log.Warn("a browser golden's Chrome does not refuse passkeys, so no new interactive session and no live "+
			"view of a new session runs on it; build another from an image whose Chrome does", "golden", s.GoldenID,
			"session", s.ID)

		return workspace.GoldenPasskeysNotRefused
	case nodeapi.BrowserPasskeysEngineTooOld:
		c.log.Warn("a browser golden's engine is too old to say whether its Chrome refuses passkeys; build it again",
			"golden", s.GoldenID, "session", s.ID)

		return workspace.GoldenPasskeysTooOld
	}

	c.log.Warn("could not tell whether a browser golden's Chrome refuses passkeys; a later start asks again",
		"golden", s.GoldenID, "session", s.ID)

	c.mu.Lock()
	defer c.mu.Unlock()

	c.passkeysUntold[passkeysAsk{golden: s.GoldenID, round: round, listed: s.AllowedHosts != nil}] = c.now()

	return ""
}

// passkeysByAll is an interactive session's answer when every golden it tried carries a Chrome that
// does not refuse passkeys: the newest's own refusal, naming it, rather than the no room each
// wrapped. nil when any golden was tried for anything else, or none was tried.
func passkeysByAll(tried []error) error {
	var newest *alloc.PasskeysNotRefused

	for _, err := range tried {
		refusal, ok := errors.AsType[*alloc.PasskeysNotRefused](err)
		if !ok {
			return nil
		}

		if newest == nil {
			newest = refusal
		}
	}

	if newest == nil {
		return nil
	}

	return fmt.Errorf("browserctl: no golden can run an interactive session: %w", newest)
}
