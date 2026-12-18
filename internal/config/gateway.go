package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// GatewayConfig is `billet gateway serve`'s own file (ADR-057, #1031), never a billet.yaml: the
// gateway runs as an account of its own and reads nothing of billet's.
type GatewayConfig struct {
	// Listen is the address and port managed browser sessions reach the gateway at, over TLS under
	// its own key: an IP literal, as a session's grant names it.
	Listen string `yaml:"listen"`
	// StateDir is the gateway's own directory, where its key is made at its first start and kept.
	StateDir string `yaml:"state_dir"`
	// ControlSocket is the Unix socket nodes register sessions on: inherited from systemd when the
	// gateway is socket-activated, else made here.
	ControlSocket string `yaml:"control_socket"`
	// NodeUID is the one account whose sessions the control socket takes: the node's, root's when
	// the node runs as root. It is written out, never left to mean root by its absence.
	NodeUID *int `yaml:"node_uid"`
	// Resolvers are the public resolvers every name a session asks for is resolved by, as IP
	// literals and ports, never the host's own stub.
	Resolvers []string `yaml:"resolvers"`
	// Deny is every prefix no session reaches whatever its rule: the deployment's own addresses
	// (the host's, its Elastic IP) and what server.workspaces.network.egress.deny names.
	Deny []string `yaml:"deny"`
	// EdgeOrigin is the control plane's edge, as the https origin server.edge.public_url names,
	// at which the gateway presents its sessions' egress probes (#1565, ADR-062): the one place its
	// own probe may reach though deny names it. Empty, the gateway presents none.
	EdgeOrigin string `yaml:"edge_origin"`
	// ControlListen is a second control channel, beside the socket, for nodes on other hosts (#2200):
	// an IP literal and a port, over TLS 1.3 under the gateway's own key, each node admitted by the
	// SHA-256 of its key's public key, as Nodes names it. Empty, the gateway takes no node from
	// another host.
	ControlListen string `yaml:"control_listen,omitempty"`
	// Nodes are the nodes ControlListen admits, each by name and the keys it may present (two while
	// one is rotated); `systemctl reload billet-gateway` reads them again, and a node no longer named
	// has every session it registered forgotten.
	Nodes []GatewayNode `yaml:"nodes,omitempty"`
	// PublicAddresses are this host's own public addresses (its Elastic IP), which its refusals prove
	// it cannot dial for a node on another host, who cannot know them.
	PublicAddresses []string `yaml:"public_addresses,omitempty"`
}

// GatewayNode is a node a gateway's ControlListen admits: its name, which its sessions are held under,
// and the SHA-256 of each key it may present, in lower-case hex as `billet node gateway-key` prints it.
type GatewayNode struct {
	Name string   `yaml:"name"`
	Keys []string `yaml:"keys"`
}

// gatewayNodeName is a node's name in a gateway's file, its sessions' registrant.
var gatewayNodeName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Digests is the SHA-256 of the file as the gateway runs it, whole and without what a reload takes up
// (nodes and public_addresses), each over its one encoding: what `billet gateway check --digests`
// says of a file and `billet gateway applied` of a running gateway, which a converge compares to
// know whether the gateway took its file, and whether a reload or a restart would (#2200).
func (c *GatewayConfig) Digests() ([32]byte, [32]byte, error) {
	whole, err := json.Marshal(c)
	if err != nil {
		return [32]byte{}, [32]byte{}, fmt.Errorf("config: a gateway's file does not encode: %w", err)
	}

	rest := *c
	rest.Nodes, rest.PublicAddresses = nil, nil

	part, err := json.Marshal(&rest)
	if err != nil {
		return [32]byte{}, [32]byte{}, fmt.Errorf("config: a gateway's file does not encode: %w", err)
	}

	return sha256.Sum256(whole), sha256.Sum256(part), nil
}

// AdmittedKeys is each key ControlListen admits, by its SHA-256, to its node's name.
func (c *GatewayConfig) AdmittedKeys() map[[32]byte]string {
	out := map[[32]byte]string{}

	for _, n := range c.Nodes {
		for _, k := range n.Keys {
			var d [32]byte
			if b, err := hex.DecodeString(k); err == nil && len(b) == len(d) {
				copy(d[:], b)
				out[d] = n.Name
			}
		}
	}

	return out
}

// LoadGateway reads and validates the gateway's file at path.
func LoadGateway(path string) (*GatewayConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read gateway config %s: %w", path, err)
	}

	return ParseGateway(path, data)
}

