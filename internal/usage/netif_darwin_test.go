//go:build darwin

package usage

import (
	"net"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ifmibdata is the kernel's answer for one interface, with the given counters.
func ifmibdata(name string, ibytes, obytes, ipackets, opackets uint64) []byte {
	d := unix.IfData64{Ibytes: ibytes, Obytes: obytes, Ipackets: ipackets, Opackets: opackets}
	size := int(unsafe.Sizeof(d))
	raw := make([]byte, ifmibCounters+size)
	copy(raw, name)
	copy(raw[ifmibCounters:], unsafe.Slice((*byte)(unsafe.Pointer(&d)), size))

	return raw
}

// A COUNTER PAST 2^32 IS READ WHOLE, and only from an answer for the interface asked.
func TestAnInterfacesCountersAreReadWhole(t *testing.T) {
	t.Parallel()

	raw := ifmibdata("vmenet0", 1_986_476_340, 5_008_578_642, 1644, 13931)

	v, err := countersOf(raw, "vmenet0")
	if err != nil || v != [4]int64{1_986_476_340, 5_008_578_642, 1644, 13931} {
		t.Errorf("read %v (%v)", v, err)
	}
	if v, err := countersOf(raw, "vmenet1"); err == nil || !strings.Contains(err.Error(), `"vmenet0", not vmenet1`) {
		t.Errorf("another interface's counters were read: %v (%v)", v, err)
	}
	if v, err := countersOf(raw[:len(raw)-1], "vmenet0"); err == nil || !strings.Contains(err.Error(), "shorter than") {
		t.Errorf("a short answer was read: %v (%v)", v, err)
	}
}

// THE RUNNING KERNEL'S COUNTERS MOVE WITH WHAT CROSSES THE INTERFACE: traffic
// sent over the loopback is counted on lo0, in and out.
func TestTheKernelsInterfaceCountersMove(t *testing.T) {
	t.Parallel()

	before, err := interfaceCounters("lo0")
	if err != nil {
		t.Fatalf("read lo0: %v", err)
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer conn.Close()
	self, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("the socket's address is a %T", conn.LocalAddr())
	}
	payload := []byte(strings.Repeat("x", 1000))
	for range 100 {
		if _, err := conn.WriteToUDP(payload, self); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	after, err := interfaceCounters("lo0")
	if err != nil {
		t.Fatalf("read lo0 again: %v", err)
	}
	for i, what := range []string{"bytes in", "bytes out", "packets in", "packets out"} {
		want := int64(100_000)
		if i >= 2 {
			want = 100
		}
		if got := after[i] - before[i]; got < want {
			t.Errorf("lo0's %s moved %d, want at least %d", what, got, want)
		}
	}
	// EXACT, NOT THE ROUNDED COUNT macOS gives a program that is not Apple's elsewhere:
	// one byte at a time, so twenty readings in a row are of whole KiB only if it rounds.
	var exact [2]bool
	for range 20 {
		if _, err := conn.WriteToUDP([]byte("x"), self); err != nil {
			t.Fatalf("send: %v", err)
		}
		v, err := interfaceCounters("lo0")
		if err != nil {
			t.Fatalf("read lo0: %v", err)
		}
		for i := range exact {
			exact[i] = exact[i] || v[i]%1024 != 0
		}
	}
	if exact != [2]bool{true, true} {
		t.Errorf("lo0's bytes in and out were ever not a multiple of 1024: %v, so the kernel rounds them", exact)
	}
	if _, err := interfaceCounters("vmenet9999"); err == nil || !strings.Contains(err.Error(), "find interface vmenet9999") {
		t.Errorf("an interface that does not exist answered %v", err)
	}
}
