package browser

import "time"

// THE RE-LOGIN REPORT (#1565): how often a site signed an application's contexts out, against
// whether each context's address had changed since its last answered run. Only a keep-alive's run
// says whether a site kept a context signed in, so only those are counted; a re-login is one
// answered signed_out. It correlates an address's change with a sign-out and proves no cause: a
// site signs a context out for its own reasons too.

// ReloginClass is what a keep-alive's answered run is, against its context's previous answered run
// (signed in, signed out or unknown): comparable only where both runs' addresses were measured.
type ReloginClass string

const (
	// ReloginSameAddress is a run measured at the address its context's previous answered run was
	// measured at.
	ReloginSameAddress ReloginClass = "same_address"
	// ReloginChangedAddress is a run measured at another address than that run was.
	ReloginChangedAddress ReloginClass = "changed_address"
	// ReloginNotComparable is a run either of whose address, or its context's previous answered run's,
	// was not measured, or one whose context had no answered run before it within what is kept.
	ReloginNotComparable ReloginClass = "not_comparable"
)

// ReloginClasses are the classes, in the order a report answers them.
func ReloginClasses() []ReloginClass {
	return []ReloginClass{ReloginSameAddress, ReloginChangedAddress, ReloginNotComparable}
}

// ReloginCount is one class's runs within a report's window: Answered are those answered
// signed_in or signed_out, SignedOut those signed_out, and Unknown those answered unknown, counted
// apart and never as either.
type ReloginCount struct {
	Class     ReloginClass
	Answered  int
	SignedOut int
	Unknown   int
}

// Rate is the share of Answered that were signed out, and false where none was answered.
func (c ReloginCount) Rate() (float64, bool) {
	if c.Answered == 0 {
		return 0, false
	}

	return float64(c.SignedOut) / float64(c.Answered), true
}

// Relogin is one keep-alive run answered signed_out at another address than its context's previous
// answered run: From is that run's address, To its own.
type Relogin struct {
	ContextID  string
	ExternalID string
	SessionID  string
	At         time.Time
	From, To   string
}

// ReloginReport is an application's report over [Since, Until): a count of each class, in
// ReloginClasses' order, and its changed-address re-logins, newest first, More saying older ones
// were left out.
type ReloginReport struct {
	Since, Until time.Time
	Counts       []ReloginCount
	Relogins     []Relogin
	More         bool
}
