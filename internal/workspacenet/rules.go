package workspacenet

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The tables this package keeps. The host's two are billet's own, so the host role's
// reload of its guard, which deletes and recreates its tables, never touches them; the
// namespace's is the only table in a namespace nothing else configures.
const (
	hostTable      = "inet billet_workspace"
	hostNATTable   = "ip billet_workspace_nat"
	namespaceTable = "inet billet_ws"
)

// internalRanges are the IPv4 ranges no workspace opens a connection into: private
// (RFC 1918), shared (RFC 6598) and link-local, where a cloud's metadata service is. They
// are the host role's own defaults for what its guard refuses a bridge guest
// (billet_guest_denied_ipv4); an operator's change to that variable does not reach a
// workspace, which these rules judge. IPv6 never leaves a workspace at all.
var internalRanges = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}

// A guest's route by the main table (#2088): every packet a guest in a namespace of its own sends
// leaves its namespace under its veth's own address in the workspace range (NamespaceScript's
// masquerade), and the host drops any other source a veth forwards (HostScript), so the host's two
// policy rules route a packet from that range by the main table
// (RoutePref), or nowhere (UnreachablePref), ahead of any VPN's: by source, in the kernel, with nothing
// of nftables between, so no flush, reload or restart of a firewall can make a guest's packet skip them.
// The host's own packets from a veth's address, its resolver's answers and DHCP, are main's anyway, and
// a reply to a guest is to the range, never from it. THE RULES CARRY RouteProtocol, so a rule is billet's
// only by it, and a delete, which the kernel matches on it (measured on kernel 7.0, 2026-12-14), never
// takes another manager's rule at the same priority.
const (
	RouteProtocol   = 177
	RoutePref       = 98
	UnreachablePref = 99
)

// RouteLookupArgs and RouteUnreachableArgs are ip's words for billet's two policy rules for the
// workspace range pool, after "rule add" or "rule del" (#2088): a packet from pool looked up in the main
// table, and one main cannot route answered unreachable, so it is never handed to another table; each
// carrying RouteProtocol.
func RouteLookupArgs(pool netip.Prefix) []string {
	return []string{"priority", strconv.Itoa(RoutePref), "from", pool.Masked().String(), "lookup", "main",
		"protocol", strconv.Itoa(RouteProtocol)}
}

// RouteUnreachableArgs is RouteLookupArgs' unreachable rule.
func RouteUnreachableArgs(pool netip.Prefix) []string {
	return []string{"priority", strconv.Itoa(UnreachablePref), "from", pool.Masked().String(), "unreachable",
		"protocol", strconv.Itoa(RouteProtocol)}
}

// A guest bridge's forwarded packets are routed by main or nowhere by two rules of billet's at
// BridgePref and BridgeUnreachablePref, keyed on the bridge as their input device (GHSA-7m25): after
// the workspace range's own (RoutePref, UnreachablePref), which select a source no bridge guest
// carries, and ahead of any VPN's. They carry RouteProtocol, so they are told from an operator's
// identical rules, which the kernel keeps beside them (measured: iproute2 6.1, kernel 7.0, 2026-12-14).
const (
	BridgePref            = 100
	BridgeUnreachablePref = 101
)

// BridgeLookupArgs is `ip rule add`'s words for the rule that routes what bridge forwards by main.
func BridgeLookupArgs(bridge string) []string {
	return []string{"priority", strconv.Itoa(BridgePref), "iif", bridge, "lookup", "main",
		"protocol", strconv.Itoa(RouteProtocol)}
}

// BridgeUnreachableArgs is `ip rule add`'s words for the rule that answers unreachable what main does
// not route of what bridge forwards.
func BridgeUnreachableArgs(bridge string) []string {
	return []string{"priority", strconv.Itoa(BridgeUnreachablePref), "iif", bridge, "unreachable",
		"protocol", strconv.Itoa(RouteProtocol)}
}

