// Package browser is the vocabulary an application's browser session is described in
// (#1022): its states, the one request that ends it, why it was released, and the
// session as the ledger holds it.
//
// THE WORDS, NOT THE RULES, as internal/workspace is for a workspace: the state machine,
// placement, the quotas and every write stay in internal/alloc, and the controller that
// carries a session out is internal/browserctl. A session's VMM is a workspace compute
// of kind workspace.KindBrowserSession, so its phases and proofs are that package's. It
// imports nothing of billet's.
package browser

import (
	"strings"
	"time"
)

// State is where a session is in its life. It runs one way: a session is never
// suspended or resumed. The vocabulary is closed in Go, for the reason migration 35
// gives.
type State string

const (
	// StateStarting means its compute is placed and charged, and its browser has not
	// been proved started.
	StateStarting State = "starting"
	// StateRunning means its browser runs and its CDP endpoint may be reached.
	StateRunning State = "running"
	// StateReleasing means its release was asked, and its compute has not been proved
	// gone.
	StateReleasing State = "releasing"
	// StateReleased and StateFailed are terminal, written only with its compute's
	// proof. Failed is a session whose browser never ran.
	StateReleased State = "released"
	StateFailed   State = "failed"
)

// Valid reports whether s is one of the closed vocabulary.
func (s State) Valid() bool {
	switch s {
	case StateStarting, StateRunning, StateReleasing, StateReleased, StateFailed:
		return true
	default:
		return false
	}
}

// Terminal reports whether s has no successor.
func (s State) Terminal() bool { return s == StateReleased || s == StateFailed }

// Request is the one explicit request that names a session; the empty value is none.
type Request string

const (
	RequestNone    Request = ""
	RequestRelease Request = "release"
)

// Valid reports whether r is one of the closed vocabulary.
func (r Request) Valid() bool { return r == RequestNone || r == RequestRelease }

// ReleaseReason is why a session's release was asked. A timeout and an application's
// removal ask, as the application does; none of them ends the session, which only its
// compute's proof does.
type ReleaseReason string

const (
	// ReleaseExplicit is the application asking.
	ReleaseExplicit ReleaseReason = "explicit"
	// ReleaseIdleTimeout is no activity for the session's idle timeout.
	ReleaseIdleTimeout ReleaseReason = "idle_timeout"
	// ReleaseAbsoluteTimeout is the session's deadline passing.
	ReleaseAbsoluteTimeout ReleaseReason = "absolute_timeout"
	// ReleaseApplicationRemoved is its application removed.
	ReleaseApplicationRemoved ReleaseReason = "application_removed"
	// ReleaseFailedStart is a start not proved by its start_by, or one that can never
	// succeed.
	ReleaseFailedStart ReleaseReason = "failed_start"
	// ReleaseOperator is an operator asking, through billet's own command line.
	ReleaseOperator ReleaseReason = "operator"
	// ReleaseContextDeleted is a session whose context was deleted before its start could
	// restore it (#1023): no asking again ever can.
	ReleaseContextDeleted ReleaseReason = "context_deleted"
	// ReleaseContextUnavailable is a session that starts from a version kept in a store this
	// control plane is not configured with (#1023): none of its asking again restores it.
	ReleaseContextUnavailable ReleaseReason = "context_unavailable"
	// ReleaseSiteNotOffered is a session not yet recorded running, at a site
	// server.browsers.sites no longer names.
	ReleaseSiteNotOffered ReleaseReason = "site_not_offered"
	// ReleaseKeepAlive is a keep-alive session whose probe has answered, or could not
	// (#1032): its run is over, and it saves only on a proved sign-in.
	ReleaseKeepAlive ReleaseReason = "keep_alive"
	// ReleaseEgressMismatch and ReleaseEgressUnmeasured are a strict context's session refused at its
	// start (#1565): seen from an address that is not its context's pin, or not measured at all.
	ReleaseEgressMismatch   ReleaseReason = "egress_mismatch"
	ReleaseEgressUnmeasured ReleaseReason = "egress_unmeasured"
	// ReleasePasskeysNotRefused is an interactive session whose start found that its golden's Chrome
	// does not refuse passkeys (#2452), whose dialog no live view shows.
	ReleasePasskeysNotRefused ReleaseReason = "passkeys_not_refused"
)

// Valid reports whether r is one of the closed vocabulary.
func (r ReleaseReason) Valid() bool {
	switch r {
	case ReleaseExplicit, ReleaseIdleTimeout, ReleaseAbsoluteTimeout, ReleaseApplicationRemoved,
		ReleaseFailedStart, ReleaseOperator, ReleaseContextDeleted, ReleaseContextUnavailable,
		ReleaseSiteNotOffered, ReleaseKeepAlive, ReleaseEgressMismatch, ReleaseEgressUnmeasured,
		ReleasePasskeysNotRefused:
		return true
	default:
		return false
	}
}

