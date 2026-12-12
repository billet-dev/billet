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
// connection it opened. A leaf: the standard library and microvmegress.
package browsergateway

import (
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

// Registry is the sessions the gateway knows, by their credentials' digests, and each one's open
// connections, which forgetting it closes.
type Registry struct {
	mu       sync.Mutex
	sessions map[[sha256.Size]byte]*session
}

type session struct {
	rule Rule
	// conns is each open connection's own cancel, which ends what it reaches out with too.
	conns map[net.Conn]context.CancelFunc
}

// NewRegistry is a registry knowing no session.
func NewRegistry() *Registry {
	return &Registry{sessions: map[[sha256.Size]byte]*session{}}
}

// Register makes the session cred names known, with rule; registering it again replaces its rule
// for the connections it opens after.
func (r *Registry) Register(cred microvmegress.Credential, rule Rule) error {
	key, err := cred.Digest()
	if err != nil {
		return fmt.Errorf("browsergateway: register a session: %w", err)
	}

	if err := checkRule(rule); err != nil {
		return err
	}

	rule.Hosts = slices.Clone(rule.Hosts)

	r.mu.Lock()
	defer r.mu.Unlock()

	if s, ok := r.sessions[key]; ok {
		s.rule = rule

		return nil
	}

	r.sessions[key] = &session{rule: rule, conns: map[net.Conn]context.CancelFunc{}}

	return nil
}

// Forget makes the session cred names unknown and ends every connection it holds, and what each
// reaches out with: whatever it had open ends now, a lookup or a dial under way included, and
// nothing it opens after is admitted.
func (r *Registry) Forget(cred microvmegress.Credential) {
	key, err := cred.Digest()
	if err != nil {
		return
	}

	// THE CONNECTIONS TAKEN UNDER THE LOCK, closed outside it: each one's own release takes the lock
	// as it ends.
	r.mu.Lock()

	// EACH ENDED BY ITS OWN CANCEL, which closes the connection and what it reaches out with
	// (handle's): one mechanism, at once, none waiting on another's close.
	var ends []context.CancelFunc

	if s := r.sessions[key]; s != nil {
		for _, cancel := range s.conns {
			ends = append(ends, cancel)
		}
	}

	delete(r.sessions, key)
	r.mu.Unlock()

	for _, cancel := range ends {
		cancel()
	}
}

// claim admits conn as a connection of the session cred names, ended by cancel when the session is
// forgotten, answering its rule and a release to call when conn ends; an unknown session, or one at
// its bound, is refused.
func (r *Registry) claim(cred microvmegress.Credential, conn net.Conn, cancel context.CancelFunc) (Rule, func(), error) {
	key, err := cred.Digest()
	if err != nil {
		return Rule{}, nil, err
	}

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
