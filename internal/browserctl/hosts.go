package browserctl

import (
	"context"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/workspace"
)

// A recording session's hosts (#1587): its start asks its engine to record while its record is
// still to be read, and its release reads the record once, before the save that stops its
// browser. Nothing here holds a session: a record that could not be read is settled unread, and
// the release goes on.

// hostsReadWithin bounds the one read of a releasing session's hosts.
const hostsReadWithin = 10 * time.Second

// hostsGiveBackWithin bounds the give-back of a read its node never took, which outlives its
// pass's cancellation.
const hostsGiveBackWithin = 5 * time.Second

// hostsAwaitNode is how long, from its release's request, a releasing session's read waits owed for
// a node that is away (a restart, an upgrade's stop), before it is settled unread (#2316): longer
// than a node's restart, and short of holding a record for a node that is gone.
const hostsAwaitNode = 10 * time.Minute

// recordsNow says whether s's start asks its engine to record: its record is still to be read,
// and its host runs a process that records. One whose host now runs an older process is settled
// as the node's age and started without. A record that cannot be read starts it without
// recording, which its read at release then finds out.
func (c *Controller) recordsNow(ctx context.Context, s browser.Session, cmp workspace.Compute) bool {
	rec, ok, err := c.alloc.SessionHostRecordOf(ctx, s.ID)
	if err != nil {
		c.log.Warn("a browser session's host record could not be read; it starts without recording",
			"session", s.ID, "error", err)

		return false
	}

	if !ok || rec.State != alloc.HostsToRead {
		return false
	}

	if target, ok := c.wire.WorkspaceTargetOf(cmp.Node); ok && target.Wire < nodeapi.VersionBrowserRecordHosts {
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsNodeTooOld})

		return false
	}

	return true
}

// noteUnrecordedStart settles s's record when its start says its engine records nothing.
func (c *Controller) noteUnrecordedStart(ctx context.Context, s browser.Session, b *nodeapi.BrowserStarted) {
	if b.HostsUnrecorded == nodeapi.HostsUnrecordedEngineTooOld {
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsEngineTooOld})
	}
}

