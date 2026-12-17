//go:build linux

package egress

import (
	"bufio"
	"bytes"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// forgedSourceComment names the host role's drops of a bridge guest's packet from a source
// outside its bridge's subnet, in input and forward (network.nft.j2, #1404).
const forgedSourceComment = "billet guest forged source"

// A BRIDGE GUEST'S PACKET FROM A SOURCE IT CHOSE NEITHER LEAVES THE HOST NOR REACHES IT (#1404).
// The guard's masquerade rewrites only a source inside the bridge's subnet, and Ubuntu's loose
// rp_filter, which the role does not change, admits any source the host has a route back to: a
// forwarded packet would leave un-NATed, and the host's answer to one asked of it would be
// masqueraded to the address the guest chose. Here, with rp_filter 2 as Ubuntu sets it and the
// guard as the role renders it, a guest's datagrams from its own address leave masqueraded and
// reach the host's resolver port, and those from an address it chose do neither, counted by the
// drops; with the drops taken away, both get through, which is what they are for.
//
// IN NAMESPACES IT MAKES INSIDE ITS SANDBOX (#1299), the host's among them, so the guard it loads
// is the role's whole and nothing of the sandbox's is changed. BILLET_TEST_ROLE_GUARD_FORGED names
// network.nft.j2 rendered with the role's default billet_networks (billet0 at 172.31.0.1/24):
//
//	ansible localhost -c local -m ansible.builtin.template \
//	    -a "src=roles/host/templates/network.nft.j2 dest=/tmp/guard.nft" -e @vars.json
//	sudo BILLET_TEST_EGRESS_NETNS=1 BILLET_TEST_ROLE_GUARD_FORGED=/tmp/guard.nft \
//	    go test -run TestRealTheRolesGuardKeepsAGuestToItsBridgesSubnet ./internal/egress
func TestRealTheRolesGuardKeepsAGuestToItsBridgesSubnet(t *testing.T) { //nolint:paralleltest // it runs in a sandbox of its own, entered once.
	path := os.Getenv("BILLET_TEST_ROLE_GUARD_FORGED")
	if path == "" {
		t.Skip("set BILLET_TEST_ROLE_GUARD_FORGED to network.nft.j2 rendered with the role's default networks")
	}

	if _, ok := enterRealHost(t); !ok {
		return
	}

	tag := requireRealHost(t)

	const bridge = "billet0"

	var (
		gateway = netip.MustParseAddr("172.31.0.1")
		own     = netip.MustParseAddr("172.31.0.10")
		chosen  = netip.MustParseAddr("203.0.113.9")
		uplink  = netip.MustParseAddr("192.0.2.1")
		outside = netip.MustParseAddr("192.0.2.2")
	)

	hostNS, guestNS, outsideNS := "egress-fsh-"+tag, "egress-fsg-"+tag, "egress-fso-"+tag

	// EACH NAMESPACE TAKEN AWAY ONLY ONCE THIS RUN HAS MADE IT, and with it every device, route
	// and table made in it.
	for _, ns := range []string{hostNS, guestNS, outsideNS} {
		sh(t, "ip", "netns", "add", ns)
		t.Cleanup(func() { takeAway("ip", "netns", "del", ns) })
	}

	host := func(args ...string) {
		t.Helper()
		sh(t, append([]string{"ip", "netns", "exec", hostNS}, args...)...)
	}

	host("ip", "link", "set", "lo", "up")
	host("ip", "link", "add", bridge, "type", "bridge")
	host("ip", "addr", "add", gateway.String()+"/24", "dev", bridge)
	host("ip", "link", "set", bridge, "up")

	host("ip", "link", "add", "port", "type", "veth", "peer", "name", "eth0", "netns", guestNS)
	host("ip", "link", "set", "port", "master", bridge)
	host("ip", "link", "set", "port", "up")
	sh(t, "ip", "-n", guestNS, "link", "set", "lo", "up")
	sh(t, "ip", "-n", guestNS, "addr", "add", own.String()+"/24", "dev", "eth0")
	sh(t, "ip", "-n", guestNS, "addr", "add", chosen.String()+"/32", "dev", "eth0")
	sh(t, "ip", "-n", guestNS, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", guestNS, "route", "add", "default", "via", gateway.String(), "src", own.String())

	// THE OUTSIDE TAKES WHATEVER LEAVES THE HOST: a route back to anything and no filter of its
	// own, so what arrives is what the host sent.
	host("ip", "link", "add", "uplink", "type", "veth", "peer", "name", "eth0", "netns", outsideNS)
	host("ip", "addr", "add", uplink.String()+"/24", "dev", "uplink")
	host("ip", "link", "set", "uplink", "up")
	host("ip", "route", "add", "default", "via", outside.String())
	sh(t, "ip", "-n", outsideNS, "link", "set", "lo", "up")
	sh(t, "ip", "-n", outsideNS, "addr", "add", outside.String()+"/24", "dev", "eth0")
	sh(t, "ip", "-n", outsideNS, "link", "set", "eth0", "up")
	sh(t, "ip", "-n", outsideNS, "route", "add", "default", "via", uplink.String())

	for _, conf := range []string{"all", "default", "eth0"} {
		sh(t, "ip", "netns", "exec", outsideNS, "sysctl", "-qw", "net.ipv4.conf."+conf+".rp_filter=0")
	}

	// THE HOST AS UBUNTU LEAVES IT: loose reverse-path filtering on every interface.
	host("sysctl", "-qw", "net.ipv4.ip_forward=1")

	for _, conf := range []string{"all", "default", bridge, "uplink"} {
		host("sysctl", "-qw", "net.ipv4.conf."+conf+".rp_filter=2")
	}

	host("nft", "-f", path)

	// TWO LISTENERS: outside, for what the host forwards, and the host's own on the bridge at the
	// resolver's port, which the guard admits a guest to, for what reaches the host.
	beyond := listenUDPIn(t, outsideNS, netip.AddrPortFrom(outside, 9999))
	resolver := listenUDPIn(t, hostNS, netip.AddrPortFrom(gateway, 53))

	// arrived sends a datagram from each source in the guest to l's address, and answers the
	// source each arrived with, by the source it was sent from.
	arrived := func(l *net.UDPConn, from ...netip.Addr) map[netip.Addr]netip.Addr {
		t.Helper()

		local, ok := l.LocalAddr().(*net.UDPAddr)
		if !ok {
			t.Fatalf("a UDP listener's address is a %T", l.LocalAddr())
		}

		to := local.AddrPort()

		for _, src := range from {
			var sendErr error

			inNamespace(t, guestNS, func() {
				c, err := net.DialUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(src, 0)),
					net.UDPAddrFromAddrPort(to))
				if err != nil {
					sendErr = err

					return
				}

				_, sendErr = c.Write([]byte(src.String()))
				_ = c.Close()
			})

			if sendErr != nil {
				t.Fatalf("send from %s to %s: %v", src, to, sendErr)
			}
		}

		got := map[netip.Addr]netip.Addr{}
		buf := make([]byte, 64)

		for {
			if err := l.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}

			n, addr, err := l.ReadFromUDPAddrPort(buf)
			if err != nil {
				return got
			}

			sent, perr := netip.ParseAddr(string(buf[:n]))
			if perr != nil {
				t.Fatalf("a datagram at %s that no guest sent: %q", to, buf[:n])
			}

			got[sent] = addr.Addr().Unmap()
		}
	}

	forwarded := arrived(beyond, own, chosen)

	if src, ok := forwarded[own]; !ok || src != uplink {
		t.Fatalf("the guest's own datagram arrived outside %v (from %s); want it, masqueraded to %s", ok, src, uplink)
	}

	if src, ok := forwarded[chosen]; ok {
		t.Fatalf("the guest's datagram from %s it chose arrived outside from %s; want it dropped", chosen, src)
	}

	asked := arrived(resolver, own, chosen)

	if src, ok := asked[own]; !ok || src != own {
		t.Fatalf("the guest's own datagram reached the host's resolver port %v (from %s); want it", ok, src)
	}

	if src, ok := asked[chosen]; ok {
		t.Fatalf("the guest's datagram from %s it chose reached the host's resolver port from %s; want it "+
			"dropped, or the host's answer would go to the address it chose", chosen, src)
	}

	// EACH CHAIN'S DROP COUNTED ITS ONE, so the drops, and nothing else of the guard's or the
	// kernel's, are what stopped them; taken away, both get through.
	for _, chain := range []string{"forward", "input"} {
		handles, dropped := forgedSourceRules(t, hostNS, chain, bridge)
		if len(handles) != 1 || dropped != 1 {
			t.Fatalf("the rendered guard's %q drop in %s counted %d packets in %d rules; want one rule, which "+
				"counted the chosen source's one", forgedSourceComment, chain, dropped, len(handles))
		}

		host("nft", "delete", "rule", "inet", "billet_guard", chain, "handle", handles[0])
	}

	if src, ok := arrived(beyond, chosen)[chosen]; !ok || src != chosen {
		t.Fatalf("without the drop, the guest's datagram from %s arrived outside %v (from %s); want it out "+
			"un-NATed, which is what the drop is for", chosen, ok, src)
	}

	if src, ok := arrived(resolver, chosen)[chosen]; !ok || src != chosen {
		t.Fatalf("without the drop, the guest's datagram from %s reached the host's resolver port %v (from %s); "+
			"want it there, which is what the drop is for", chosen, ok, src)
	}
}