// InternalRanges is internalRanges for the egress package, which refuses them in a
// workspace's own chain too. A copy, so a caller cannot change what the host refuses.
func InternalRanges() []string { return slices.Clone(internalRanges) }

// HostRules is what the host's rules around every workspace are made from.
type HostRules struct {
	// Pool is node.firecracker.workspace_network.
	Pool netip.Prefix
	// StorageMark is the egress package's StorageMark, given because this package imports
	// none of billet's but config.
	StorageMark uint32
	// GuestMarkBase and GuestMarkMask are the egress package's guest marks (#1641): a connection
	// its redirect sent to the host carries one, and the host's input admits it, a listed browser
	// session's intercepted TCP as well as its DNS. A zero mask admits no such connection.
	GuestMarkBase, GuestMarkMask uint32
	// GuestNets are the node's bridges' subnets, which no workspace enters.
	GuestNets []netip.Prefix
	// OnLink is every network the host is on, its interfaces' and its link routes', refused
	// beside the internal ranges (#1320): a workspace's own chain refuses them too, but these
	// hold while that chain does not, a recovery that left it open among them.
	OnLink []netip.Prefix
	// Own is the node's own public addresses, each a /32 (#1437), refused in a chain of their own
	// with no storage mark's exception (#1510), which OwnScript writes alone when the host's other
	// networks cannot be read.
	Own []netip.Prefix
	// Tunnels refuses a workspace veth's guest any way out but an Ethernet device (#2088): given while
	// guests are routed by main, and while any guest's own chain may still be narrowed to main's
	// networks, so a policy rule removed by hand drops a guest's packet at a tunnel rather than lend it
	// the host's identity.
	Tunnels bool
}

// ifaceRe keeps what is rendered into a script to what is safe there: a device name
// billet chose, checked against a shape rather than trusted to be careful.
var ifaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

// Binding is what a workspace's namespace's rules are made from.
type Binding struct {
	// Guest is the guest's tap inside the namespace.
	Guest string
	// Gateway is the guest's gateway and its subnet, the golden's, which the tap
	// carries: the guest resumes with its routes pointing at it.
	Gateway netip.Prefix
	// Resolver is the host's end of the veth, where the guest's DNS to its gateway is
	// sent: the egress package's resolver for this workspace answers there.
	Resolver netip.Addr
	// PreviewPorts are the guest's TCP ports a connection the node opens may reach.
	PreviewPorts []uint16
	// Held keeps the guest from everything beyond its namespace, its resolver among it:
	// a restored fork before it is proved unique and released runs its golden's services,
	// and nothing of them reaches anywhere (#938, #1070); a resume's guest, held at its
	// barrier, is let out once its resume opens it for what it hands it (#514). Its DHCP and
	// the node's connections to its preview ports are inside the namespace, and are unchanged.
	Held bool
	// Home admits the guest's NFS to its gateway's HomePort, where the node's tunnel to its
	// owner's EFS home listens (#1178), and only once it is not Held: a held fork's
	// golden services reach no home.
	Home bool
	// Service admits the guest's TCP to its gateway's Service port, where the node's
	// forwarder to its guest-facing service listens for a runner's fork (#939), and only once
	// it is not Held. Zero admits none. ServiceAddr is the address the guest's metadata names
	// the service by, when it is another of the host's than the gateway (the node's one service
	// address, on the trusted bridge, while an untrusted tier's golden is built behind the
	// untrusted one): the guest's TCP to it on the service's port is sent to that forwarder, as a
	// mirror's is. Invalid for one on the gateway.
	Service     uint16
	ServiceAddr netip.Addr
	// Mirrors admits the guest's TCP to each mirror's port on its gateway, where the node's
	// forwarder to that mirror listens for a runner's fork (#939), and only once it is not
	// Held; and sends what it opens to a mirror on another address there too, so it never
	// leaves the namespace.
	Mirrors []Mirror
}

// Mirror is a registry mirror a runner's fork reaches through its gateway (#939): the address
// its metadata names it by and its port, which the node's forwarder listens on at the gateway
// and carries to that address and port in the host's namespace.
type Mirror struct {
	Addr netip.Addr
	Port uint16
}