// nullEntry is the line of the first null element of any list in n, or 0: a null written there or an
// alias to one, which ShortTag resolves.
func nullEntry(n *yaml.Node) int {
	for _, c := range n.Content {
		if n.Kind == yaml.SequenceNode && c.ShortTag() == "!!null" {
			return c.Line
		}

		if line := nullEntry(c); line != 0 {
			return line
		}
	}

	return 0
}

// ParseGateway is LoadGateway over bytes already read.
func ParseGateway(name string, data []byte) (*GatewayConfig, error) {
	// AN EMPTY ENTRY IN A LIST IS REFUSED, never dropped: the decoder leaves a null element of a list of
	// structs out, so "nodes: [~]" would read as no node, and a reload would forget every node's sessions.
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("gateway config %s: %w", name, err)
	}

	if line := nullEntry(&doc); line != 0 {
		return nil, fmt.Errorf("gateway config %s: line %d: a list holds an empty entry", name, line)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var cfg GatewayConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("gateway config %s: %w", name, err)
	}

	// ONE DOCUMENT: a second is one nothing would read.
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("gateway config %s: holds more than one document", name)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("gateway config %s: %w", name, err)
	}

	return &cfg, nil
}

// Validate refuses a gateway config that is not one: a listen address that is not an IP literal
// and a port, a path that is not absolute and clean, a node account that is not one, no resolver
// or one that is not an IP literal and a port, or a deny prefix that is not one.
func (c *GatewayConfig) Validate() error {
	// UNMAPPED: [::ffff:0.0.0.0] binds every address as 0.0.0.0 does.
	if ap, err := netip.ParseAddrPort(c.Listen); err != nil || ap.Port() == 0 || ap.Addr().Unmap().IsUnspecified() ||
		ap.Addr().Unmap().IsMulticast() {
		return fmt.Errorf("listen %q is not an IP address and a port sessions can reach", c.Listen)
	}

	for field, p := range map[string]string{"state_dir": c.StateDir, "control_socket": c.ControlSocket} {
		if p == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("%s %q is not an absolute, clean path", field, p)
		}
	}

	switch {
	case c.NodeUID == nil:
		return errors.New("node_uid names no account: write it out, 0 for a node run as root")
	case *c.NodeUID < 0:
		return errors.New("node_uid is not an account")
	}

	if len(c.Resolvers) == 0 {
		return errors.New("resolvers names none: every name a session asks for is resolved by them, never the host's stub")
	}

	for _, r := range c.Resolvers {
		ap, err := netip.ParseAddrPort(r)
		if err != nil || ap.Port() == 0 {
			return fmt.Errorf("resolver %q is not an IP address and a port", r)
		}

		// A PUBLIC RESOLVER, never the host's stub, a link-local or a private one (a VPC's at its
		// base plus two among them, which answers what a security group cannot govern, ADR-057).
		if !publicResolver(ap.Addr()) {
			return fmt.Errorf("resolver %q is not a public address", r)
		}
	}

	for _, d := range c.Deny {
		if _, err := netip.ParsePrefix(d); err != nil {
			return fmt.Errorf("deny %q is not a prefix: %w", d, err)
		}
	}

	if err := c.validateRemote(); err != nil {
		return err
	}

	if c.EdgeOrigin != "" && !httpsOrigin(c.EdgeOrigin) {
		// NOT REPEATED WHEN IT HOLDS AN @, which may be a credential somebody pasted.
		shown := strconv.Quote(c.EdgeOrigin)
		if strings.Contains(c.EdgeOrigin, "@") {
			shown = "(not repeated: it holds an @)"
		}

		return fmt.Errorf("edge_origin %s is not the edge's origin as its public_url names it: https, the host in "+
			"lower case and no path, the default port left out, and a name or a public IPv4 address, never IPv6",
			shown)
	}

	return nil
}