// listenUDPIn listens for UDP at addr in the namespace ns, closed when the test ends.
func listenUDPIn(t *testing.T, ns string, addr netip.AddrPort) *net.UDPConn {
	t.Helper()

	var (
		l   *net.UDPConn
		err error
	)

	inNamespace(t, ns, func() {
		l, err = net.ListenUDP("udp4", net.UDPAddrFromAddrPort(addr))
	})

	if err != nil {
		t.Fatalf("listen at %s in %s: %v", addr, ns, err)
	}

	t.Cleanup(func() { _ = l.Close() })

	return l
}

// forgedSourceRules answers the handles of the guard's forged-source drops for bridge in chain of ns
// and how many packets they counted, from the chain's listing: the role's defaults render one for
// each of their bridges.
func forgedSourceRules(t *testing.T, ns, chain, bridge string) ([]string, int) {
	t.Helper()

	listing, err := exec.CommandContext(t.Context(), "ip", "netns", "exec", ns, "nft", "-a", "list", "chain",
		"inet", "billet_guard", chain).Output()
	if err != nil {
		t.Fatalf("list the guard's %s chain: %v", chain, err)
	}

	var (
		handles []string
		dropped int
	)

	scanner := bufio.NewScanner(bytes.NewReader(listing))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, `comment "`+forgedSourceComment+`"`) ||
			!strings.Contains(line, `iifname "`+bridge+`"`) {
			continue
		}

		fields := strings.Fields(line)
		handles = append(handles, fields[len(fields)-1])

		for i, f := range fields {
			if f == "packets" && i+1 < len(fields) {
				n, err := strconv.Atoi(fields[i+1])
				if err != nil {
					t.Fatalf("a counter that is not a number: %q", line)
				}

				dropped += n
			}
		}
	}

	return handles, dropped
}
