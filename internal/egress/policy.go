package egress

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/config"
)

// Policy is what one guest may do: open, only watched, or listed; and a listed one may be
// public, every public destination.
type Policy struct {
	listed bool
	// public is a workspace's full egress (#1320): listed, and admitting every public
	// destination (workspacenet.PublicRanges) rather than a list.
	public bool
	// hosts is a browser session's list of allowed hosts (#1031): listed, its entries exact
	// names alone, compiled without GitHub's runner endpoints, which a session's own list must
	// not carry unseen.
	hosts bool
	// allow is the operator's entries as written, without the built-in ones, so a
	// restart compiles what the launch compiled under this binary's built-ins.
	allow    []string
	exact    map[string]struct{}
	below    []string
	prefixes []netip.Prefix
	// storage is the site storage network a guest carrying a credential home may
	// reach on Ceph's ports (#513), nil for none.
	storage []netip.Prefix
	// deny is the operator's own list of IPv4 networks no workspace reaches, whatever its
	// level or its list (#1320, server.workspaces.network.egress.deny), nil for none.
	deny []netip.Prefix
	// refuses is a bridge guest refused what a workspace is, whatever its list (#1454): the
	// internal ranges, the host's own networks, the node's own public addresses and deny. A
	// workspace is always refused them, and needs no flag.
	refuses bool
}

// MaxDeny bounds a workspace's deny list (config.MaxEgressDeny holds the same bound).
const MaxDeny = 64

// WithDeny is this listed policy refusing prefixes as well, whatever its list says: the
// operator's deny list (#1320). Listed only: an open guest is judged by nothing.
func (p *Policy) WithDeny(prefixes []netip.Prefix) (*Policy, error) {
	if !p.Listed() {
		return nil, errors.New("egress: a deny list is a listed guest's")
	}

	if len(prefixes) > MaxDeny {
		return nil, fmt.Errorf("egress: a deny list of %d networks, over the %d one may have", len(prefixes), MaxDeny)
	}

	for i, pr := range prefixes {
		if !pr.IsValid() || !pr.Addr().Is4() || pr != pr.Masked() {
			return nil, fmt.Errorf("egress: %s is not an IPv4 network", pr)
		}

		if slices.Contains(prefixes[:i], pr) {
			return nil, fmt.Errorf("egress: a deny list names %s twice", pr)
		}
	}

	if err := denyCoversStorage(prefixes, p.storage); err != nil {
		return nil, err
	}

	// A TOTAL ORDER, nested prefixes of one address by their length too, so the same list is one
	// Deny() however it was written: a browser session's fork is compared by it (#1469).
	q := *p
	q.deny = slices.Clone(prefixes)
	slices.SortFunc(q.deny, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}

		return a.Bits() - b.Bits()
	})

	return &q, nil
}

// Refusing is this listed policy refused what a workspace is, whatever its list, on a bridge
// guest too (#1454): an application's golden build, whose guest is on its node's bridge and not
// in a namespace of its own, since its forks are restored with its address. deny is the
// operator's deny list, which may be empty: the internal ranges, the host's own networks and
// the node's own public addresses are refused whatever it holds. A public policy may be refusing
// (a build at level full), never a session's hosts.
func (p *Policy) Refusing(deny []netip.Prefix) (*Policy, error) {
	if p.IsHosts() {
		return nil, errors.New("egress: a session's hosts are refused as a workspace's only on its own veth")
	}

	q, err := p.WithDeny(deny)
	if err != nil {
		return nil, err
	}

	q.refuses = true

	return q, nil
}

// Refuses says the policy is refused what a workspace is on a bridge guest (Refusing).
func (p *Policy) Refuses() bool { return p != nil && p.refuses }

// denyCoversStorage refuses a deny list that shares an address with a storage network: the
// storage network is reached on Ceph's ports before any refusal, so a deny list covering it
// would say a network is refused that a workspace with a home still reaches. Such a start is
// refused, naming both, rather than run reaching what its operator denied.
func denyCoversStorage(deny, storage []netip.Prefix) error {
	for _, d := range deny {
		for _, s := range storage {
			if d.Overlaps(s) {
				return &DenyCoversStorage{Deny: d, Storage: s}
			}
		}
	}

	return nil
}