// readHosts reads a releasing session's hosts from its browser, once, before anything stops it.
// A record asked already and never settled (a controller that stopped among it) is settled
// unread, never asked again; a session whose browser never ran is settled as never started. It
// answers true while the read is owed to a node that is away, which the release waits for.
func (c *Controller) readHosts(ctx context.Context, s browser.Session, cmp workspace.Compute) bool {
	rec, ok, err := c.alloc.SessionHostRecordOf(ctx, s.ID)

	switch {
	case err != nil:
		c.log.Warn("a releasing browser session's host record could not be read; it is released without it",
			"session", s.ID, "error", err)

		return false
	case !ok:
		return false
	case rec.State == alloc.HostsAsked:
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return false
	case rec.State != alloc.HostsToRead:
		return false
	case cmp.Phase == workspace.PhasePlaced:
		// NEVER HANDED TO ITS HOST, so no browser of it ran.
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsNeverStarted})

		return false
	case s.StartedAt.IsZero() || s.Launch == "" || cmp.Phase != workspace.PhaseRunning:
		// A BROWSER THAT MAY HAVE RUN AND CANNOT BE ASKED (a start no answer recorded, or a compute
		// no longer running) is unread: could-not-tell is never that it did not run.
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return false
	}

	// ITS NODE AWAY IS NO READ (#2316): a node restarting, or withdrawn for an upgrade, is no target,
	// and its one read spent on it would be settled unread for good though the node is back in a
	// moment. The read stays owed while the release waits for the node anyway, its stop needing it
	// too, and only past its bound (readBy) is it settled unread. The bound holds a node that
	// comes back too: past it, the read is never asked, so a save keeps what is left of its own.
	if c.away(cmp.Node) || (!s.RequestedAt.IsZero() && !c.now().Before(c.readBy(s))) {
		return c.awaitNode(ctx, s)
	}

	if marked, err := c.alloc.AskSessionHosts(ctx, s.ID); err != nil || !marked {
		return false
	}

	askCtx, cancel := context.WithTimeout(ctx, hostsReadWithin)
	defer cancel()

	res, _, err := c.computes.Ask(askCtx, cmp.Node, nodeapi.CommandBrowserHosts,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider,
			Browser: &nodeapi.BrowserStart{Session: s.ID, Launch: s.Launch}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserRecordHosts})

	// A READ ITS NODE WAS PROVED NEVER HANDED WHILE IT WENT AWAY (it withdrew between the check
	// above and the dispatch) is given back, owed again, never spent on nothing. One a node
	// still present never took (its queue's bound passed on a busy node, or a process at an
	// older wire refused it) is spent as before, so the release's save is not held for it.
	if err == nil && !res.OK && res.Workspace != nil && res.Workspace.NotAttempted && c.away(cmp.Node) {
		// GIVEN BACK THOUGH THE PASS WAS CANCELLED: a controller stopping gracefully is when
		// the plane proves a queued read undelivered, and a record left asked is settled
		// unread by whichever controller reads it next.
		backCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostsGiveBackWithin)
		defer cancel()

		// WAITED FOR EITHER WAY: a give-back that failed leaves the record asked, which the next
		// pass settles unread, and one whose commit's answer was lost leaves it to read, owed,
		// which going on to the stop now would leave nothing to ask.
		if uerr := c.alloc.UnaskSessionHosts(backCtx, s.ID); uerr != nil {
			c.log.Warn("a browser session's host read its node never took could not be given back",
				"session", s.ID, "error", uerr)
		}

		return c.awaitNode(ctx, s)
	}

	var h *nodeapi.BrowserHosts
	if err == nil && res.OK && res.Workspace != nil {
		h = res.Workspace.Hosts
	}

	if h == nil || !nodeapi.ValidBrowserHosts(*h) {
		c.log.Info("a releasing browser session's hosts could not be read; its record says so",
			"session", s.ID, "error", err)
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return false
	}

	read := alloc.SessionHostsRead{NotHostnames: h.NotHostnames, Dropped: h.Dropped, Unrecorded: h.Unrecorded}
	for _, host := range h.Hosts {
		read.Hosts = append(read.Hosts, alloc.SessionHost{Host: host.Host, Requests: host.Requests,
			Answered: host.Answered})
	}

	c.settleHosts(ctx, s, read)

	return false
}

// away answers whether node is no target the plane can ask now.
func (c *Controller) away(node string) bool {
	_, present := c.wire.WorkspaceTargetOf(node)

	return !present
}

// readBy is when s's read, owed for a node that was away, is settled unread rather than asked:
// hostsAwaitNode from its release's request, or for a persisting session half its save's bound
// from its release if that is sooner.
func (c *Controller) readBy(s browser.Session) time.Time {
	until := s.RequestedAt.Add(hostsAwaitNode)
	if s.Persist {
		if half := saveFrom(s).Add(c.saveTimeout() / 2); half.Before(until) {
			until = half
		}
	}

	return until
}

// awaitNode answers whether s's read stays owed for its node, away: true within hostsAwaitNode of its
// release's request, and past it the read is settled unread and the release goes on. A persisting
// session's is held only for the first half of its save's bound: its profile, its end user's
// sign-in, outranks a record that decides nothing, and its save keeps the second half.
func (c *Controller) awaitNode(ctx context.Context, s browser.Session) bool {
	if c.now().Before(c.readBy(s)) {
		return true
	}

	c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

	return false
}

// settleHosts settles s's record, a failure only logged: the record decides nothing.
func (c *Controller) settleHosts(ctx context.Context, s browser.Session, read alloc.SessionHostsRead) {
	if err := c.alloc.SettleSessionHosts(ctx, s.ID, read); err != nil {
		c.log.Warn("a browser session's host record could not be settled", "session", s.ID, "error", err)
	}
}