// HomePort is where a workspace's guest mounts its EFS home, on its gateway.
const HomePort = 2049

// ReservedService reports whether port cannot be a guest's service port: no port, or one
// the namespace answers on its gateway itself (DNS, DHCP) or a home's.
func ReservedService(port uint16) bool {
	return port == 0 || port == 53 || port == 67 || port == HomePort
}

// Check refuses a binding that would not render into the rules it names.
func (b Binding) Check() error {
	switch {
	case !ifaceRe.MatchString(b.Guest):
		return fmt.Errorf("workspacenet: %q cannot name a guest's device", b.Guest)
	case !b.Gateway.IsValid() || !b.Gateway.Addr().Is4() || b.Gateway.Bits() >= 31:
		return fmt.Errorf("workspacenet: %s is not an IPv4 gateway with room for a guest", b.Gateway)
	case !b.Resolver.IsValid() || !b.Resolver.Is4():
		return fmt.Errorf("workspacenet: %s is not an IPv4 resolver", b.Resolver)
	case slices.Contains(b.PreviewPorts, 0):
		return errors.New("workspacenet: preview port 0")
	case b.Service != 0 && ReservedService(b.Service):
		return fmt.Errorf("workspacenet: the guest's service port %d is a home's or the namespace's own", b.Service)
	case b.ServiceAddr.IsValid() && b.Service == 0:
		return errors.New("workspacenet: the guest's service is named on an address with no port")
	case b.ServiceAddr.IsValid() && !b.ServiceAddr.Is4():
		return fmt.Errorf("workspacenet: %s is not an IPv4 address of the guest's service", b.ServiceAddr)
	case b.ServiceAddr.IsValid() && b.ServiceAddr != b.Gateway.Addr() && b.Gateway.Masked().Contains(b.ServiceAddr):
		// ON THE GUEST'S OWN LINK the guest asks its neighbours for it, and nothing in the namespace
		// would answer: only its gateway, or an address it routes to, is carried.
		return fmt.Errorf("workspacenet: the guest's service %s is on its own link and not its gateway", b.ServiceAddr)
	}

	ports := map[uint16]bool{b.Service: b.Service != 0}

	for _, m := range b.Mirrors {
		switch {
		case !m.Addr.IsValid() || !m.Addr.Is4():
			return fmt.Errorf("workspacenet: %s is not an IPv4 mirror", m.Addr)
		case m.Addr != b.Gateway.Addr() && b.Gateway.Masked().Contains(m.Addr):
			// ON THE GUEST'S OWN LINK the guest asks its neighbours for it, and nothing in the
			// namespace would answer: only its gateway, or an address it routes to, is carried.
			return fmt.Errorf("workspacenet: the mirror %s is on the guest's own link and not its gateway", m.Addr)
		case ReservedService(m.Port):
			return fmt.Errorf("workspacenet: the mirror's port %d is a home's or the namespace's own", m.Port)
		case ports[m.Port]:
			return fmt.Errorf("workspacenet: the mirror's port %d is the service's or another mirror's", m.Port)
		}

		ports[m.Port] = true
	}

	return nil
}