// DenyCoversStorage is a workspace's start refused because the operator's deny list covers the
// storage network its owner's home is reached on (#1320, #1470): both are the operator's own
// configuration, so they are said whole.
type DenyCoversStorage struct {
	Deny, Storage netip.Prefix
}

func (e *DenyCoversStorage) Error() string {
	return fmt.Sprintf("egress: the deny list's %s covers %s, the storage network a workspace's home is reached "+
		"on; take it off the deny list or keep the home's storage elsewhere", e.Deny, e.Storage)
}

// Deny is the operator's deny list this policy refuses, nil for none.
func (p *Policy) Deny() []netip.Prefix {
	if p == nil {
		return nil
	}

	return slices.Clone(p.deny)
}

// Observe is the policy of a guest that may go anywhere and whose names are
// recorded.
func Observe() *Policy { return &Policy{} }

// Compile is the policy of a guest restricted to allow and
// config.GitHubRunnerEndpoints. An entry that cannot be read is an error, so a
// launch whose list arrived unreadable is refused and never runs open.
func Compile(allow []string) (*Policy, error) {
	p := &Policy{listed: true, allow: slices.Clone(allow), exact: map[string]struct{}{}}

	for _, raw := range append(config.GitHubRunnerEndpoints(), allow...) {
		entry, err := config.ParseEgressEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("egress: %w", err)
		}

		switch {
		case entry.Prefix.IsValid():
			p.prefixes = append(p.prefixes, entry.Prefix)
		case entry.Wildcard:
			p.below = append(p.below, "."+entry.Name)
		default:
			p.exact[entry.Name] = struct{}{}
		}
	}

	return p, nil
}

// MaxHosts bounds a session's list of allowed hosts (application.MaxAllowedHosts holds the
// same bound).
const MaxHosts = 64

// CompileHosts is the policy of a browser session restricted to hosts (#1031): listed, each
// entry an exact DNS name, and nothing else (no GitHub endpoint, no wildcard, no address). An
// entry that is not one, an empty list, a host named twice or more than MaxHosts is an error,
// so a start whose list arrived unreadable is refused and never runs open.
func CompileHosts(hosts []string) (*Policy, error) {
	switch {
	case len(hosts) == 0:
		return nil, errors.New("egress: a session's list of allowed hosts names no host")
	case len(hosts) > MaxHosts:
		return nil, fmt.Errorf("egress: a session's list of %d allowed hosts, over the %d one may have", len(hosts),
			MaxHosts)
	}

	p := &Policy{listed: true, hosts: true, allow: slices.Clone(hosts), exact: map[string]struct{}{}}

	for i, raw := range hosts {
		entry, err := config.ParseEgressEntry(raw)

		// AN EXACT NAME IS ITS OWN NAME, AS WRITTEN: an address reads with none, a wildcard with the
		// name below its star, and upper case lower-cased, so each differs from what was written.
		switch {
		case err != nil:
			return nil, fmt.Errorf("egress: allowed host %d: %w", i+1, err)
		case entry.Name != raw:
			return nil, fmt.Errorf("egress: allowed host %d is not an exact lower-case DNS name", i+1)
		}

		if _, twice := p.exact[entry.Name]; twice {
			return nil, fmt.Errorf("egress: allowed host %d names a host named before it", i+1)
		}

		p.exact[entry.Name] = struct{}{}
	}

	return p, nil
}

// Public is the policy of a workspace whose egress is full (#1320): LISTED, so its rules are
// put back after a restart or a flush, it reaches its credential home's storage as a list
// does, and every internal range, the host and its other guests stay refused by the rules
// every workspace has; and admitting every public destination (workspacenet.PublicRanges,
// read from the host's own networks at every install) rather than a list. Its resolver
// answers every name and records it, and outside resolvers stay refused.
func Public() *Policy { return &Policy{listed: true, public: true, exact: map[string]struct{}{}} }

// Listed reports whether the guest is restricted.
func (p *Policy) Listed() bool { return p != nil && p.listed }

// IsPublic reports whether the guest's list is every public destination.
func (p *Policy) IsPublic() bool { return p != nil && p.public }

