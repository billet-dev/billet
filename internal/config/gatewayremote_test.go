package config

import (
	"strings"
	"testing"
)

const (
	nodeKeyA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	nodeKeyB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	nodeKeyC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

// remoteGateway is goodGateway with a remote control channel admitting two nodes, one rotating.
const remoteGateway = goodGateway + `control_listen: 10.0.1.5:7443
nodes:
  - name: node-a
    keys: [` + nodeKeyA + `, ` + nodeKeyB + `]
  - name: node-b
    keys: [` + nodeKeyC + `]
public_addresses: [52.1.2.3]
`

// A GATEWAY'S REMOTE CONTROL CHANNEL IS HELD TO WHAT IT NAMES (#2200): a good one is read whole, its
// keys admitted to their nodes' names; each field that is not what it should be is refused by name.
func TestAGatewaysRemoteControlIsHeldToWhatItNames(t *testing.T) {
	t.Parallel()

	cfg, err := ParseGateway("gateway.yaml", []byte(remoteGateway))
	if err != nil {
		t.Fatal(err)
	}

	keys := cfg.AdmittedKeys()
	if len(keys) != 3 || cfg.ControlListen != "10.0.1.5:7443" || len(cfg.PublicAddresses) != 1 {
		t.Fatalf("read %+v, admitting %v", cfg, keys)
	}

	for k, name := range keys {
		want := map[byte]string{0xaa: "node-a", 0xbb: "node-a", 0xcc: "node-b"}[k[0]]
		if name != want {
			t.Errorf("key %x admits %q, want %q", k, name, want)
		}
	}

	for why, c := range map[string]struct{ from, to, says string }{
		"a name to listen on":       {"control_listen: 10.0.1.5:7443", "control_listen: gw.example:7443", "control_listen"},
		"every address":             {"control_listen: 10.0.1.5:7443", "control_listen: 0.0.0.0:7443", "control_listen"},
		"every address, mapped":     {"control_listen: 10.0.1.5:7443", `control_listen: "[::ffff:0.0.0.0]:7443"`, "control_listen"},
		"no port":                   {"control_listen: 10.0.1.5:7443", "control_listen: 10.0.1.5:0", "control_listen"},
		"a multicast group":         {"control_listen: 10.0.1.5:7443", "control_listen: 224.0.0.1:7443", "control_listen"},
		"a multicast group, mapped": {"control_listen: 10.0.1.5:7443", `control_listen: "[::ffff:224.0.0.1]:7443"`, "control_listen"},
		"a multicast group, IPv6":   {"control_listen: 10.0.1.5:7443", `control_listen: "[ff02::1]:7443"`, "control_listen"},
		"an empty node":             {"nodes:\n", "nodes:\n  -\n", "empty entry"},
		"an empty node, in flow":    {"nodes:\n", "nodes: [~]\nx:\n", "empty entry"},
		"an alias to a null node":   {"nodes:\n", "empty: &n\nnodes: [*n]\nx:\n", "empty entry"},
		"an empty key":              {"keys: [" + nodeKeyC + "]", "keys: [" + nodeKeyC + ", null]", "empty entry"},
		"sessions' own address":     {"control_listen: 10.0.1.5:7443", "control_listen: 10.0.1.5:3128", "listen's own"},
		"it, spelled as IPv6":       {"control_listen: 10.0.1.5:7443", `control_listen: "[::ffff:10.0.1.5]:3128"`, "listen's own"},
		"a second document":         {"public_addresses: [52.1.2.3]\n", "public_addresses: [52.1.2.3]\n---\nlisten: 10.0.1.6:1\n", "more than one document"},
		"nodes and no address":      {"control_listen: 10.0.1.5:7443\n", "", "control_listen names no address"},
		"a name in upper case":      {"name: node-a", "name: Node-A", "not a node's name"},
		"a name with a colon":       {"name: node-a", `name: "node:a"`, "not a node's name"},
		"a name twice":              {"name: node-b", "name: node-a", "named twice"},
		"no key":                    {"keys: [" + nodeKeyC + "]", "keys: []", "names 0 keys"},
		"three keys":                {"keys: [" + nodeKeyC + "]", "keys: [" + nodeKeyC + ", " + strings.Repeat("d", 64) + ", " + strings.Repeat("e", 64) + "]", "names 3 keys"},
		"a key in upper case":       {"keys: [" + nodeKeyC + "]", "keys: [" + strings.ToUpper(nodeKeyC) + "]", "lower-case hex"},
		"a key too short":           {"keys: [" + nodeKeyC + "]", "keys: [" + nodeKeyC[:62] + "]", "lower-case hex"},
		"a key twice":               {"keys: [" + nodeKeyC + "]", "keys: [" + nodeKeyA + "]", "named twice"},
		"a private public address":  {"public_addresses: [52.1.2.3]", "public_addresses: [10.0.1.5]", "public_addresses"},
		"a documentation address":   {"public_addresses: [52.1.2.3]", "public_addresses: [203.0.113.7]", "public_addresses"},
		"a benchmarking address":    {"public_addresses: [52.1.2.3]", "public_addresses: [198.18.0.1]", "public_addresses"},
		"an IPv6 documentation one": {"public_addresses: [52.1.2.3]", `public_addresses: ["3fff::1"]`, "public_addresses"},
		"an IPv6 benchmarking one":  {"public_addresses: [52.1.2.3]", `public_addresses: ["2001:2::1"]`, "public_addresses"},
		"this network":              {"public_addresses: [52.1.2.3]", "public_addresses: [0.1.2.3]", "public_addresses"},
		"class E":                   {"public_addresses: [52.1.2.3]", "public_addresses: [240.1.2.3]", "public_addresses"},
		"a public address by name":  {"public_addresses: [52.1.2.3]", "public_addresses: [gw.example]", "public_addresses"},
		"a public address mis-said": {"public_addresses: [52.1.2.3]", "public_addresses: [052.1.2.3]", "public_addresses"},
		"a field a node lacks":      {"name: node-b\n", "name: node-b\n    uid: 0\n", "uid"},
	} {
		bad := strings.Replace(remoteGateway, c.from, c.to, 1)
		if bad == remoteGateway {
			t.Fatalf("%s: the case changed nothing", why)
		}

		if _, err := ParseGateway("gateway.yaml", []byte(bad)); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want refused naming %s", why, err, c.says)
		}
	}

	// A LISTENER NAMING NO NODE ADMITS NOBODY, as its first start and its last node's removal leave it.
	empty := strings.Replace(remoteGateway, "nodes:\n  - name: node-a\n    keys: ["+nodeKeyA+", "+nodeKeyB+"]\n  - name: node-b\n    keys: ["+nodeKeyC+"]\n", "", 1)
	if empty == remoteGateway {
		t.Fatal("the case changed nothing")
	}

	if cfg, err := ParseGateway("gateway.yaml", []byte(empty)); err != nil || len(cfg.AdmittedKeys()) != 0 {
		t.Errorf("a listener naming no node: %v", err)
	}

	// A NAME THAT IS NOT ONE IS NEVER REPEATED either.
	badName := strings.Replace(remoteGateway, "name: node-a", "name: MIIEvSECRETKEYMATERIAL", 1)
	if _, err := ParseGateway("gateway.yaml", []byte(badName)); err == nil || strings.Contains(err.Error(), "SECRETKEY") {
		t.Errorf("a name that is not one: %v, want refused quoting nothing of it", err)
	}

	// A KEY'S VALUE IS NEVER REPEATED, since what was pasted in its place may be a private key.
	secret := strings.Replace(remoteGateway, "keys: ["+nodeKeyC+"]", "keys: [MIIEvSECRETKEYMATERIAL]", 1)
	if _, err := ParseGateway("gateway.yaml", []byte(secret)); err == nil || strings.Contains(err.Error(), "SECRETKEY") {
		t.Errorf("a key that is not one: %v, want refused quoting nothing of it", err)
	}

	// PUBLIC ADDRESSES WITH NO REMOTE CHANNEL name what nothing proves for a node on another host.
	if _, err := ParseGateway("gateway.yaml", []byte(goodGateway+"public_addresses: [52.1.2.3]\n")); err == nil ||
		!strings.Contains(err.Error(), "control_listen names no address") {
		t.Errorf("public addresses with no remote channel: %v", err)
	}
}

