package browser

import "time"

// A CONTEXT'S RUNS (#1565): the sessions started from it, a keep-alive's among them, each with the
// address billet measured it leave from and the sign-in its keep-alive probe found. What is not
// known of either is said apart from what was found, by a closed word: never an address guessed
// from another run, and never a run no probe read counted as one that answered unknown.

// EgressState is what is known of a run's egress address.
type EgressState string

const (
	// EgressMeasured is an address the edge recorded for the run's probe.
	EgressMeasured EgressState = "measured"
	// EgressUnmeasured is a probe made for the run that recorded nothing: still in flight, or
	// it failed, was refused or arrived too late.
	EgressUnmeasured EgressState = "unmeasured"
	// EgressNotProbed is a run no probe was made for: its deployment measures none, its node was
	// too old to, its start has not been asked of its node yet, or its probe could not be made.
	EgressNotProbed EgressState = "not_probed"
	// EgressNotKept is a run that ended longer ago than an address is kept: it may have been
	// measured, and nothing of it is kept now.
	EgressNotKept EgressState = "not_kept"
	// EgressUnreadable is an address the ledger holds that billet did not write: shown as such,
	// never as an address, and never failing anything else of its context.
	EgressUnreadable EgressState = "unreadable"
)

// RunSignIn is what is known of a run's sign-in: what its keep-alive probe found (SignIn's
// words, each a literal of its own, which the API's document reads), or why nothing is.
type RunSignIn string

const (
	RunSignedIn  RunSignIn = "signed_in"
	RunSignedOut RunSignIn = "signed_out"
	RunUnknown   RunSignIn = "unknown"
	// RunSignInNotProbed is a run no keep-alive started, whose sign-in no probe read: a
	// person's or an application's own persisting session.
	RunSignInNotProbed RunSignIn = "not_probed"
	// RunSignInPending is a keep-alive's run whose probe has not answered yet.
	RunSignInPending RunSignIn = "pending"
	// RunSignInNotKept is a keep-alive's run whose answer is forgotten, its run being older
	// than a keep-alive's runs are kept.
	RunSignInNotKept RunSignIn = "not_kept"
	// RunSignInUnreadable is an answer the ledger holds that billet did not write: shown as such,
	// never as an answer.
	RunSignInUnreadable RunSignIn = "unreadable"
)

// Probed is whether a probe read the run's sign-in, whatever it found.
func (s RunSignIn) Probed() bool { return s == RunSignedIn || s == RunSignedOut || s == RunUnknown }

// ContextRun is one run of a context.
type ContextRun struct {
	SessionID string
	State     State
	// KeepAlive is whether a keep-alive started it.
	KeepAlive bool
	Reason    ReleaseReason
	CreatedAt time.Time
	StartedAt time.Time
	EndedAt   time.Time
	// Egress is what is known of its address; Address, an IPv4 address as the ledger's writer
	// checked it, and MeasuredAt are set when it is EgressMeasured alone.
	Egress     EgressState
	Address    string
	MeasuredAt time.Time
	// SignIn is what is known of its sign-in, and SignInReason why an answer was unknown, the
	// probe's or billet's own word.
	SignIn       RunSignIn
	SignInReason RunReason
	// Preference is what became of its context's last address where it was placed.
	Preference EgressPreference
}

// ContextEgress is a context's last address (#1565): the address measured of the session that
// wrote its READY version, whose profile was saved from it. Egress is EgressMeasured with its
// Address and MeasuredAt, or another state for a writer that was not measured, never an address
// read from another run; Session is that writer, empty for a context with no READY version.
type ContextEgress struct {
	Session    string
	Egress     EgressState
	Address    string
	MeasuredAt time.Time
}

// EgressPreference is what became of a context's last address where its session was placed
// (#1565): billet prefers a host whose sessions leave from it now, and never refuses for it.
type EgressPreference string

const (
	// PreferenceNone is a session that had no last address to prefer: no context, a context with
	// no READY version, or one whose saver's address is not known.
	PreferenceNone EgressPreference = ""
	// PreferenceAtLastAddress is a session placed on a host last measured at its context's last
	// address: a prediction made at its placement, which its own measurement may contradict.
	PreferenceAtLastAddress EgressPreference = "at_last_address"
	// PreferenceLastAddressUnavailable is a session placed elsewhere: a standing host was last
	// measured at the address, and none of them could take it (no room, or not one that may run
	// it).
	PreferenceLastAddressUnavailable EgressPreference = "last_address_unavailable"
	// PreferenceNoHostAtLastAddress is a session placed elsewhere: no standing host was last
	// measured at the context's last address.
	PreferenceNoHostAtLastAddress EgressPreference = "no_host_at_last_address"
	// PreferenceNotRecorded is a session placed before billet recorded a preference (migration
	// 161): whether it had a last address to prefer is not known.
	PreferenceNotRecorded EgressPreference = "not_recorded"
	// PreferenceUnreadable is a word the ledger holds that billet did not write.
	PreferenceUnreadable EgressPreference = "unreadable"
)

// Valid reports whether p is one billet writes.
func (p EgressPreference) Valid() bool {
	return p == PreferenceNone || p == PreferenceAtLastAddress || p == PreferenceLastAddressUnavailable ||
		p == PreferenceNoHostAtLastAddress || p == PreferenceNotRecorded
}