// NamespaceScript is the namespace's rules, in one transaction over a table that holds
// nothing else. RUN AGAIN IT REPAIRS THEM: the table is flushed first, which empties
// every chain and set it holds, and a set and its chains are then made what they
// should be.
//
// WHAT ENTERS AND LEAVES THE GUEST'S TAP, in this order:
//
//   - DNS the guest sends its gateway goes to the host's end of the veth, where its
//     resolver answers: the gateway is the golden's, which nothing in the namespace
//     serves.
//   - What the guest sends anywhere else leaves through the veth, under the address
//     of the namespace's end, and the host's rules on that veth decide where it may go.
//   - Nothing new reaches the guest through the veth: only replies to what it sent.
//   - The namespace itself answers the guest's DHCP and nothing else it sends there, but
//     for a released guest's NFS to its gateway when it has a home, which the node's
//     tunnel listens for, and a released runner's fork's TCP to its gateway's service
//     port and its mirrors' ports, which the node's forwarders listen for; its TCP to a
//     mirror on another of the host's addresses is sent to that forwarder too.
//   - A connection opened in the namespace (the node's, which alone can enter it)
//     reaches the guest only on a preview port, and the namespace's DHCP replies
//     reach it; every other new connection toward the guest is dropped.
//
// IPv6 IS OFF IN THE NAMESPACE, and the forward and input chains drop what they do not
// admit whatever its family, so nothing here depends on that.
func NamespaceScript(b Binding) (string, error) {
	if err := b.Check(); err != nil {
		return "", err
	}

	var s strings.Builder

	line := func(format string, args ...any) { fmt.Fprintf(&s, format+"\n", args...) }
	rule := func(chain, format string, args ...any) {
		line("add rule %s %s %s", namespaceTable, chain, fmt.Sprintf(format, args...))
	}
	guest := strconv.Quote(b.Guest)
	uplink := strconv.Quote(Uplink)

	line("add table %s", namespaceTable)
	line("flush table %s", namespaceTable)
	line("add set %s previews { type inet_service; }", namespaceTable)

	if len(b.PreviewPorts) > 0 {
		ports := make([]string, 0, len(b.PreviewPorts))
		for _, p := range b.PreviewPorts {
			ports = append(ports, strconv.Itoa(int(p)))
		}

		line("add element %s previews { %s }", namespaceTable, strings.Join(ports, ", "))
	}

	line("add chain %s prerouting { type nat hook prerouting priority dstnat; policy accept; }", namespaceTable)
	rule("prerouting", "iifname %s ip daddr %s meta l4proto { tcp, udp } th dport 53 dnat ip to %s:53",
		guest, b.Gateway.Addr(), b.Resolver)

	// THE GUEST SERVICE AND A MIRROR ON ANOTHER ADDRESS OF THE HOST are carried by their forwarders
	// on the gateway as ones on the gateway are: what the guest opens to them never leaves the
	// namespace, and the input chain below admits them only once the guest is released.
	if b.ServiceAddr.IsValid() && b.ServiceAddr != b.Gateway.Addr() {
		rule("prerouting", "iifname %s ip daddr %s tcp dport %d dnat ip to %s:%d", guest, b.ServiceAddr, b.Service,
			b.Gateway.Addr(), b.Service)
	}

	for _, m := range b.Mirrors {
		if m.Addr != b.Gateway.Addr() {
			rule("prerouting", "iifname %s ip daddr %s tcp dport %d dnat ip to %s:%d", guest, m.Addr, m.Port,
				b.Gateway.Addr(), m.Port)
		}
	}

	line("add chain %s postrouting { type nat hook postrouting priority srcnat; policy accept; }", namespaceTable)
	rule("postrouting", "oifname %s masquerade", uplink)

	line("add chain %s forward { type filter hook forward priority filter; policy drop; }", namespaceTable)
	// NOTHING CONNTRACK CANNOT TRACK LEAVES (#2088): it NATs no packet it judges invalid (a SYN with a FIN,
	// a segment out of its window), which would leave by the uplink with whatever source the guest wrote,
	// past the host's rules that route the workspace range by main. Here, in the namespace's own table,
	// no flush of the host's tables takes it away.
	rule("forward", "ct state invalid counter drop")

	// THE GUEST'S ONLY WAY OUT, ITS RESOLVER'S INCLUDED, and none while it is held: not
	// even a flow a namespace's earlier rules admitted.
	if !b.Held {
		rule("forward", "ct state established,related accept")
		rule("forward", "iifname %s oifname %s accept", guest, uplink)
	}

	line("add chain %s input { type filter hook input priority filter; policy drop; }", namespaceTable)
	rule("input", `iifname "lo" accept`)
	rule("input", "ct state established,related accept")
	rule("input", "iifname %s udp sport 68 udp dport 67 accept", guest)

	// ITS HOME, TO THE TUNNEL'S LISTENER ON THE GATEWAY, and nothing else of the namespace;
	// the tunnel takes only a reserved source port, which only root in the guest binds.
	if b.Home && !b.Held {
		rule("input", "iifname %s ip daddr %s tcp dport %d ct state new accept", guest, b.Gateway.Addr(), HomePort)
	}

	// A RUNNER'S FORK, TO THE FORWARDER ON THE GATEWAY, which carries it to the node's
	// guest-facing service in the host's namespace: the one port that service listens on.
	if b.Service != 0 && !b.Held {
		rule("input", "iifname %s ip daddr %s tcp dport %d ct state new accept", guest, b.Gateway.Addr(), b.Service)
	}

	// AND TO EACH MIRROR'S FORWARDER THERE, on the mirror's own port.
	if !b.Held {
		for _, m := range b.Mirrors {
			rule("input", "iifname %s ip daddr %s tcp dport %d ct state new accept", guest, b.Gateway.Addr(), m.Port)
		}
	}

	line("add chain %s output { type filter hook output priority filter; policy accept; }", namespaceTable)
	// COUNTED, AND FIRST, so the namespace says whether its guest has been answered: the
	// reply to a renewal sent to the gateway is an established connection's, which the
	// next rule would otherwise take uncounted (measured with a real fork, 2026-11-30).
	rule("output", "oifname %s udp sport 67 udp dport 68 counter accept", guest)
	rule("output", "oifname %s ct state established,related accept", guest)
	rule("output", "oifname %s tcp dport @previews ct state new accept", guest)
	rule("output", "oifname %s drop", guest)

	return s.String(), nil
}

