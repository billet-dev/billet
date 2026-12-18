// Package browsergateway is the deployment's gateway for managed browser sessions (ADR-057,
// #1031): the one place a Lambda MicroVM's session reaches out through. Each connection opens with
// a preamble naming a session by its proxy credential (microvmegress), which the gateway knows
// only once the session's node registered it; what follows is a browser's proxy traffic, an HTTP
// CONNECT or a plain request in absolute form, each judged alone: its name held to the session's
// list of allowed hosts before anything is resolved, resolved by the gateway itself, and admitted
// only to a public address that is none of the deployment's own nor any it denies, dialled as the
// address judged and never resolved again. A listed session's tunnel is admitted only once its
// TLS server name is the name it was opened for (#1641). The gateway answers a refusal 403, never
// 407, so nothing ever asks the browser for a credential; and forgetting a session closes every
// connection it opened. A node registers its sessions over a Unix socket each end proves
// (ControlServer, Control). A leaf: the standard library, microvmegress and peercred.
package browsergateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"

	"github.com/billet-dev/billet/internal/microvmegress"
)

// Rule is what a session may reach: Hosts, the exact names its list allows (lower case, never a
// wildcard or an address), or every public host when Hosts is nil.
type Rule struct {
	Hosts []string
}

// listed is whether the rule holds the session to a list.
func (r Rule) listed() bool { return r.Hosts != nil }

// allows is whether the rule admits name, a host name as a request named it.
func (r Rule) allows(name string) bool {
	return !r.listed() || slices.Contains(r.Hosts, name)
}

// ErrRule is a rule the gateway will not register: a list naming nothing, or a name that is not
// one exact lower-case host name.
var ErrRule = errors.New("browsergateway: not a session's rule")

// maxConnsPerSession bounds the connections one session holds open at once.
const maxConnsPerSession = 256

// Digest is a session's proxy credential's SHA-256 (microvmegress.Credential.Digest): what the
// gateway knows a session by, holding no credential of any session's.
type Digest [sha256.Size]byte

// Registry is the sessions the gateway knows, by their credentials' digests, each held by the
// registrant that registered it (a node, by its control peer's uid, "uid:N"), and each one's open connections, which
// forgetting it closes.
type Registry struct {
	mu       sync.Mutex
	sessions map[Digest]*session
	// closing is each session a forget is ending, by its digest, until its connections are closed:
	// a second forget of it, the keeper's beside a destroy's, waits for the first rather than
	// answering at once that nothing is held, so no forget answers before the session's are closed.
	closing map[Digest]*closingSession
}

// closingSession is a session being forgotten: whose it was, and done, closed once its connections
// are.
type closingSession struct {
	registrant string
	done       chan struct{}
}

type session struct {
	registrant string
	rule       Rule
	// conns is each open connection's own cancel, which ends what it reaches out with too.
	conns map[net.Conn]context.CancelFunc
}

// NewRegistry is a registry knowing no session.
func NewRegistry() *Registry {
	return &Registry{sessions: map[Digest]*session{}}
}

// ErrRegistrant is a registration another registrant holds, or one with no registrant: a node
// registers, replaces and forgets only its own sessions.
var ErrRegistrant = errors.New("browsergateway: a session another registrant holds")

// Register makes the session d names known as registrant's, with rule. Registering it again with
// another rule replaces it and ends every connection the session holds, each closed before
// Register returns, so none carries on under the rule it no longer has; with the same rule it
// changes nothing.
func (r *Registry) Register(registrant string, d Digest, rule Rule) error {
	if registrant == "" {
		return fmt.Errorf("%w: no registrant", ErrRegistrant)
	}

	if err := checkRule(rule); err != nil {
		return err
	}

	rule.Hosts = slices.Clone(rule.Hosts)

	ends, err := r.register(registrant, d, rule)

	// ENDED OUTSIDE THE LOCK, which each connection's release takes, AND CLOSED HERE before Register
	// returns: a cancel's close runs on a goroutine of its own, after Register returned, and a
	// tunnel opened under the old list carried meanwhile (CI's run on main, 2026-12-13; 96 of 3,200
	// runs under -race and load), as Forget's did (#1957).
	for _, e := range ends {
		e.cancel()

		_ = e.conn.Close()
	}

	return err
}

// held is a connection a session holds, with its own cancel.
type held struct {
	conn   net.Conn
	cancel context.CancelFunc
}

// register is Register under the lock, answering the connections a changed rule ends.
func (r *Registry) register(registrant string, d Digest, rule Rule) ([]held, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessions[d]

	// A DIGEST ANOTHER REGISTRANT'S FORGET IS STILL CLOSING is theirs until it is closed: a node never
	// takes a session whose connections another's forget has not yet ended.
	if c := r.closing[d]; !ok && c != nil && c.registrant != registrant {
		return nil, ErrRegistrant
	}

	switch {
	case !ok:
		r.sessions[d] = &session{registrant: registrant, rule: rule, conns: map[net.Conn]context.CancelFunc{}}

		return nil, nil
	case s.registrant != registrant:
		return nil, ErrRegistrant
	case slices.Equal(s.rule.Hosts, rule.Hosts) && (s.rule.Hosts == nil) == (rule.Hosts == nil):
		return nil, nil
	}

	s.rule = rule

	ends := make([]held, 0, len(s.conns))
	for conn, cancel := range s.conns {
		ends = append(ends, held{conn: conn, cancel: cancel})
	}

	return ends, nil
}

