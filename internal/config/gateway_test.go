package config

import (
	"strings"
	"testing"
)

const goodGateway = `listen: 10.0.1.5:3128
state_dir: /var/lib/billet-gateway
control_socket: /run/billet/gateway.sock
node_uid: 0
resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]
deny: [10.0.0.0/8, 52.1.2.3/32]
`

// A GATEWAY'S FILE IS HELD TO WHAT IT NAMES: a good one is read whole; each field that is not
// what it should be, and a field the file does not have, is refused by name.
func TestAGatewaysFileIsHeldToWhatItNames(t *testing.T) {
	t.Parallel()

	cfg, err := ParseGateway("gateway.yaml", []byte(goodGateway))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Listen != "10.0.1.5:3128" || len(cfg.Resolvers) != 2 || len(cfg.Deny) != 2 || cfg.NodeUID == nil || *cfg.NodeUID != 0 {
		t.Errorf("read %+v", cfg)
	}

	for why, c := range map[string]struct{ from, to, says string }{
		"a name to listen on":      {"listen: 10.0.1.5:3128", "listen: gateway.example:3128", "listen"},
		"no port":                  {"listen: 10.0.1.5:3128", "listen: 10.0.1.5:0", "listen"},
		"every address":            {"listen: 10.0.1.5:3128", "listen: 0.0.0.0:3128", "listen"},
		"a relative state dir":     {"state_dir: /var/lib/billet-gateway", "state_dir: var/lib", "state_dir"},
		"a control path not clean": {"control_socket: /run/billet/gateway.sock", "control_socket: /run/billet/../gateway.sock", "control_socket"},
		"a negative node account":  {"node_uid: 0", "node_uid: -1", "node_uid"},
		"no node account":          {"node_uid: 0\n", "", "node_uid"},
		"the host's stub":          {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [127.0.0.53:53]", "public"},
		"a VPC's resolver":         {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [10.0.0.2:53]", "public"},
		"a link-local resolver":    {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [169.254.169.253:53]", "public"},
		"a ULA resolver":           {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, `resolvers: ["[fd00:ec2::253]:53"]`, "public"},
		"a shared resolver":        {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [100.64.0.1:53]", "public"},
		"no resolver":              {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: []", "resolvers"},
		"a resolver by name":       {`resolvers: [1.1.1.1:53, "[2606:4700:4700::1111]:53"]`, "resolvers: [dns.example:53]", "resolver"},
		"a deny that is no prefix": {"deny: [10.0.0.0/8, 52.1.2.3/32]", "deny: [10.0.0.0]", "deny"},
		"a field it lacks":         {"node_uid: 0", "node_uid: 0\nnode: x", "node"},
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