// HostScript is the host's rules around every workspace, in one transaction: each base
// chain holds only the rules here, so flushing it and adding them back leaves no moment
// without them, and running it again changes nothing but its counters, which start again
// from zero: the node runs it at every workspace launch and every sweep with one running,
// so a count read from them is a count since the last of those, never a total.
//
// THE HOST REFUSES EVERY NEW CONNECTION TOWARD A WORKSPACE, from another workspace, from
// the physical network and from the host's own processes alike: a workspace is reached
// only by a connection opened inside its own namespace. A workspace reaches the host only
// through its resolver, whose redirect the egress package makes; and what leaves for
// anywhere else leaves under the host's address.
//
// AND NO WORKSPACE SENDS A PACKET INTO AN INTERNAL RANGE, whatever its list names: the
// host role's guard refuses a bridge guest's forwarded packets to them whatever its list
// says, and the guard judges bridges, not a veth, so these rules refuse them for a
// workspace (internalRanges). EVERY PACKET, NOT ONLY A NEW CONNECTION'S: one opened
// before these rules were in force, by an earlier build or after a flush, is ended by
// them too. Nothing a workspace needs goes there: its resolver is the host's input, its
// DHCP and the relay are inside its namespace, and nothing internal opens one toward it.
//
// BUT ITS STORAGE NETWORK, by storageMark (the egress package's StorageMark, given here
// because this package imports none of billet's but config): the guest's own chain sets
// it only on a packet to its storage network on Ceph's ports, and a guest cannot set a
// packet's mark. Such a packet passes the internal ranges' refusal, and reaches a daemon
// on this host past the input chain's, but never one in guestNets or the range.
//
// THE MASQUERADE IS KEYED ON THE RANGE, and a workspace's veth is never its way out.
//
// AND A GUEST ROUTED BY MAIN (RouteLookupArgs, #2088) leaves by the main table's routes or not at
// all, so a VPN that routes the host's own traffic by a table of its own (WARP's, a tailnet's) never
// carries it under the host's identity, and its table is no network of the host's to refuse.
func HostScript(r HostRules) (string, error) {
	pool, storageMark, guestNets := r.Pool, r.StorageMark, r.GuestNets

	if !pool.IsValid() || !pool.Addr().Is4() || pool.Masked() != pool {
		return "", fmt.Errorf("workspacenet: %s is not an IPv4 range", pool)
	}

	// EVERY GUEST NETWORK, the range and the node's bridges, which no packet from a
	// workspace enters, the storage mark's included: a storage network wide enough to
	// cover one would otherwise carry a workspace to a job's guest or to another
	// workspace's veth on Ceph's ports, and the role's guard, which excludes them for a
	// bridge guest, judges no veth.
	guests := []string{pool.String()}

	for _, n := range guestNets {
		if !n.IsValid() || !n.Addr().Is4() {
			return "", fmt.Errorf("workspacenet: %s is not an IPv4 guest network", n)
		}

		guests = append(guests, n.Masked().String())
	}

	// THE INTERNAL RANGES AND EVERY NETWORK THE HOST IS ON, each once: a public LAN is the host's
	// neighbours, not the internet, and this holds whatever a workspace's own chain does.
	refused, err := RefusedRanges(r.OnLink, nil)
	if err != nil {
		return "", fmt.Errorf("workspacenet: the host's networks: %w", err)
	}

	refusedSet := make([]string, 0, len(refused))
	for _, p := range refused {
		refusedSet = append(refusedSet, p.String())
	}

	guestSet := strings.Join(guests, ", ")
	links := strconv.Quote(LinkPrefix + "*")

	var s strings.Builder

	line := func(format string, args ...any) { fmt.Fprintf(&s, format+"\n", args...) }
	chain := func(table, name, spec string) {
		line("add chain %s %s { %s }", table, name, spec)
		line("flush chain %s %s", table, name)
	}

	line("add table %s", hostTable)

	// WHAT EVERY WORKSPACE IS REFUSED, IN A SET OF ITS OWN (#2094), so what is in force can be read back by
	// its content, not only counted: one rule refuses it whatever it holds. Written whole every time, in
	// the transaction that writes the rule.
	line("add set %s %s { type ipv4_addr; flags interval; }", hostTable, hostRefusedSet)
	line("flush set %s %s", hostTable, hostRefusedSet)
	line("add element %s %s { %s }", hostTable, hostRefusedSet, strings.Join(refusedSet, ", "))

	chain(hostTable, "forward", "type filter hook forward priority filter; policy accept;")

	// NO WAY OUT BUT AN ETHERNET DEVICE while guests are routed by main, or one's own chain may still be
	// narrowed to main's networks: a tunnel (a tun, WireGuard) is ARPHRD_NONE, so a policy rule removed
	// between two sweeps, which would hand a guest's packet to a VPN's table, drops it rather than lend the
	// host's identity (measured on kernel 7.0, 2026-12-14). AN ETHERNET-TYPE VPN (a TAP) OR POLICY IPSEC IS
	// NOT TOLD APART by this, and is no exit a guest routed by main is promised.
	if r.Tunnels {
		line("add rule %s forward iifname %s meta oiftype != ether counter drop", hostTable, links)
	}

	// NOTHING FORWARDED FROM A WORKSPACE VETH BUT FROM THE RANGE (#2088): the namespace's masquerade puts
	// every packet it forwards under its veth's address, but conntrack NATs no packet it judges invalid (a
	// SYN with a FIN, a segment out of its window), which would leave with whatever source the guest wrote,
	// past the policy rules that route the range by main and the host's masquerade alike. Whatever the
	// routing, a source outside the range is no guest's.
	line("add rule %s forward iifname %s ip saddr != %s counter drop", hostTable, links, pool)
	line("add rule %s forward iifname %s oifname %s counter drop", hostTable, links, links)
	line("add rule %s forward oifname %s ct state new counter drop", hostTable, links)
	line("add rule %s forward iifname %s ip daddr { %s } counter drop", hostTable, links, guestSet)
	line("add rule %s forward iifname %s meta mark != %#x ip daddr @%s counter drop", hostTable, links,
		storageMark, hostRefusedSet)
	chain(hostTable, "input", "type filter hook input priority filter; policy accept;")
	line("add rule %s input iifname %s ct status dnat ct original proto-dst 53 accept", hostTable, links)

	// WHAT EGRESS'S REDIRECT MARKED, and only that: a guest cannot set a connection's mark, and
	// the redirect stamps its owner's on what it sends here.
	if r.GuestMarkMask != 0 {
		line("add rule %s input iifname %s ct status dnat ct mark and %#x == %#x accept", hostTable, links,
			r.GuestMarkMask, r.GuestMarkBase&r.GuestMarkMask)
	}
	line("add rule %s input iifname %s meta mark %#x ip daddr != { %s } accept", hostTable, links, storageMark,
		guestSet)
	line("add rule %s input iifname %s counter drop", hostTable, links)
	chain(hostTable, "output", "type filter hook output priority filter; policy accept;")
	line("add rule %s output oifname %s ct state new counter drop", hostTable, links)
	line("add table %s", hostNATTable)
	chain(hostNATTable, "postrouting", "type nat hook postrouting priority srcnat; policy accept;")
	line("add rule %s postrouting ip saddr %s oifname != %s masquerade", hostNATTable, pool, links)

	own, err := OwnScript(r.Own)
	if err != nil {
		return "", err
	}

	return s.String() + own, nil
}

