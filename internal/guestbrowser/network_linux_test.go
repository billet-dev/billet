package guestbrowser

import (
	"errors"
	"net"
	"testing"
)

// A MICROVM'S ENGINE IS PROVED IN ITS OWN LOOPBACK ALONE, up, holding 127.0.0.1, and refused in
// anything else: a second interface, another one alone, a loopback down or without 127.0.0.1,
// or an address on it that is not a loopback one.
func TestAnEnginesNetworkIsItsLoopbackAlone(t *testing.T) {
	t.Parallel()

	lo := func() netIface {
		return netIface{name: "lo", up: true, loopback: true, addrs: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}}
	}

	if err := judgeNetwork([]netIface{lo()}); err != nil {
		t.Fatalf("its own loopback alone, up: %v", err)
	}

	down := lo()
	down.up = false

	bare := lo()
	bare.addrs = []net.IP{net.IPv6loopback}

	foreign := lo()
	foreign.addrs = append(foreign.addrs, net.IPv4(10, 0, 0, 1))

	named := lo()
	named.name = "eth0"

	notLoopback := lo()
	notLoopback.loopback = false

	for why, ifaces := range map[string][]netIface{
		"no interface":               nil,
		"a second interface":         {lo(), {name: "eth0", up: true, addrs: []net.IP{net.IPv4(10, 0, 0, 2)}}},
		"another interface alone":    {named},
		"one not flagged loopback":   {notLoopback},
		"its loopback down":          {down},
		"no 127.0.0.1":               {bare},
		"an address that is no loop": {foreign},
	} {
		if err := judgeNetwork(ifaces); !errors.Is(err, errNotEngineNetwork) {
			t.Errorf("%s: %v, want errNotEngineNetwork", why, err)
		}
	}
}
