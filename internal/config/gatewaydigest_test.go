package config

import "testing"

// A GATEWAY FILE'S DIGESTS SAY WHAT A RELOAD TAKES UP (#2200): nodes and public_addresses change the
// whole file's and leave the rest's; anything else changes both; the same file gives the same.
func TestAGatewayFilesDigestsSayWhatAReloadTakesUp(t *testing.T) {
	t.Parallel()

	uid := 0
	base := GatewayConfig{Listen: "10.0.1.5:3128", StateDir: "/var/lib/billet-gateway", NodeUID: &uid,
		Resolvers: []string{"1.1.1.1:53"}, ControlListen: "10.0.1.5:7443",
		Nodes: []GatewayNode{{Name: "a", Keys: []string{"aa"}}}, PublicAddresses: []string{"52.0.0.1"}}

	full, restart, err := base.Digests()
	if err != nil {
		t.Fatal(err)
	}

	same := base
	if f, r, err := same.Digests(); err != nil || f != full || r != restart {
		t.Errorf("the same file's digests differ, %v", err)
	}

	for name, change := range map[string]func(*GatewayConfig){
		"nodes":            func(c *GatewayConfig) { c.Nodes = []GatewayNode{{Name: "b", Keys: []string{"bb"}}} },
		"public_addresses": func(c *GatewayConfig) { c.PublicAddresses = []string{"52.0.0.2"} },
	} {
		next := base
		change(&next)

		if f, r, err := next.Digests(); err != nil || f == full || r != restart {
			t.Errorf("%s changed: whole %t, rest %t; want the whole alone", name, f != full, r != restart)
		}
	}

	for name, change := range map[string]func(*GatewayConfig){
		"resolvers":      func(c *GatewayConfig) { c.Resolvers = []string{"8.8.8.8:53"} },
		"listen":         func(c *GatewayConfig) { c.Listen = "10.0.1.6:3128" },
		"control_listen": func(c *GatewayConfig) { c.ControlListen = "10.0.1.5:7444" },
		"deny":           func(c *GatewayConfig) { c.Deny = []string{"52.0.0.1/32"} },
	} {
		next := base
		change(&next)

		if f, r, err := next.Digests(); err != nil || f == full || r == restart {
			t.Errorf("%s changed: whole %t, rest %t; want both", name, f != full, r != restart)
		}
	}
}