// OwnScript is the host's refusal of the node's own public addresses to every workspace (#1510), in a
// chain of its own on the forward hook, so it is written alone, needing nothing of the host's networks,
// when those cannot be read, and proved by its count. NO STORAGE MARK PASSES IT: a storage network that
// holds the node's own address is refused before it reaches the mark's exception in the forward
// chain, as a workspace's own chain refuses it before its storage network. With no address it holds
// no rule. A drop in one base chain cannot be overruled by another's accept, so the two chains' order
// on the hook decides nothing.
func OwnScript(own []netip.Prefix) (string, error) {
	nets := make([]string, 0, len(own))

	for _, p := range own {
		if !p.IsValid() || !p.Addr().Is4() || p.Bits() != 32 {
			return "", fmt.Errorf("workspacenet: an own address must be an IPv4 /32, not %s", p)
		}

		nets = append(nets, p.String())
	}

	var s strings.Builder

	fmt.Fprintf(&s, "add table %s\n", hostTable)
	fmt.Fprintf(&s, "add chain %s own { type filter hook forward priority filter; policy accept; }\n", hostTable)
	fmt.Fprintf(&s, "flush chain %s own\n", hostTable)

	if len(nets) > 0 {
		fmt.Fprintf(&s, "add rule %s own iifname %s ip daddr { %s } counter drop\n", hostTable,
			strconv.Quote(LinkPrefix+"*"), strings.Join(nets, ", "))
	}

	return s.String(), nil
}

