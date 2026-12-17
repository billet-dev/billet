package config

import (
	"os"
	"strings"
	"testing"
)

const goodGateway = `listen: 10.0.1.5:3128
state_dir: /var/lib/billet-gateway
control_socket: /run/billet/gateway.sock
node_uid: 0
resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]
deny: [10.0.0.0/8, 52.1.2.3/32]
edge_origin: https://plane.example:8443
`

// A GATEWAY'S FILE IS HELD TO WHAT IT NAMES: a good one is read whole; each field that is not
// what it should be, and a field the file does not have, is refused by name.
func TestAGatewaysFileIsHeldToWhatItNames(t *testing.T) {
	t.Parallel()

	cfg, err := ParseGateway("gateway.yaml", []byte(goodGateway))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Listen != "10.0.1.5:3128" || len(cfg.Resolvers) != 2 || len(cfg.Deny) != 2 || cfg.NodeUID == nil || *cfg.NodeUID != 0 ||
		cfg.EdgeOrigin != "https://plane.example:8443" {
		t.Errorf("read %+v", cfg)
	}

	for why, c := range map[string]struct{ from, to, says string }{
		"a name to listen on":       {"listen: 10.0.1.5:3128", "listen: gateway.example:3128", "listen"},
		"no port":                   {"listen: 10.0.1.5:3128", "listen: 10.0.1.5:0", "listen"},
		"every address":             {"listen: 10.0.1.5:3128", "listen: 0.0.0.0:3128", "listen"},
		"every address, mapped":     {"listen: 10.0.1.5:3128", `listen: "[::ffff:0.0.0.0]:3128"`, "listen"},
		"a multicast group":         {"listen: 10.0.1.5:3128", "listen: 224.0.0.1:3128", "listen"},
		"a multicast group, mapped": {"listen: 10.0.1.5:3128", `listen: "[::ffff:224.0.0.1]:3128"`, "listen"},
		"a relative state dir":      {"state_dir: /var/lib/billet-gateway", "state_dir: var/lib", "state_dir"},
		"a control path not clean":  {"control_socket: /run/billet/gateway.sock", "control_socket: /run/billet/../gateway.sock", "control_socket"},
		"a negative node account":   {"node_uid: 0", "node_uid: -1", "node_uid"},
		"no node account":           {"node_uid: 0\n", "", "node_uid"},
		"the host's stub":           {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [127.0.0.53:53]", "public"},
		"a VPC's resolver":          {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [10.0.0.2:53]", "public"},
		"a link-local resolver":     {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [169.254.169.253:53]", "public"},
		"a ULA resolver":            {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, `resolvers: ["[fd00:ec2::253]:53"]`, "public"},
		"a shared resolver":         {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [100.64.0.1:53]", "public"},
		"no resolver":               {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: []", "resolvers"},
		"a resolver by name":        {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [dns.example:53]", "resolver"},
		"a deny that is no prefix":  {"deny: [10.0.0.0/8, 52.1.2.3/32]", "deny: [10.0.0.0]", "deny"},
		"a field it lacks":          {"node_uid: 0", "node_uid: 0\nnode: x", "node"},
		"an http edge":              {"edge_origin: https://plane.example:8443", "edge_origin: http://plane.example:8443", "edge_origin"},
		"an edge with a path":       {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:8443/x", "edge_origin"},
		"an edge with a slash":      {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:8443/", "edge_origin"},
		"an edge in upper case":     {"edge_origin: https://plane.example:8443", "edge_origin: https://Plane.example:8443", "edge_origin"},
		"an edge with a user":       {"edge_origin: https://plane.example:8443", "edge_origin: https://u@plane.example:8443", "edge_origin"},
		"an edge with a query":      {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:8443?x", "edge_origin"},
		"an edge with a dot":        {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example.:8443", "edge_origin"},
		"an edge's default port":    {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:443", "edge_origin"},
		"an edge's empty port":      {"edge_origin: https://plane.example:8443", `edge_origin: "https://plane.example:"`, "edge_origin"},
		"an edge's padded port":     {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:08443", "edge_origin"},
		"an edge's port too large":  {"edge_origin: https://plane.example:8443", "edge_origin: https://plane.example:99999", "edge_origin"},
		"an edge's odd name":        {"edge_origin: https://plane.example:8443", "edge_origin: https://pl_ane.example:8443", "edge_origin"},
		"an edge at IPv6":           {"edge_origin: https://plane.example:8443", "edge_origin: https://[2001:db8::1]:8443", "edge_origin"},
		"an edge at a mapped IPv4":  {"edge_origin: https://plane.example:8443", "edge_origin: https://[::ffff:1.2.3.4]:8443", "edge_origin"},
		"an http loopback edge":     {"edge_origin: https://plane.example:8443", "edge_origin: http://127.0.0.1:8443", "edge_origin"},
		"an http localhost edge":    {"edge_origin: https://plane.example:8443", "edge_origin: http://localhost:8443", "edge_origin"},
		"an edge on loopback":       {"edge_origin: https://plane.example:8443", "edge_origin: https://127.0.0.1:8443", "edge_origin"},
		"an edge at a private one":  {"edge_origin: https://plane.example:8443", "edge_origin: https://10.0.0.5", "edge_origin"},
		"an edge with a password":   {"edge_origin: https://plane.example:8443", "edge_origin: https://u:pw@plane.example", "not repeated"},
	} {
		bad := strings.Replace(goodGateway, c.from, c.to, 1)
		if bad == goodGateway {
			t.Fatalf("%s: the case changed nothing", why)
		}

		if _, err := ParseGateway("gateway.yaml", []byte(bad)); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want refused naming %s", why, err, c.says)
		}
	}
}

// AN EDGE A GATEWAY'S FILE MAY NAME (#1565): a name with a port or none, and a public IPv4 address.
func TestAGatewaysEdgeIsANameOrAPublicIPv4Address(t *testing.T) {
	t.Parallel()

	for _, edge := range []string{"https://plane.example:8443", "https://plane.example", "https://9.9.9.9:8443", "https://9.9.9.9"} {
		good := strings.Replace(goodGateway, "edge_origin: https://plane.example:8443", "edge_origin: "+edge, 1)

		if cfg, err := ParseGateway("gateway.yaml", []byte(good)); err != nil || cfg.EdgeOrigin != edge {
			t.Errorf("edge_origin %s: %v", edge, err)
		}
	}
}

// THE PACKAGED EXAMPLE IS A FILE THE GATEWAY TAKES, AND ITS UNITS' OWN: it validates, its control
// socket is the one billet-gateway.socket listens on (the gateway refuses another), and its state
// directory is the unit's StateDirectory.
func TestThePackagedGatewayFileIsItsUnits(t *testing.T) {
	t.Parallel()

	cfg, err := LoadGateway("../../deploy/gateway.yaml")
	if err != nil {
		t.Fatalf("the packaged gateway.yaml: %v", err)
	}

	setting := func(file, key string) string {
		t.Helper()

		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		var found []string

		for line := range strings.Lines(string(body)) {
			if v, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), key+"="); ok {
				found = append(found, v)
			}
		}

		if len(found) != 1 {
			t.Fatalf("%s names %s= %d times, want once", file, key, len(found))
		}

		return found[0]
	}

	if got := setting("../../deploy/billet-gateway.socket", "ListenStream"); got != cfg.ControlSocket {
		t.Errorf("billet-gateway.socket listens on %q, and the packaged file names %q", got, cfg.ControlSocket)
	}

	if got := "/var/lib/" + setting("../../deploy/billet-gateway.service", "StateDirectory"); got != cfg.StateDir {
		t.Errorf("billet-gateway.service's state directory is %q, and the packaged file names %q", got, cfg.StateDir)
	}

	if got := setting("../../deploy/billet-gateway.service", "ExecStart"); got != "/usr/bin/billet gateway serve --config /etc/billet-gateway/gateway.yaml" {
		t.Errorf("billet-gateway.service runs %q", got)
	}
}
