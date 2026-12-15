package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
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
}

// LoadGateway reads and validates the gateway's file at path.
func LoadGateway(path string) (*GatewayConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read gateway config %s: %w", path, err)
	}

	return ParseGateway(path, data)
}

// ParseGateway is LoadGateway over bytes already read.
func ParseGateway(name string, data []byte) (*GatewayConfig, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var cfg GatewayConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("gateway config %s: %w", name, err)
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
	if ap, err := netip.ParseAddrPort(c.Listen); err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() {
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

// sharedAddressSpace is RFC 6598's, a carrier's, which netip calls neither private nor loopback.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// publicResolver is whether a is a resolver's address on the public internet: global unicast, not
// private, not shared, and not loopback or link-local (each a host's or a cloud's own resolver).
func publicResolver(a netip.Addr) bool {
	a = a.Unmap()

	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedAddressSpace.Contains(a) && a.Zone() == ""
}