// HostTables are the tables HostScript makes, written family name, for listing them.
func HostTables() []string { return []string{hostTable, hostNATTable} }

// HostRefusedSet is the family, the table and the name of the set HostScript refuses every workspace
// (#2094), for reading what is in force by its content.
func HostRefusedSet() (family, table, name string) {
	family, table, _ = strings.Cut(hostTable, " ")

	return family, table, hostRefusedSet
}

// hostRefusedSet is the host's set of what every workspace is refused.
const hostRefusedSet = "refused"

// OwnTables is the table OwnScript writes into, for proving it alone (#1510).
func OwnTables() []string { return []string{hostTable} }

// NamespaceTables is the table NamespaceScript makes, for listing it.
func NamespaceTables() []string { return []string{namespaceTable} }

// RuleCounts is how many rules each chain holds, keyed "family table chain".
type RuleCounts map[string]int

// ScriptRules is how many rules a script puts in each chain. THE ONE COUNT: the egress
// package proves a guest's rules in force by it too.
func ScriptRules(script string) RuleCounts {
	out := RuleCounts{}

	for line := range strings.SplitSeq(script, "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "add" && fields[1] == "rule" {
			out[strings.Join(fields[2:5], " ")]++
		}
	}

	return out
}

// ListedRules is how many rules each chain of a table nft listed (`nft -j list table`)
// holds. A listing this cannot read is an error, never a table holding nothing.
func ListedRules(listing []byte) (RuleCounts, error) {
	var doc struct {
		Nftables []map[string]json.RawMessage `json:"nftables"`
	}

	if err := json.Unmarshal(listing, &doc); err != nil {
		return nil, fmt.Errorf("workspacenet: read nft's listing: %w", err)
	}

	out := RuleCounts{}

	for _, entry := range doc.Nftables {
		// A CHAIN IS LISTED WITH NO RULES AS WELL AS WITH SOME, and a declared chain
		// missing from the listing refuses nothing (Holds).
		if raw, ok := entry["chain"]; ok {
			var c struct {
				Family string `json:"family"`
				Table  string `json:"table"`
				Name   string `json:"name"`
			}

			if err := json.Unmarshal(raw, &c); err != nil {
				return nil, fmt.Errorf("workspacenet: a chain in nft's listing: %w", err)
			}

			out[c.Family+" "+c.Table+" "+c.Name] += 0

			continue
		}

		raw, ok := entry["rule"]
		if !ok {
			continue
		}

		var r struct {
			Family string `json:"family"`
			Table  string `json:"table"`
			Chain  string `json:"chain"`
		}

		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("workspacenet: a rule in nft's listing: %w", err)
		}

		out[r.Family+" "+r.Table+" "+r.Chain]++
	}

	return out, nil
}

