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

// forgedSourceComment names the host role's drop of a bridge guest's packet from a source
// outside its bridge's subnet (network.nft.j2, #1404).
const forgedSourceComment = "billet guest forged source"

// A BRIDGE GUEST'S PACKET FROM A SOURCE IT CHOSE NEVER LEAVES THE HOST (#1404). The guard's
// masquerade rewrites only a source inside the bridge's subnet, and Ubuntu's loose rp_filter,
// which the role does not change, forwards any source the host has a route back to, so the role's
// guard drops it. Here, with rp_filter 2 as Ubuntu sets it and the guard as the role renders it, a
// guest's datagram from its own address leaves masqueraded and one from an address it chose does
// not, counted by the drop; with the drop taken away, the chosen address leaves the uplink as it
// is, which is what the drop is for.
//
// EVERYTHING IN NAMESPACES IT MAKES AND THROWS AWAY, the host's among them: it changes routes,
// sysctls and the guard's tables, none of them in the machine's own namespace, so it needs no
// sandbox's uplink and runs where a sandbox has none (a host whose FORWARD policy is Docker's
// DROP). BILLET_TEST_ROLE_GUARD_FORGED names network.nft.j2 rendered with the role's default
// billet_networks (billet0 at 172.31.0.1/24):
//
//	ansible localhost -c local -m ansible.builtin.template \
//	    -a "src=roles/host/templates/network.nft.j2 dest=/tmp/guard.nft" -e @vars.json
//	sudo BILLET_TEST_ROLE_GUARD_FORGED=/tmp/guard.nft \
//	    go test -run TestRealTheRolesGuardKeepsAGuestToItsBridgesSubnet ./internal/egress
func TestRealTheRolesGuardKeepsAGuestToItsBridgesSubnet(t *testing.T) {
	t.Parallel()

	path := os.Getenv("BILLET_TEST_ROLE_GUARD_FORGED")
	if path == "" {
		t.Skip("set BILLET_TEST_ROLE_GUARD_FORGED to network.nft.j2 rendered with the role's default networks")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: this creates namespaces, devices and firewall tables")
	}

	for _, bin := range []string{"nft", "ip"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed: %v", bin, err)
		}
	}

	tag := strconv.Itoa(os.Getpid())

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

	var (
		listener  *net.UDPConn
		listenErr error
	)

	inNamespace(t, outsideNS, func() {
		listener, listenErr = net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(outside, 9999)))
	})

	if listenErr != nil {
		t.Fatalf("listen outside: %v", listenErr)
	}

	t.Cleanup(func() { _ = listener.Close() })

	// arrived sends one datagram from each source in the guest and answers the source each
	// arrived outside with, by the source it was sent from.
	arrived := func(from ...netip.Addr) map[netip.Addr]netip.Addr {
		t.Helper()

		for _, src := range from {
			var sendErr error

			inNamespace(t, guestNS, func() {
				c, err := net.DialUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(src, 0)),
					net.UDPAddrFromAddrPort(netip.AddrPortFrom(outside, 9999)))
				if err != nil {
					sendErr = err

					return
				}

				_, sendErr = c.Write([]byte(src.String()))
				_ = c.Close()
			})

			if sendErr != nil {
				t.Fatalf("send from %s: %v", src, sendErr)
			}
		}

		got := map[netip.Addr]netip.Addr{}
		buf := make([]byte, 64)

		for {
			if err := listener.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}

			n, addr, err := listener.ReadFromUDPAddrPort(buf)
			if err != nil {
				return got
			}

			sent, perr := netip.ParseAddr(string(buf[:n]))
			if perr != nil {
				t.Fatalf("a datagram outside that no guest sent: %q", buf[:n])
			}

			got[sent] = addr.Addr().Unmap()
		}
	}

	got := arrived(own, chosen)

	if src, ok := got[own]; !ok || src != uplink {
		t.Fatalf("the guest's own datagram arrived %v (from %s); want it, masqueraded to %s", ok, src, uplink)
	}

	if src, ok := got[chosen]; ok {
		t.Fatalf("the guest's datagram from %s it chose arrived outside from %s; want it dropped", chosen, src)
	}

	handles, dropped := forgedSourceRules(t, hostNS)
	if len(handles) == 0 || dropped == 0 {
		t.Fatalf("the rendered guard's %q drop counted %d packets in %d rules; want the chosen source's", forgedSourceComment,
			dropped, len(handles))
	}

	// AND WITHOUT IT, the chosen source leaves the host as it is: the drop, not anything else of the
	// guard's or the kernel's, is what kept it in.
	for _, h := range handles {
		host("nft", "delete", "rule", "inet", "billet_guard", "forward", "handle", h)
	}

	if src, ok := arrived(chosen)[chosen]; !ok || src != chosen {
		t.Fatalf("without the drop, the guest's datagram from %s arrived %v (from %s); want it out un-NATed, "+
			"which is what the drop is for", chosen, ok, src)
	}
}

// forgedSourceRules answers the handles of the guard's forged-source drops in ns and how many
// packets they counted, from the forward chain's listing.
func forgedSourceRules(t *testing.T, ns string) ([]string, int) {
	t.Helper()

	listing, err := exec.CommandContext(t.Context(), "ip", "netns", "exec", ns, "nft", "-a", "list", "chain",
		"inet", "billet_guard", "forward").Output()
	if err != nil {
		t.Fatalf("list the guard's forward chain: %v", err)
	}

	var (
		handles []string
		dropped int
	)

	scanner := bufio.NewScanner(bytes.NewReader(listing))
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.Contains(line, `comment "`+forgedSourceComment+`"`) {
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
