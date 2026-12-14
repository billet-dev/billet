package firecracker

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"testing"

	"golang.org/x/sys/unix"
)

// sendSpoofed sends one TCP segment with SYN and FIN, from src to dst, as a raw packet from inside the
// named namespace: a packet conntrack judges invalid, which the namespace's masquerade does not translate,
// so it leaves the namespace with the source it was written with (#2088).
func sendSpoofed(t *testing.T, ns string, src netip.Addr, dst netip.AddrPort) {
	t.Helper()

	var sendErr error

	inNamed(t, ns, func() {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW, unix.IPPROTO_RAW)
		if err != nil {
			sendErr = err

			return
		}
		defer unix.Close(fd)

		// AN IPv4 HEADER (the kernel fills its checksum and id with IP_HDRINCL) and a TCP header of SYN|FIN.
		pkt := make([]byte, 40)
		pkt[0], pkt[8], pkt[9] = 0x45, 64, unix.IPPROTO_TCP
		binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
		s, d := src.As4(), dst.Addr().As4()
		copy(pkt[12:16], s[:])
		copy(pkt[16:20], d[:])
		binary.BigEndian.PutUint16(pkt[20:22], 40001)
		binary.BigEndian.PutUint16(pkt[22:24], dst.Port())
		pkt[32], pkt[33] = 5<<4, 0x03
		binary.BigEndian.PutUint16(pkt[34:36], 1024)

		sendErr = unix.Sendto(fd, pkt, 0, &unix.SockaddrInet4{Addr: d})
	})

	if sendErr != nil {
		t.Fatalf("send a spoofed packet from %s: %v", ns, sendErr)
	}
}

// counterOf is the packet count of the first rule in an nft JSON listing whose expression match accepts.
func counterOf(t *testing.T, listing []byte, match func(expr string) bool) int64 {
	t.Helper()

	var doc struct {
		Nftables []struct {
			Rule *struct {
				Expr []map[string]any `json:"expr"`
			} `json:"rule"`
		} `json:"nftables"`
	}

	if err := json.Unmarshal(listing, &doc); err != nil {
		t.Fatal(err)
	}

	for _, entry := range doc.Nftables {
		if entry.Rule == nil || !match(fmt.Sprint(entry.Rule.Expr)) {
			continue
		}

		for _, expr := range entry.Rule.Expr {
			if c, ok := expr["counter"].(map[string]any); ok {
				if packets, ok := c["packets"].(float64); ok {
					return int64(packets)
				}
			}
		}
	}

	t.Fatalf("no counted rule of that kind in: %s", listing)

	return 0
}