// Registered is every session registrant holds, in its digests' order: what a node reads back
// after its own restart, to forget what it no longer runs (a gateway's restart leaves it empty, and
// the node registers again what it runs).
func (r *Registry) Registered(registrant string) []Digest {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out []Digest

	for d, s := range r.sessions {
		if s.registrant == registrant {
			out = append(out, d)
		}
	}

	slices.SortFunc(out, func(a, b Digest) int { return bytes.Compare(a[:], b[:]) })

	return out
}

// Held is how many sessions the gateway holds, every registrant's, those a forget is still ending
// among them, since their connections are open until it has: what a restart of the gateway would
// end.
func (r *Registry) Held() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	n := len(r.sessions)

	for d := range r.closing {
		if _, ok := r.sessions[d]; !ok {
			n++
		}
	}

	return n
}

// Forget makes registrant's session d names unknown and ends every connection it holds, and what
// each reaches out with: whatever it had open ends now, a lookup or a dial under way included, each
// connection closed before Forget returns, and nothing it opens after is admitted. A session
// another registrant holds is left as it is.
func (r *Registry) Forget(registrant string, d Digest) {
	// THE CONNECTIONS TAKEN UNDER THE LOCK, closed outside it: each one's own release takes the lock
	// as it ends.
	r.mu.Lock()

	if s := r.sessions[d]; s == nil || s.registrant != registrant {
		c := r.closing[d]
		r.mu.Unlock()

		// A FORGET OF THIS SESSION UNDER WAY, by this registrant: answered once it has closed.
		if c != nil && c.registrant == registrant {
			<-c.done
		}

		return
	}

	// EACH ENDED BY ITS OWN CANCEL, which closes what it reaches out with (handle's), AND CLOSED
	// HERE before Forget returns: a cancel's close runs on a goroutine of its own, after Forget
	// returned, and a tunnel carried meanwhile (CI's -race run, 2026-12-12). Closed, the
	// connection carries nothing more either way, its origin's answer having nowhere to go.
	ends := map[net.Conn]context.CancelFunc{}

	if s := r.sessions[d]; s != nil {
		for conn, cancel := range s.conns {
			ends[conn] = cancel
		}
	}

	delete(r.sessions, d)

	if r.closing == nil {
		r.closing = map[Digest]*closingSession{}
	}

	// A FORGET OF AN EARLIER SESSION OF THIS DIGEST STILL CLOSING (a registration landed between the
	// two) is waited for too, so this one answers only once every connection of the digest is closed.
	prev := r.closing[d]
	c := &closingSession{registrant: registrant, done: make(chan struct{})}
	r.closing[d] = c
	r.mu.Unlock()

	for conn, cancel := range ends {
		cancel()

		_ = conn.Close()
	}

	if prev != nil && prev.registrant == registrant {
		<-prev.done
	}

	r.mu.Lock()
	if r.closing[d] == c {
		delete(r.closing, d)
	}
	r.mu.Unlock()

	close(c.done)
}

// claim admits conn as a connection of the session cred names, ended by cancel when the session is
// forgotten, answering its rule and a release to call when conn ends; an unknown session, or one at
// its bound, is refused.
func (r *Registry) claim(cred microvmegress.Credential, conn net.Conn, cancel context.CancelFunc) (Rule, func(), error) {
	sum, err := cred.Digest()
	if err != nil {
		return Rule{}, nil, err
	}

	return r.claimDigest(Digest(sum), conn, cancel)
}

// claimDigest is claim for the session key names.
func (r *Registry) claimDigest(key Digest, conn net.Conn, cancel context.CancelFunc) (Rule, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	s, ok := r.sessions[key]

	switch {
	case !ok:
		return Rule{}, nil, errUnknownSession
	case len(s.conns) >= maxConnsPerSession:
		return Rule{}, nil, errTooManyConns
	}

	s.conns[conn] = cancel

	return s.rule, func() {
		r.mu.Lock()
		delete(s.conns, conn)
		r.mu.Unlock()
	}, nil
}

var (
	errUnknownSession = errors.New("browsergateway: no session the gateway knows")
	errTooManyConns   = errors.New("browsergateway: the session holds as many connections as it may")
)

// checkRule refuses a rule that is not one: a list naming nothing (nil is every public host, never
// an empty list), or a name that is not one exact, lower-case host name.
func checkRule(r Rule) error {
	if r.Hosts == nil {
		return nil
	}

	if len(r.Hosts) == 0 {
		return fmt.Errorf("%w: a list naming no host", ErrRule)
	}

	for _, h := range r.Hosts {
		if !hostName(h) {
			return fmt.Errorf("%w: a name that is not one exact host name", ErrRule)
		}
	}

	return nil
}

// hostName is whether h is a lower-case DNS name of letters, digits and hyphens, dot-separated,
// with no trailing dot: what a list of allowed hosts holds (application's grammar narrows it
// further; this is the gateway's own floor).
func hostName(h string) bool {
	if h == "" || len(h) > 253 || strings.HasSuffix(h, ".") {
		return false
	}

	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}

		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}

	return true
}
