package application

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// AN APPLICATION'S ALLOWED HOSTS (#1031) are the only hosts its browser sessions may
// reach: each an exact DNS name, lower case, with no wildcard, no port and no IP
// address, so what a list admits is what it names. An operator sets an application's;
// a context or a session may name a narrower one, never a wider one. None is no list,
// and a session with no list reaches every public destination, as one always has.

// MaxAllowedHosts is how many hosts a list may name: room for the dozen or so a
// signed-in flow of a large retail site loads, with headroom (the public part of one,
// measured 2026-12-06, named six).
const MaxAllowedHosts = 64

// ErrStoredAllowedHosts is a stored list of allowed hosts that is not the one form
// ParseAllowedHosts writes: a row billet did not write, which admits no session.
var ErrStoredAllowedHosts = errors.New("application: the stored allowed hosts are not ones billet wrote")

// ParseAllowedHosts reads the hosts a list names, each one as ParseAllowedHost reads it,
// at least one, at most MaxAllowedHosts, none twice; it answers them sorted, the one form
// the ledger keeps. An empty list is refused: no list is written as none, never as a list
// of nothing.
func ParseAllowedHosts(hosts []string) ([]string, error) {
	switch {
	case len(hosts) == 0:
		return nil, ErrNoHostListed
	case len(hosts) > MaxAllowedHosts:
		return nil, fmt.Errorf("application: %d allowed hosts named; a list names at most %d", len(hosts),
			MaxAllowedHosts)
	}

	out := make([]string, 0, len(hosts))

	for i, raw := range hosts {
		h, err := ParseAllowedHost(raw)
		if err != nil {
			return nil, fmt.Errorf("application: allowed host %d of %d: %w", i+1, len(hosts), err)
		}

		if slices.Contains(out, h) {
			return nil, fmt.Errorf("application: allowed host %d of %d names the same host as one before it",
				i+1, len(hosts))
		}

		out = append(out, h)
	}

	slices.Sort(out)

	return out, nil
}

// StoredAllowedHosts reads allowed hosts as the ledger keeps them, space-separated: only
// the exact form ParseAllowedHosts writes, joined by single spaces, is read; anything else
// is ErrStoredAllowedHosts, never mended. Empty is no list, answered as nil.
func StoredAllowedHosts(stored string) ([]string, error) {
	if stored == "" {
		return nil, nil
	}

	parsed, err := ParseAllowedHosts(strings.Split(stored, " "))
	if err != nil || strings.Join(parsed, " ") != stored {
		return nil, ErrStoredAllowedHosts
	}

	return parsed, nil
}

// errHost is why a host is refused.
type errHost string

func (e errHost) Error() string {
	return "it is not a host a list may name: " + string(e)
}

// ParseAllowedHost reads one host: a DNS name of ASCII letters, digits, hyphens and dots,
// as an embed origin's host is read, with no scheme, port, path, wildcard or trailing dot,
// and never an IP address, a single label, a name a browser resolves without DNS
// (localhost and its kin), or a punycode label that is not one a browser writes. ASCII
// letters are lower-cased; anything else is refused, never mended, and the refusal says why
// without repeating what it was given.
func ParseAllowedHost(raw string) (string, error) {
	if len(raw) > 253 {
		return "", errHost("it is longer than 253 bytes")
	}

	// ASCII BEFORE ANY FOLDING, as ParseEmbedOrigin reads it.
	for i := range len(raw) {
		if raw[i] >= 0x80 {
			return "", errHost("it holds a character that is not ASCII (write an internationalised name in punycode)")
		}
	}

	host := asciiLower(raw)
	labels := strings.Split(host, ".")

	// A NAME, NEVER AN ADDRESS, judged before the shape every origin's host is held to,
	// which would tell an address to write itself as four numbers: a host ending in a number
	// is an IPv4 address to a browser, in any spelling, and a list of names is resolved by
	// billet's own resolver, which an address would pass by.
	if endsInANumber(labels[len(labels)-1]) {
		return "", errHost("it is an IP address; a list names hosts by name")
	}

	if why := checkHost(host); why != "" {
		return "", errHost(why)
	}

	switch {
	case len(labels) < 2:
		return "", errHost("it is a single label; a list names a host by its full name")
	case slices.Contains(localSuffixes, labels[len(labels)-1]) || host == "home.arpa" ||
		strings.HasSuffix(host, ".home.arpa"):
		// A NAME NO RESOLVER IS ASKED: a browser answers localhost's names itself, and the
		// others are a local network's, never a site's.
		return "", errHost("it is a name of the local machine or network, which no site has")
	}

	for _, label := range labels {
		if strings.HasPrefix(label, "xn--") && !punycodeLabel(label) {
			return "", errHost("it holds a punycode label that is not the canonical encoding of lower-case letters, " +
				"digits and marks")
		}
	}

	return host, nil
}