// validateRemote refuses a remote control channel that is not one (#2200): an address that is not
// an IP literal and a port other than listen's, a node's name or key that is not one, a key named
// twice, more than two keys for a node, or a public address that is not one; and nodes or public
// addresses with no control address. A control address naming no node admits nobody, as its first
// start and the removal of its last node leave it.
func (c *GatewayConfig) validateRemote() error {
	for _, a := range c.PublicAddresses {
		addr, err := netip.ParseAddr(a)
		if err != nil || addr.String() != a || addr.Zone() != "" || !publicResolver(addr) || notRouted(addr) {
			return fmt.Errorf("public_addresses %q is not a public IP address, written as Go writes it", a)
		}
	}

	if c.ControlListen == "" {
		switch {
		case len(c.Nodes) > 0:
			return errors.New("nodes names nodes, and control_listen names no address to admit them at")
		case len(c.PublicAddresses) > 0:
			return errors.New("public_addresses names this host's addresses for nodes on other hosts, and " +
				"control_listen names no address to admit them at")
		}

		return nil
	}

	ap, err := netip.ParseAddrPort(c.ControlListen)
	if err != nil || ap.Port() == 0 || ap.Addr().Unmap().IsUnspecified() || ap.Addr().Unmap().IsMulticast() ||
		ap.Addr().Zone() != "" {
		return fmt.Errorf("control_listen %q is not an IP address and a port nodes can reach", c.ControlListen)
	}

	// ONE ENDPOINT HOWEVER IT IS SPELLED: an IPv4-mapped IPv6 address binds its IPv4 address.
	if l, err := netip.ParseAddrPort(c.Listen); err == nil && l.Addr().Unmap() == ap.Addr().Unmap() &&
		l.Port() == ap.Port() {
		return errors.New("control_listen is listen's own address: nodes and sessions are reached apart")
	}

	names, keys := map[string]bool{}, map[string]bool{}

	for i, n := range c.Nodes {
		switch {
		case !gatewayNodeName.MatchString(n.Name):
			// NEVER QUOTED until it matches: what was pasted in its place may be a key.
			return fmt.Errorf("nodes: entry %d's name is not a node's name (lower-case letters, digits, dot, dash, "+
				"underscore)", i+1)
		case names[n.Name]:
			return fmt.Errorf("nodes: %q is named twice", n.Name)
		case len(n.Keys) == 0 || len(n.Keys) > 2:
			return fmt.Errorf("nodes: %q names %d keys, and a node is admitted by one, or two while it rotates",
				n.Name, len(n.Keys))
		}

		names[n.Name] = true

		for i, k := range n.Keys {
			// NEVER REPEATED IN AN ERROR: what was pasted in a key's place may be a private key.
			if b, err := hex.DecodeString(k); err != nil || len(b) != 32 || strings.ToLower(k) != k {
				return fmt.Errorf("nodes: %q's key %d is not a SHA-256 in lower-case hex, as billet node "+
					"gateway-key prints it", n.Name, i+1)
			}

			if keys[k] {
				return fmt.Errorf("nodes: %q's key %d is named twice", n.Name, i+1)
			}

			keys[k] = true
		}
	}

	return nil
}

// httpsOrigin is whether o is an origin server.edge.public_url may name, https, spelled as the edge
// spells its own (EdgeConfig.Origin), so the plane's probe URL can equal it: the edge's own rule of
// a public URL, and a host that is a name or an IPv4 address, since a probe is presented over IPv4
// alone.
func httpsOrigin(o string) bool {
	e := &EdgeConfig{PublicURL: o}
	if !strings.HasPrefix(o, "https://") || len(e.publicURLErrors()) != 0 || o != e.Origin() {
		return false
	}

	u, err := url.Parse(o)
	if err != nil {
		return false
	}

	// A NAME, OR A PUBLIC IPv4 ADDRESS: an address the probe could never reach is refused here, not
	// at every start.
	a, err := netip.ParseAddr(u.Hostname())

	return err != nil || a.Is4() && publicResolver(a)
}

// notRoutedPrefixes are the ranges reserved for documentation and benchmarking (RFC 5737, 3849,
// 9637, 2544 and 5180), "this network" and the reserved class E (RFC 1122, 1112), which no host
// holds: an example left in a file is never taken for this host's address.
var notRoutedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("3fff::/20"), netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("240.0.0.0/4"),
}

// notRouted is whether a is in a documentation or benchmarking range.
func notRouted(a netip.Addr) bool {
	a = a.Unmap()

	for _, p := range notRoutedPrefixes {
		if p.Contains(a) {
			return true
		}
	}

	return false
}

// sharedAddressSpace is RFC 6598's, a carrier's, which netip calls neither private nor loopback.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// publicResolver is whether a is a resolver's address on the public internet: global unicast, not
// private, not shared, and not loopback or link-local (each a host's or a cloud's own resolver).
func publicResolver(a netip.Addr) bool {
	a = a.Unmap()

	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedAddressSpace.Contains(a) && a.Zone() == ""
}