// remoteNode is a lambda-microvm node whose gateway is on another host.
const remoteNodeGateway = "    gateway:\n      address: 10.0.1.5:3128\n      control:\n        address: 10.0.1.5:7443\n" +
	"        identity: " + nodeKeyA + "\n"

const localNodeGateway = "    gateway:\n      address: 10.0.1.5:3128\n      control_socket: /run/billet-gateway/control.sock\n" +
	"      account: billet-gateway\n"

// A NODE NAMES ITS GATEWAY ONE WAY (#2200): by its socket and account, or by its address on another
// host and the identity it pins, never both and never neither, each held to its form.
func TestANodeReachesItsGatewayOneWay(t *testing.T) {
	t.Parallel()

	c, err := Load(writeConfig(t, lambdaMicroVMConfig(t, localNodeGateway, remoteNodeGateway)))
	if err != nil {
		t.Fatalf("a node whose gateway is on another host: %v", err)
	}

	if g := c.Node.LambdaMicroVM.Gateway; g.Control == nil || g.Control.Address != "10.0.1.5:7443" ||
		g.Control.Identity != nodeKeyA || g.ControlSocket != "" {
		t.Errorf("read %+v", g)
	}

	secret := strings.Replace(remoteNodeGateway, nodeKeyA, "MIIEvSECRETKEYMATERIAL", 1)
	if _, err := Load(writeConfig(t, lambdaMicroVMConfig(t, localNodeGateway, secret))); err == nil ||
		strings.Contains(err.Error(), "SECRETKEY") {
		t.Errorf("an identity that is not one: %v, want refused quoting nothing of it", err)
	}

	for _, tc := range []struct{ name, replacement, want string }{
		{"both", remoteNodeGateway + "      control_socket: /run/billet-gateway/control.sock\n", "a gateway is reached one way"},
		{"both, by its account", remoteNodeGateway + "      account: billet-gateway\n", "a gateway is reached one way"},
		{"neither", "    gateway:\n      address: 10.0.1.5:3128\n", "control_socket"},
		{"a name", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443", "address: gw.example:7443", 1), "control.address"},
		{"the sessions' address", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443", "address: 10.0.1.5:3128", 1),
			"gateway.address itself"},
		{"the sessions' address, mapped", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443",
			`address: "[::ffff:10.0.1.5]:3128"`, 1), "gateway.address itself"},
		{"every address, mapped", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443",
			`address: "[::ffff:0.0.0.0]:7443"`, 1), "control.address"},
		{"no port", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443", "address: 10.0.1.5", 1), "control.address"},
		{"a multicast group", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443", "address: 224.0.0.1:7443", 1),
			"control.address"},
		{"a multicast group, IPv6", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443", `address: "[ff02::1]:7443"`, 1),
			"control.address"},
		{"a multicast group, mapped", strings.Replace(remoteNodeGateway, "address: 10.0.1.5:7443",
			`address: "[::ffff:224.0.0.1]:7443"`, 1), "control.address"},
		{"an identity in upper case", strings.Replace(remoteNodeGateway, nodeKeyA, strings.ToUpper(nodeKeyA), 1), "control.identity"},
		{"no identity", strings.Replace(remoteNodeGateway, "        identity: "+nodeKeyA+"\n", "", 1), "control.identity"},
	} {
		_, err := Load(writeConfig(t, lambdaMicroVMConfig(t, localNodeGateway, tc.replacement)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}