// localSuffixes are the last labels of names a browser or a local network answers, never a
// site: localhost's (RFC 6761), mDNS's (RFC 6762), the private-use internal, and localdomain,
// which a host's own name file commonly answers.
var localSuffixes = []string{"localhost", "local", "internal", "localdomain"}

// HostsWithin says every host of narrow is one of wide's. Both are as ParseAllowedHosts
// answers them.
func HostsWithin(narrow, wide []string) bool {
	if len(narrow) == 0 {
		// A LIST OF NOTHING IS WITHIN NOTHING: it is never a list.
		return false
	}

	for _, h := range narrow {
		if !slices.Contains(wide, h) {
			return false
		}
	}

	return true
}

// ErrHostsWiden is a list that names a host a list it must stay within does not.
var ErrHostsWiden = errors.New("application: the allowed hosts name a host outside the list they narrow")

// ErrHostsDisjoint is an application's list and a context's that name no host in common, so a
// session asking for none has none to run under. No change to the request mends it: the
// context's list is written once, and the application's is its operator's.
var ErrHostsDisjoint = errors.New("application: the application's list of allowed hosts and its context's " +
	"name no host in common")

// ContextAllowedHosts is the list a context is created with: asked, which must stay within
// the application's when it has one. Nil asked is no list of the context's own, and the
// context's sessions are held to the application's alone.
func ContextAllowedHosts(applicationHosts, asked []string) ([]string, error) {
	if err := listsOfSomething(applicationHosts, asked); err != nil {
		return nil, err
	}

	if asked != nil && applicationHosts != nil && !HostsWithin(asked, applicationHosts) {
		return nil, fmt.Errorf("%w: a context's list stays within its application's", ErrHostsWiden)
	}

	return asked, nil
}

// SessionAllowedHosts is the one list a session runs under, decided where it is created
// and kept with it: what it asked, held within its application's and its context's lists
// as they are then; or, when it asked for none, the hosts every list it is held to names
// (each list now, so an application's list narrowed after its context was made narrows
// the context's sessions too). Nil is no list: every public destination. A list of nothing
// is refused, never run as no list.
func SessionAllowedHosts(applicationHosts, contextHosts, asked []string) ([]string, error) {
	if err := listsOfSomething(applicationHosts, contextHosts, asked); err != nil {
		return nil, err
	}

	if asked != nil {
		switch {
		case applicationHosts != nil && !HostsWithin(asked, applicationHosts):
			return nil, fmt.Errorf("%w: a session's list stays within its application's", ErrHostsWiden)
		case contextHosts != nil && !HostsWithin(asked, contextHosts):
			return nil, fmt.Errorf("%w: a session's list stays within its context's", ErrHostsWiden)
		}

		return asked, nil
	}

	switch {
	case applicationHosts == nil:
		return contextHosts, nil
	case contextHosts == nil:
		return applicationHosts, nil
	}

	both := []string{}

	for _, h := range contextHosts {
		if slices.Contains(applicationHosts, h) {
			both = append(both, h)
		}
	}

	if len(both) == 0 {
		return nil, ErrHostsDisjoint
	}

	return both, nil
}

// ErrNoHostListed is a list of nothing, which is never read as no list.
var ErrNoHostListed = errors.New("application: an allowed-hosts list names no host; to admit every public " +
	"destination, name no list")

// listsOfSomething refuses a list of nothing among lists: nil is no list, and an empty one
// is never read as one.
func listsOfSomething(lists ...[]string) error {
	for _, l := range lists {
		if l != nil && len(l) == 0 {
			return ErrNoHostListed
		}
	}

	return nil
}
