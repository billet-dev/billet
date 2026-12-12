package guestbrowser

import (
	"errors"
	"fmt"
	"net"
)

// errNotEngineNetwork is a MicroVM's engine whose network namespace is not its own loopback
// alone, up: one where its Chrome could reach something past the relay, or none at all.
var errNotEngineNetwork = errors.New("guestbrowser: the engine's network namespace is not its loopback alone, up")

// netIface is what judgeNetwork reads of an interface.
type netIface struct {
	name     string
	up       bool
	loopback bool
	addrs    []net.IP
}

// proveNetwork proves a MicroVM's engine is in a network namespace of its own holding its
// loopback alone, up, with 127.0.0.1 on it, as the agent makes it (ADR-057): Chrome's one way out
// is then the relay. The MicroVM's own namespace, which reaches its egress connector, holds an
// interface besides its loopback, so an engine left in it is refused. Could-not-tell refuses.
func (e *Engine) proveNetwork() error {
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("%w: its interfaces could not be read: %w", errNotEngineNetwork, err)
	}

	read := make([]netIface, 0, len(ifaces))

	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			return fmt.Errorf("%w: an interface's addresses could not be read: %w", errNotEngineNetwork, err)
		}

		n := netIface{name: i.Name, up: i.Flags&net.FlagUp != 0, loopback: i.Flags&net.FlagLoopback != 0}

		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				n.addrs = append(n.addrs, ipn.IP)
			} else {
				return fmt.Errorf("%w: an address of another kind, %T", errNotEngineNetwork, a)
			}
		}

		read = append(read, n)
	}

	return judgeNetwork(read)
}

// judgeNetwork holds the interfaces to the loopback alone, up, every address on it a loopback
// one, 127.0.0.1 among them.
func judgeNetwork(ifaces []netIface) error {
	if len(ifaces) != 1 {
		return fmt.Errorf("%w: %d interfaces", errNotEngineNetwork, len(ifaces))
	}

	lo := ifaces[0]

	switch {
	case lo.name != "lo" || !lo.loopback:
		return fmt.Errorf("%w: its one interface is not the loopback", errNotEngineNetwork)
	case !lo.up:
		return fmt.Errorf("%w: its loopback is down", errNotEngineNetwork)
	}

	held := false

	for _, a := range lo.addrs {
		if !a.IsLoopback() {
			return fmt.Errorf("%w: an address on the loopback that is not a loopback one", errNotEngineNetwork)
		}

		held = held || a.Equal(net.IPv4(127, 0, 0, 1))
	}

	if !held {
		return fmt.Errorf("%w: no 127.0.0.1 on its loopback", errNotEngineNetwork)
	}

	return nil
}
