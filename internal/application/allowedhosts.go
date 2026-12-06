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
		return nil, errors.New("application: an allowed-hosts list names no host; to admit every public " +
			"destination, name no list")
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
// and never an IP address. ASCII letters are lower-cased; anything else is refused, never
// mended, and the refusal says why without repeating what it was given.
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

	if why := checkHost(host); why != "" {
		return "", errHost(why)
	}

	labels := strings.Split(host, ".")

	// A NAME, NEVER AN ADDRESS: a host ending in a number is an IPv4 address to a browser,
	// in any spelling, and a list of names is resolved by billet's own resolver, which an
	// address would pass by.
	if endsInANumber(labels[len(labels)-1]) {
		return "", errHost("it is an IP address; a list names hosts by name")
	}

	if len(labels) < 2 {
		return "", errHost("it is a single label; a list names a host by its full name")
	}

	return host, nil
}

// HostsWithin says every host of narrow is one of wide's. Both are as ParseAllowedHosts
// answers them.
func HostsWithin(narrow, wide []string) bool {
	for _, h := range narrow {
		if !slices.Contains(wide, h) {
			return false
		}
	}

	return true
}

// ErrHostsWiden is a list that names a host a list it must stay within does not.
var ErrHostsWiden = errors.New("application: the allowed hosts name a host outside the list they narrow")

// ContextAllowedHosts is the list a context is created with: asked, which must stay within
// the application's when it has one. Nil asked is no list of the context's own, and the
// context's sessions are held to the application's alone.
func ContextAllowedHosts(applicationHosts, asked []string) ([]string, error) {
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
		return nil, fmt.Errorf("%w: no host is named both by the application's list and the context's",
			ErrHostsWiden)
	}

	return both, nil
}
