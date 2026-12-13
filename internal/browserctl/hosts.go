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
// unread, never asked again; a session whose browser never ran is settled as never started.
func (c *Controller) readHosts(ctx context.Context, s browser.Session, cmp workspace.Compute) {
	rec, ok, err := c.alloc.SessionHostRecordOf(ctx, s.ID)

	switch {
	case err != nil:
		c.log.Warn("a releasing browser session's host record could not be read; it is released without it",
			"session", s.ID, "error", err)

		return
	case !ok:
		return
	case rec.State == alloc.HostsAsked:
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return
	case rec.State != alloc.HostsToRead:
		return
	case cmp.Phase == workspace.PhasePlaced:
		// NEVER HANDED TO ITS HOST, so no browser of it ran.
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsNeverStarted})

		return
	case s.StartedAt.IsZero() || s.Launch == "" || cmp.Phase != workspace.PhaseRunning:
		// A BROWSER THAT MAY HAVE RUN AND CANNOT BE ASKED (a start no answer recorded, or a compute
		// no longer running) is unread: could-not-tell is never that it did not run.
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return
	}

	if marked, err := c.alloc.AskSessionHosts(ctx, s.ID); err != nil || !marked {
		return
	}

	askCtx, cancel := context.WithTimeout(ctx, hostsReadWithin)
	defer cancel()

	res, _, err := c.computes.Ask(askCtx, cmp.Node, nodeapi.CommandBrowserHosts,
		nodeapi.WorkspaceCommand{Compute: cmp.ID, Provider: cmp.Provider,
			Browser: &nodeapi.BrowserStart{Session: s.ID, Launch: s.Launch}},
		nodeplane.WorkspaceDispatch{Provider: cmp.Provider, MinWire: nodeapi.VersionBrowserRecordHosts})

	var h *nodeapi.BrowserHosts
	if err == nil && res.OK && res.Workspace != nil {
		h = res.Workspace.Hosts
	}

	if h == nil || !nodeapi.ValidBrowserHosts(*h) {
		c.log.Info("a releasing browser session's hosts could not be read; its record says so",
			"session", s.ID, "error", err)
		c.settleHosts(ctx, s, alloc.SessionHostsRead{Unrecorded: alloc.HostsUnread})

		return
	}

	read := alloc.SessionHostsRead{NotHostnames: h.NotHostnames, Dropped: h.Dropped, Unrecorded: h.Unrecorded}
	for _, host := range h.Hosts {
		read.Hosts = append(read.Hosts, alloc.SessionHost{Host: host.Host, Requests: host.Requests,
			Answered: host.Answered})
	}

	c.settleHosts(ctx, s, read)
}

// settleHosts settles s's record, a failure only logged: the record decides nothing.
func (c *Controller) settleHosts(ctx context.Context, s browser.Session, read alloc.SessionHostsRead) {
	if err := c.alloc.SettleSessionHosts(ctx, s.ID, read); err != nil {
		c.log.Warn("a browser session's host record could not be settled", "session", s.ID, "error", err)
	}
}