// Holds says whether what was listed holds every rule script makes, chain by chain:
// nil, or which chain does not. A chain that a flush emptied, or that lost the rule
// that refuses, refuses nothing, so a count short of the script's is not in force; and
// a chain the script declares with no rule must list none, since a held namespace's
// forward chain is empty and the open one's rules listed there are not it. It does not
// read the rules' text or a chain's policy, so a rule or a policy rewritten in place by
// hand reads as whole.
func (listed RuleCounts) Holds(script string) error {
	want := ScriptRules(script)

	for line := range strings.SplitSeq(script, "\n") {
		if fields := strings.Fields(line); len(fields) > 4 && fields[0] == "add" && fields[1] == "chain" {
			chain := strings.Join(fields[2:5], " ")
			if want[chain] == 0 {
				want[chain] = 0
			}

			// A DECLARED CHAIN NOT LISTED AT ALL is no hook: a forward chain gone lets
			// everything through, whatever count it was owed.
			if _, listedChain := listed[chain]; !listedChain {
				return fmt.Errorf("workspacenet: chain %s is not in force", chain)
			}
		}
	}

	chains := make([]string, 0, len(want))
	for chain := range want {
		chains = append(chains, chain)
	}

	slices.Sort(chains)

	for _, chain := range chains {
		if got := listed[chain]; got != want[chain] {
			return fmt.Errorf("workspacenet: chain %s holds %d rules, and is in force with %d", chain, got, want[chain])
		}
	}

	return nil
}

// RouteGetTable reads `ip -4 -j route get <address>`'s answer (iproute2 6.1) for the table the route it
// found is in (#2088): "main" where the answer names none, as iproute2 leaves main out. An answer that is
// not one route is an error, never main.
func RouteGetTable(listing []byte) (string, error) {
	var routes []struct {
		Dst   string `json:"dst"`
		Table string `json:"table"`
		Type  string `json:"type"`
	}

	if err := json.Unmarshal(listing, &routes); err != nil {
		return "", fmt.Errorf("workspacenet: read ip's route: %w", err)
	}

	if len(routes) != 1 || routes[0].Dst == "" {
		return "", fmt.Errorf("workspacenet: ip answered %d routes, not one", len(routes))
	}

	if routes[0].Table == "" {
		return "main", nil
	}

	return routes[0].Table, nil
}
