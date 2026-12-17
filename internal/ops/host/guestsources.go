package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
)

// reportGuestSources says, for each guest bridge this node's configuration names, whether the host
// role's guard keeps its guests to their own addresses (#1404): a guest of an open tier has no
// chain of its own, and without the guard's drops Ubuntu's loose rp_filter lets it send off the
// host, or ask the host, from an address it chose. REPORTED, NEVER FATAL, until the fleet has
// converged a collection that writes them; then a host without them fails the check.
func reportGuestSources(ctx context.Context, env cli.Env, cfg *config.Config) {
	reportGuestSourcesWith(ctx, env, guestBridges(cfg), bridgeSubnet, egress.CheckGuestSources)
}

// guestBridges are the bridges cfg's Firecracker node attaches guests to.
func guestBridges(cfg *config.Config) []string {
	if cfg.Node.Firecracker == nil {
		return nil
	}

	bridges := []string{cfg.Node.Firecracker.Bridge}
	if b := cfg.Node.Firecracker.UntrustedBridge; b != "" {
		bridges = append(bridges, b)
	}

	return bridges
}

// reportGuestSourcesWith is reportGuestSources over its reads: a bridge's subnet as the kernel
// holds its address, and the guard's judgement of it.
func reportGuestSourcesWith(ctx context.Context, env cli.Env, bridges []string,
	subnetOf func(string) (netip.Prefix, error), check func(context.Context, string, netip.Prefix) error,
) {
	for _, bridge := range bridges {
		subnet, err := subnetOf(bridge)
		if err != nil {
			fmt.Fprintf(env.Stdout, "network  WARN whether %s's guests are kept to their own addresses could not be "+
				"told: %v\n", bridge, err)

			continue
		}

		switch err := check(ctx, bridge, subnet); {
		case errors.Is(err, egress.ErrGuestSourcesUnknown):
			fmt.Fprintf(env.Stdout, "network  WARN whether %s's guests are kept to their own addresses could not be "+
				"told: %v\n", bridge, err)

			continue
		case err != nil:
			fmt.Fprintf(env.Stdout, "network  WARN %s's guests may send from an address they choose: %v; converge "+
				"the host role from this release, with %s in billet_networks (#1404)\n", bridge, err, bridge)

			continue
		}

		fmt.Fprintf(env.Stdout, "network  %s's guests are kept to %s by the host's guard\n", bridge, subnet.Masked())
	}
}

// bridgeSubnet is bridge's IPv4 subnet as the kernel holds its one IPv4 address.
func bridgeSubnet(bridge string) (netip.Prefix, error) {
	iface, err := net.InterfaceByName(bridge)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("read %s: %w", bridge, err)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("read %s's addresses: %w", bridge, err)
	}

	var found []netip.Prefix

	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}

		addr, ok := netip.AddrFromSlice(ipnet.IP)
		if !ok || !addr.Unmap().Is4() {
			continue
		}

		// AN IPv4 ADDRESS'S OWN MASK ALONE: an IPv4-mapped IPv6 address carries a 128-bit one.
		ones, bits := ipnet.Mask.Size()
		if bits != 32 {
			continue
		}

		found = append(found, netip.PrefixFrom(addr.Unmap(), ones))
	}

	switch len(found) {
	case 0:
		return netip.Prefix{}, fmt.Errorf("%s holds no IPv4 address", bridge)
	case 1:
		return found[0], nil
	}

	return netip.Prefix{}, errors.New(bridge + " holds more than one IPv4 address, so which is its guests' could " +
		"not be told")
}