// Session is a browser session as the ledger holds it.
type Session struct {
	ID            string
	ApplicationID string
	// KeyID is the application key that started it, which a stream to it is held to.
	KeyID string
	// ContextID is the context it was started from (#1023), empty for a fresh profile.
	ContextID string
	// Persist is a session that saves its context when it is released, its context's
	// one writer while it is open; FromVersion is the READY version it started from,
	// empty for a context with none.
	Persist     bool
	FromVersion string
	// Strict says its context was strict when it was placed (#1565): it was placed only on a host
	// last measured at its context's pin, and its start is refused unless its probe is answered
	// recorded and matching.
	Strict bool
	// PasskeysNotRefused says its golden was recorded not to refuse passkeys when it began running
	// (#2452), so it is given no live view.
	PasskeysNotRefused bool
	// KeepAliveRun is the keep-alive run a session was started for (#1032): billet's own,
	// which its application may read and not drive, and which saves only on a proved
	// sign-in. Empty for an application's session.
	KeepAliveRun string
	Interactive  bool
	GoldenID     string
	State        State
	Epoch        int64
	ComputeID    string
	// Asked is the identity its start sends its engine, as one JSON object, and Learn
	// whether the engine learns the guest's own fields: written once, and sent byte for
	// byte by every start of it.
	Asked string
	Learn bool
	// Identity is what its engine verified, as one JSON object; a learned identity's
	// guest fields are the guest's report.
	Identity string
	Launch   string
	Product  string
	// IdleTimeout and Deadline end it: the first after no activity since LastActivity,
	// the second absolutely. StartBy bounds its start.
	IdleTimeout  time.Duration
	Deadline     time.Time
	StartBy      time.Time
	LastActivity time.Time
	Request      Request
	Reason       ReleaseReason
	RequestedBy  string
	RequestedAt  time.Time
	// RestoreMillis and StartMillis are its start's measured times.
	RestoreMillis int64
	StartMillis   int64
	CreatedAt     time.Time
	StartedAt     time.Time
	EndedAt       time.Time
	Detail        string

	// AllowedHosts is the one list of hosts the session may reach (#1031), decided where it
	// was recorded and never changed; nil is none, every public destination.
	// AllowedHostsUnreadable says its row holds a list billet did not write: such a
	// session is never started, since nothing says what it may reach.
	AllowedHosts           []string
	AllowedHostsUnreadable bool
}

// SaveLostDetail begins the detail of a persisting session released without its save, which
// ends its persisting (#1023).
const SaveLostDetail = "released without its save: "

// SaveLost reports whether the session was released without the save it was to make.
func (s *Session) SaveLost() bool { return strings.HasPrefix(s.Detail, SaveLostDetail) }

// Open reports whether the session still counts: not yet ended, which it is only once
// its compute is proved gone.
func (s *Session) Open() bool { return !s.State.Terminal() }

// IdleSince is when its idle timeout runs from: its last activity, or its creation.
func (s *Session) IdleSince() time.Time {
	if s.LastActivity.IsZero() {
		return s.CreatedAt
	}

	return s.LastActivity
}

// NodeContact is what the ledger holds of whether a session's node can be reached. The zero
// value is a node out of contact.
type NodeContact struct {
	// Live is whether the control plane holds the node in contact: not from when the node says it
	// stops, nor from the control plane's own start, but after a silence only from when the plane
	// gives the node up, minutes later.
	Live bool
	// Since is when the node last registered: each time contact was lost (its own restart, its
	// control plane's, a silence it was given up for), and when it can do more than it had said.
	Since time.Time
}

// MaxSaveHold is how long after its release a persisting session's save may still be waited
// for, whatever its node does, unless save_timeout is itself longer.
const MaxSaveHold = time.Hour

// SaveBy is when a save must be kept by: timeout from its release, or from its node's return
// since, so that a save its node was not there to make is not lost to the clock (#2557), and
// never past MaxSaveHold from the release. A NODE OUT OF CONTACT HOLDS IT TO THAT LAST BOUND.
func SaveBy(requested time.Time, timeout time.Duration, node NodeContact) time.Time {
	latest := requested.Add(max(timeout, MaxSaveHold))
	if !node.Live {
		return latest
	}

	from := requested
	if node.Since.After(from) {
		from = node.Since
	}

	if by := from.Add(timeout); by.Before(latest) {
		return by
	}

	return latest
}

// Due says which timeout, if any, asks for its release at now: its start not proved by
// StartBy, its deadline passed, or no activity for its idle timeout. A session already
// asked to release, or ended, is due none.
//
// NO SESSION IS IDLE WHILE ITS NODE IS AWAY (#2318), since nobody can use it, and its idle
// timeout runs whole from its node's return. Its deadline runs on whatever its node does,
// and so bounds both.
func (s *Session) Due(now time.Time, node NodeContact) (ReleaseReason, bool) {
	idleFrom := s.IdleSince()
	if node.Since.After(idleFrom) {
		idleFrom = node.Since
	}

	switch {
	case s.Request == RequestRelease || s.State.Terminal() || s.State == StateReleasing:
		return "", false
	case s.State == StateStarting && !s.StartBy.IsZero() && !now.Before(s.StartBy):
		return ReleaseFailedStart, true
	case !s.Deadline.IsZero() && !now.Before(s.Deadline):
		return ReleaseAbsoluteTimeout, true
	case s.State == StateRunning && s.IdleTimeout > 0 && node.Live && !now.Before(idleFrom.Add(s.IdleTimeout)):
		return ReleaseIdleTimeout, true
	}

	return "", false
}