// IsHosts reports whether the guest's list is a browser session's allowed hosts (#1031).
func (p *Policy) IsHosts() bool { return p != nil && p.hosts }

// Hosts is a browser session's allowed hosts, sorted, nil for any other policy.
func (p *Policy) Hosts() []string {
	if !p.IsHosts() {
		return nil
	}

	out := slices.Clone(p.allow)
	slices.Sort(out)

	return out
}

// Same says p and q admit the same: both open, or both listed alike (public, a session's hosts
// or a list) with the same entries, deny list, refusal and storage networks. Nil is never the same as
// anything.
func (p *Policy) Same(q *Policy) bool {
	if p == nil || q == nil {
		return false
	}

	sorted := func(s []string) []string {
		out := slices.Clone(s)
		slices.Sort(out)

		return out
	}

	return p.listed == q.listed && p.public == q.public && p.hosts == q.hosts && p.refuses == q.refuses &&
		slices.Equal(sorted(p.allow), sorted(q.allow)) && slices.Equal(p.Deny(), q.Deny()) &&
		slices.Equal(p.Storage(), q.Storage())
}

// AllowsName reports whether a listed guest may resolve name, which is lower
// case with no terminal dot (see readQuestion). An open guest may resolve any, and so
// may a public one.
func (p *Policy) AllowsName(name string) bool {
	if !p.Listed() || p.public {
		return true
	}

	if _, ok := p.exact[name]; ok {
		return true
	}

	for _, suffix := range p.below {
		if len(name) > len(suffix) && strings.HasSuffix(name, suffix) {
			return true
		}
	}

	return false
}

// WithStorage is this listed policy with reach to the site's Ceph public network on
// Ceph's ports, for a guest that mounts its owner's credential home (#513).
//
// LISTED ONLY. A workspace's egress is an allowlist (ADR-017), and a listed guest's
// rules are the ones a node puts back after a restart or a flush and keeps watching;
// an open guest's are taken off when its node restarts, which would cut its home.
//
// Overlapping prefixes are merged, because nft refuses an interval set whose members
// overlap.
func (p *Policy) WithStorage(prefixes []netip.Prefix) (*Policy, error) {
	if !p.Listed() {
		return nil, errors.New("egress: a storage network is reached only by a listed guest")
	}

	if len(prefixes) == 0 {
		return nil, errors.New("egress: a storage network needs at least one prefix")
	}

	for _, pr := range prefixes {
		if !pr.IsValid() || !pr.Addr().Is4() || pr != pr.Masked() {
			return nil, fmt.Errorf("egress: %s is not an IPv4 network", pr)
		}
	}

	merged := slices.Clone(prefixes)
	slices.SortFunc(merged, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })

	var keep []netip.Prefix

	for _, pr := range merged {
		if !slices.ContainsFunc(keep, func(k netip.Prefix) bool { return k.Contains(pr.Addr()) }) {
			keep = append(keep, pr)
		}
	}

	slices.SortFunc(keep, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })

	if err := denyCoversStorage(p.deny, keep); err != nil {
		return nil, err
	}

	q := *p
	q.storage = keep

	return &q, nil
}

// Storage is the storage network this policy reaches, nil for none.
func (p *Policy) Storage() []netip.Prefix {
	if p == nil {
		return nil
	}

	return slices.Clone(p.storage)
}

// ReachesStorage answers whether a guest under this policy reaches every one of
// addrs: each inside its storage network and on one of Ceph's ports. A home whose
// monitors it does not reach is refused before a guest is launched to fail its mount.
func (p *Policy) ReachesStorage(addrs []netip.AddrPort) bool {
	if p == nil || len(p.storage) == 0 || len(addrs) == 0 {
		return false
	}

	for _, a := range addrs {
		inside := slices.ContainsFunc(p.storage, func(pr netip.Prefix) bool { return pr.Contains(a.Addr()) })
		if !inside || !StoragePort(a.Port()) {
			return false
		}
	}

	return true
}

// StoragePort answers whether port is one of Ceph's: the monitors' msgr2 and msgr1
// ports, and the range every OSD and MDS binds in by default (ms_bind_port_min to
// ms_bind_port_max).
func StoragePort(port uint16) bool {
	return port == 3300 || port == 6789 || (port >= 6800 && port <= 7568)
}
