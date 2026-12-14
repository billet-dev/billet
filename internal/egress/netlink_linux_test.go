package egress

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/workspacenet"
)

// The recorded dumps in testdata/netlink are a real kernel's answers (billet-testenv, Linux
// 7.0.0-1018-aws, 2026-12-06), each file one receive, to an address dump and a route dump in a network
// namespace holding loopback; a dummy link d0 with 192.0.2.10/24 and 198.51.100.7/24 added with
// noprefixroute; 203.0.113.0/24 on d0 in table 100; and 10.99.0.0/16 via 192.0.2.1. Each dump's
// messages came in one receive and its NLMSG_DONE, status 0, in a second.

// recorded is the receives of a recorded dump, and the sequence and port its messages carry.
func recorded(tb testing.TB, name string) ([][]byte, uint32, uint32) {
	tb.Helper()

	var recvs [][]byte

	for i := 0; ; i++ {
		b, err := os.ReadFile(filepath.Join("testdata", "netlink", name+"-"+strconv.Itoa(i)+".bin"))
		if os.IsNotExist(err) {
			break
		}

		if err != nil {
			tb.Fatal(err)
		}

		recvs = append(recvs, b)
	}

	if len(recvs) == 0 || len(recvs[0]) < unix.NLMSG_HDRLEN {
		tb.Fatalf("no recorded %s dump", name)
	}

	return recvs, binary.NativeEndian.Uint32(recvs[0][8:12]), binary.NativeEndian.Uint32(recvs[0][12:16])
}

// readRecorded reads a recorded dump's receives as nlDump reads a socket's.
func readRecorded(t *testing.T, name, what string) []nlMessage {
	t.Helper()

	recvs, seq, pid := recorded(t, name)
	d := &dumpReader{what: what, seq: seq, pid: pid}

	for _, r := range recvs {
		if err := d.read(r); err != nil {
			t.Fatalf("a recorded %s dump: %v", name, err)
		}
	}

	if !d.done {
		t.Fatalf("a recorded %s dump did not end", name)
	}

	return d.msgs
}

// A REAL KERNEL'S DUMPS READ AS THE HOST'S NETWORKS (#1472): its addresses with their networks, loopback's
// left out, an address added with noprefixroute among them, whose network no route names, so the address
// dump is the only read that sees it; its routes with no gateway in every table, a gateway's left out.
func TestTheRecordedDumpsReadAsTheHostsNetworks(t *testing.T) {
	t.Parallel()

	addrs, err := addressesOf(readRecorded(t, "addr", addressesWhat))
	if err != nil {
		t.Fatal(err)
	}

	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24"), netip.MustParsePrefix("198.51.100.7/24")}; !slices.Equal(addrs, want) {
		t.Errorf("the recorded addresses read as %v, want %v", addrs, want)
	}

	routes, err := routesOf(readRecorded(t, "route", routesWhat))
	if err != nil {
		t.Fatal(err)
	}

	slices.SortFunc(routes, netip.Prefix.Compare)

	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("203.0.113.0/24")}; !slices.Equal(routes, want) {
		t.Errorf("the recorded routes read as %v, want %v", routes, want)
	}

	if slices.ContainsFunc(routes, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr("198.51.100.7")) }) {
		t.Error("a route names the noprefixroute address's network, so this recording proves nothing of it")
	}

	// A GUEST ROUTED BY MAIN IS REFUSED TABLE 100'S NETWORK TOO (#2088), by a device no link dump named
	// here, which is never taken for a tunnel's.
	tables, err := tableRoutesOf(readRecorded(t, "route", routesWhat), nil)
	if err != nil {
		t.Fatal(err)
	}

	slices.SortFunc(tables.narrow, netip.Prefix.Compare)

	if !slices.Equal(tables.narrow, routes) {
		t.Errorf("the recorded narrow routes read as %v, want %v", tables.narrow, routes)
	}
}

// nlHeader is a message's header of kind and flags for seq and pid, its length n.
func nlHeader(n int, kind, flags uint16, seq, pid uint32) []byte {
	h := make([]byte, unix.NLMSG_HDRLEN)
	binary.NativeEndian.PutUint32(h[0:4], uint32(n))
	binary.NativeEndian.PutUint16(h[4:6], kind)
	binary.NativeEndian.PutUint16(h[6:8], flags)
	binary.NativeEndian.PutUint32(h[8:12], seq)
	binary.NativeEndian.PutUint32(h[12:16], pid)

	return h
}

// nlMsg is a whole message of kind for seq 1 and pid 7, its body padded.
func nlMsg(kind, flags uint16, body []byte) []byte {
	m := slices.Concat(nlHeader(unix.NLMSG_HDRLEN+len(body), kind, flags, 1, 7), body)
	for len(m)%4 != 0 {
		m = append(m, 0)
	}

	return m
}

// nlDone is a dump's end with status.
func nlDone(status int32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, uint32(status))

	return nlMsg(unix.NLMSG_DONE, unix.NLM_F_MULTI, b)
}

// anAddress is an address message: an ifaddrmsg for family and prefix length, then attrs.
func anAddress(family, prefixLen uint8, attrs ...[]byte) []byte {
	return nlMsg(unix.RTM_NEWADDR, unix.NLM_F_MULTI, slices.Concat(append([][]byte{{family, prefixLen, 0, 0, 0, 0, 0, 0}},
		attrs...)...))
}

func addrAttr(kind uint16, addr string) []byte {
	a := netip.MustParseAddr(addr).As4()

	return routeAttr(kind, a[:])
}

// A DUMP THAT CANNOT BE READ WHOLE IS COULD-NOT-TELL (#1472), an address dump's as a route dump's: one
// that does not end, ends with an error or too short to say, is refused, overran, changed under its
// read, goes on past its end, holds another request's message, a fragment shorter than a header, a
// message or padding that does not fit, or an attribute that does not; and one whose end comes in a
// receive of its own reads whole.
func TestADumpThatCannotBeReadWholeIsCouldNotTell(t *testing.T) {
	t.Parallel()

	one := anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_ADDRESS, "192.0.2.10"), addrAttr(unix.IFA_LOCAL, "192.0.2.10"))
	short := nlHeader(unix.NLMSG_HDRLEN, unix.NLMSG_DONE, 0, 1, 7)

	for name, c := range map[string]struct {
		recvs [][]byte
		want  string
	}{
		"no end":               {[][]byte{one}, ""},
		"an end with an error": {[][]byte{slices.Concat(one, nlDone(-16))}, "ended its list"},
		"an end too short":     {[][]byte{slices.Concat(one, short)}, "ended its list"},
		"refused":              {[][]byte{nlMsg(unix.NLMSG_ERROR, 0, make([]byte, 20))}, "refused to list"},
		"an overrun":           {[][]byte{slices.Concat(one, nlMsg(unix.NLMSG_OVERRUN, 0, nil))}, "overran"},
		"changed under it": {[][]byte{slices.Concat(nlMsg(unix.RTM_NEWADDR, unix.NLM_F_MULTI|nlmFDumpIntr,
			one[unix.NLMSG_HDRLEN:]), nlDone(0))}, "changed while"},
		"past its end":                 {[][]byte{slices.Concat(one, nlDone(0)), one}, "past its end"},
		"past its end in its receive":  {[][]byte{slices.Concat(one, nlDone(0), one)}, "past its end"},
		"another request's sequence":   {[][]byte{slices.Concat(nlHeader(20, unix.NLMSG_DONE, 0, 2, 7), make([]byte, 4))}, "another request"},
		"another port":                 {[][]byte{slices.Concat(nlHeader(20, unix.NLMSG_DONE, 0, 1, 8), make([]byte, 4))}, "another request"},
		"a fragment after a message":   {[][]byte{slices.Concat(one, []byte{1, 2, 3})}, "shorter than its header"},
		"a message that does not fit":  {[][]byte{slices.Concat(nlHeader(64, unix.RTM_NEWADDR, 0, 1, 7), make([]byte, 8))}, "does not fit"},
		"a length shorter than a head": {[][]byte{nlHeader(8, unix.RTM_NEWADDR, 0, 1, 7)}, "does not fit"},
		"padding that does not fit": {[][]byte{slices.Concat(nlHeader(18, unix.RTM_NEWADDR, 0, 1, 7), []byte{1, 2, 3})},
			"padding does not fit"},
	} {
		d := &dumpReader{what: addressesWhat, seq: 1, pid: 7}

		var err error

		for _, r := range c.recvs {
			if err = d.read(r); err != nil {
				break
			}
		}

		// NO END IS A DUMP NOT DONE, which receiveDump reads on until its deadline.
		if c.want == "" {
			if err != nil || d.done {
				t.Errorf("%s: read as %v, done %t, want read on, not done", name, err, d.done)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: read as %v, want refused saying %q", name, err, c.want)
		}

		// ONLY A DUMP THE TABLES CHANGED UNDER IS THE ONE nlDump ASKS AGAIN.
		if changed := c.want == "changed while"; errors.Is(err, errDumpChanged) != changed {
			t.Errorf("%s: read as %v, which is a dump that changed: %t, want %t", name, err, !changed, changed)
		}
	}

	// ITS END IN A RECEIVE OF ITS OWN, as a real kernel sends it, beside a message of another kind, which
	// says nothing of the addresses; and an end longer than its status, unpadded as a receive's last bytes.
	unpadded := slices.Concat(nlHeader(unix.NLMSG_HDRLEN+5, unix.NLMSG_DONE, unix.NLM_F_MULTI, 1, 7), make([]byte, 5))
	d := &dumpReader{what: addressesWhat, seq: 1, pid: 7}

	// A LINK'S MESSAGE, shaped as an address's, is no address.
	link := nlMsg(unix.RTM_NEWLINK, unix.NLM_F_MULTI, anAddress(unix.AF_INET, 24,
		addrAttr(unix.IFA_LOCAL, "192.0.2.99"))[unix.NLMSG_HDRLEN:])

	for _, r := range [][]byte{one, link, unpadded} {
		if err := d.read(r); err != nil {
			t.Fatal(err)
		}
	}

	if got, err := addressesOf(d.msgs); err != nil || !d.done || !slices.Equal(got, []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24")}) {
		t.Fatalf("a dump ended in a receive of its own read as %v (%v, done %t)", got, err, d.done)
	}
}

// AN ADDRESS READS AS ITS LOCAL ADDRESS AND ITS NETWORK, OR NOT AT ALL (#1472): a point-to-point one as its
// own end, never its peer's; one with only IFA_ADDRESS as that; loopback's and another family's left out;
// and one too short, wider than /32, of an address that is not four bytes, naming none, or with an
// attribute that does not fit its message, refused.
func TestAnAddressReadsAsItsLocalAddressOrNotAtAll(t *testing.T) {
	t.Parallel()

	body := func(m []byte) []byte { return m[unix.NLMSG_HDRLEN:] }

	for name, c := range map[string]struct {
		msg  []byte
		want string
		err  string
	}{
		"point to point": {msg: anAddress(unix.AF_INET, 32, addrAttr(unix.IFA_ADDRESS, "10.0.0.2"),
			addrAttr(unix.IFA_LOCAL, "10.0.0.1")), want: "10.0.0.1/32"},
		"its address alone": {msg: anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_ADDRESS, "192.0.2.10")), want: "192.0.2.10/24"},
		// A TYPE WITH ITS FLAGS is the type.
		"a flagged type": {msg: anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_LOCAL|0x4000, "192.0.2.10")),
			want: "192.0.2.10/24"},
		// UNPADDED AS THE MESSAGE'S LAST: a three-byte label, its padding absent.
		"an unpadded last attribute": {msg: slices.Concat(nlHeader(unix.NLMSG_HDRLEN+8+8+7, unix.RTM_NEWADDR, 0, 1, 7),
			[]byte{unix.AF_INET, 24, 0, 0, 0, 0, 0, 0}, addrAttr(unix.IFA_LOCAL, "192.0.2.10"),
			[]byte{7, 0, unix.IFA_LABEL, 0, 'd', '0', 0}), want: "192.0.2.10/24"},
		"loopback's":       {msg: anAddress(unix.AF_INET, 8, addrAttr(unix.IFA_LOCAL, "127.0.0.1"))},
		"another family's": {msg: anAddress(unix.AF_INET6, 64)},
		"shorter than a head": {msg: nlMsg(unix.RTM_NEWADDR, 0, []byte{unix.AF_INET, 24}),
			err: "shorter than its header"},
		"wider than /32": {msg: anAddress(unix.AF_INET, 33, addrAttr(unix.IFA_LOCAL, "192.0.2.10")), err: "/33"},
		"three bytes":    {msg: anAddress(unix.AF_INET, 24, routeAttr(unix.IFA_LOCAL, []byte{1, 2, 3})), err: "not four bytes"},
		"sixteen bytes": {msg: anAddress(unix.AF_INET, 24, routeAttr(unix.IFA_LOCAL, make([]byte, 16))),
			err: "not four bytes"},
		"no address": {msg: anAddress(unix.AF_INET, 24, routeAttr(unix.IFA_LABEL, []byte("d0\x00"))), err: "names no address"},
		"an attribute that does not fit": {msg: anAddress(unix.AF_INET, 24, []byte{40, 0, 2, 0, 192, 0, 2, 10}),
			err: "does not fit"},
		// UNPADDED, so the two bytes are all that is left of it.
		"an attribute shorter than its header": {msg: slices.Concat(nlHeader(unix.NLMSG_HDRLEN+10, unix.RTM_NEWADDR, 0, 1, 7),
			[]byte{unix.AF_INET, 24, 0, 0, 0, 0, 0, 0, 1, 0}), err: "shorter than its header"},
	} {
		got, ok, err := localAddress(body(c.msg))

		switch {
		case c.err != "":
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: read as %v %t (%v), want refused saying %q", name, got, ok, err, c.err)
			}
		case c.want == "":
			if err != nil || ok {
				t.Errorf("%s: read as %v %t (%v), want left out", name, got, ok, err)
			}
		default:
			if err != nil || !ok || got != netip.MustParsePrefix(c.want) {
				t.Errorf("%s: read as %v %t (%v), want %s", name, got, ok, err, c.want)
			}
		}
	}
}

// A RECEIVE IS BOUNDED AND READ WHOLE (#1472): a socket that never answers holds the read no longer than its
// deadline, a piece larger than the buffer is refused rather than read in part, and a dump in pieces reads
// once its end comes. On a datagram socket pair, which stands in for the kernel's only where the sender is
// not checked.
func TestAReceiveIsBoundedAndReadWhole(t *testing.T) {
	t.Parallel()

	pair := func(t *testing.T) (int, int) {
		t.Helper()

		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			unix.Close(fds[0])
			unix.Close(fds[1])
		})

		return fds[0], fds[1]
	}

	one := anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_LOCAL, "192.0.2.10"))

	t.Run("silent", func(t *testing.T) {
		t.Parallel()

		r, _ := pair(t)
		errs := make(chan error, 1)

		// THE CLOCK STARTS BEFORE THE DEADLINE IS SET, so the wait measured is never longer than it was.
		start := time.Now()
		deadline := start.Add(100 * time.Millisecond)

		go func() {
			errs <- receiveDump(r, &dumpReader{what: addressesWhat, seq: 1, pid: 7}, deadline, 1024, false)
		}()

		select {
		case err := <-errs:
			if err == nil || !strings.Contains(err.Error(), "were not read within") {
				t.Fatalf("a socket that never answered read as %v", err)
			}

			// IT WAITED: a receive that never blocks would answer at once.
			if waited := time.Since(start); waited < 90*time.Millisecond {
				t.Fatalf("a read bounded at 100ms gave up after %s", waited)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a read bounded at 100ms was still waiting after 2s")
		}
	})

	t.Run("no end", func(t *testing.T) {
		t.Parallel()

		r, w := pair(t)
		if _, err := unix.Write(w, one); err != nil {
			t.Fatal(err)
		}

		d := &dumpReader{what: addressesWhat, seq: 1, pid: 7}

		err := receiveDump(r, d, time.Now().Add(100*time.Millisecond), 1024, false)
		if err == nil || !strings.Contains(err.Error(), "were not read within") || d.done {
			t.Fatalf("a dump with no end read as %v, done %t", err, d.done)
		}
	})

	t.Run("past its deadline", func(t *testing.T) {
		t.Parallel()

		r, w := pair(t)
		if _, err := unix.Write(w, slices.Concat(one, nlDone(0))); err != nil {
			t.Fatal(err)
		}

		d := &dumpReader{what: addressesWhat, seq: 1, pid: 7}

		err := receiveDump(r, d, time.Now().Add(-time.Second), 1024, false)
		if err == nil || !strings.Contains(err.Error(), "were not read within") || len(d.msgs) != 0 {
			t.Fatalf("a read past its deadline read as %v, %d messages", err, len(d.msgs))
		}
	})

	t.Run("truncated", func(t *testing.T) {
		t.Parallel()

		r, w := pair(t)
		if _, err := unix.Write(w, slices.Concat(one, nlDone(0))); err != nil {
			t.Fatal(err)
		}

		err := receiveDump(r, &dumpReader{what: addressesWhat, seq: 1, pid: 7}, time.Now().Add(5*time.Second), len(one), false)
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("a piece larger than the buffer read as %v", err)
		}
	})

	t.Run("in pieces", func(t *testing.T) {
		t.Parallel()

		r, w := pair(t)
		other := anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_LOCAL, "192.0.2.11"))

		for _, p := range [][]byte{one, other, nlDone(0)} {
			if _, err := unix.Write(w, p); err != nil {
				t.Fatal(err)
			}
		}

		d := &dumpReader{what: addressesWhat, seq: 1, pid: 7}
		if err := receiveDump(r, d, time.Now().Add(5*time.Second), 1024, false); err != nil {
			t.Fatal(err)
		}

		// EACH MESSAGE ITS OWN, whatever a later receive writes into the buffer.
		got, err := addressesOf(d.msgs)
		if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24"), netip.MustParsePrefix("192.0.2.11/24")}; err != nil ||
			!d.done || !slices.Equal(got, want) {
			t.Fatalf("a dump in pieces read as %v (%v, done %t), want %v", got, err, d.done, want)
		}
	})

	t.Run("not the kernel", func(t *testing.T) {
		t.Parallel()

		r, w := pair(t)
		if _, err := unix.Write(w, nlDone(0)); err != nil {
			t.Fatal(err)
		}

		err := receiveDump(r, &dumpReader{what: addressesWhat, seq: 1, pid: 7}, time.Now().Add(5*time.Second), 1024, true)
		if err == nil || !strings.Contains(err.Error(), "not from the kernel") {
			t.Fatalf("a piece from another socket read as %v", err)
		}
	})
}

// THE HOST'S OWN ADDRESS DUMP READS THROUGH THE REAL SOCKET (#1472), unprivileged, in the namespace the test
// runs in, changing nothing: every message an IPv4 address's, loopback's among them, and the read asks for
// the kernel as its sender.
func TestTheHostsAddressDumpReadsThroughItsSocket(t *testing.T) {
	t.Parallel()

	msgs, err := nlDump(unix.RTM_GETADDR, unix.AF_INET, addressesWhat)
	if err != nil {
		t.Fatal(err)
	}

	loopback := false

	for _, m := range msgs {
		if m.kind != unix.RTM_NEWADDR || len(m.data) < unix.SizeofIfAddrmsg || m.data[0] != unix.AF_INET {
			t.Fatalf("an IPv4 address dump holds a message of kind %d, family %v", m.kind, m.data[:min(1, len(m.data))])
		}

		attrs, err := nlAttrs(m.data[unix.SizeofIfAddrmsg:])
		if err != nil {
			t.Fatal(err)
		}

		loopback = loopback || slices.ContainsFunc(attrs, func(a nlAttr) bool {
			return a.kind == unix.IFA_LOCAL && slices.Equal(a.value, []byte{127, 0, 0, 1})
		})
	}

	if !loopback {
		t.Fatal("the host's address dump does not name loopback's address")
	}

	src, err := os.ReadFile("netlink_linux.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src), "receiveDump(fd, d, deadline, nlReceiveSize, true)") {
		t.Fatal("the production read does not require the kernel as its sender")
	}

	if !strings.Contains(string(src), "return retryChanged(time.Now().Add(nlDumpBound), func(deadline time.Time)") {
		t.Fatal("the production read does not ask again a dump the kernel's tables changed under")
	}
}

// A DUMP THE KERNEL'S TABLES CHANGED UNDER IS ASKED AGAIN, AND NOTHING ELSE IS (#1472): a host with many
// guests' links reads its addresses in pieces, and a neighbour's launch between two of them is no reason
// to refuse a start; a third change in a row, or any other refusal, is could-not-tell, and nothing is
// asked once the bound has passed.
func TestADumpTheTablesChangedUnderIsAskedAgain(t *testing.T) {
	t.Parallel()

	changed := errors.Join(errors.New("egress: this host's addresses"), errDumpChanged)
	whole := []nlMessage{{kind: unix.RTM_NEWADDR}}

	for name, c := range map[string]struct {
		answers  []error
		deadline time.Duration
		asked    int
		ok       bool
	}{
		"changed twice, then whole": {[]error{changed, changed, nil}, time.Minute, 3, true},
		"changed every time":        {[]error{changed, changed, changed, nil}, time.Minute, 3, false},
		// A TRY THAT OUTLIVES THE BOUND IS THE LAST, and its change is what is said.
		"changed past the bound": {[]error{changed, nil}, 50 * time.Millisecond, 1, false},
		"refused otherwise":      {[]error{errors.New("egress: the list of this host's addresses overran"), nil}, time.Minute, 1, false},
		"no time left":           {[]error{nil}, -time.Second, 0, false},
	} {
		asked := 0

		msgs, err := retryChanged(time.Now().Add(c.deadline), func(deadline time.Time) ([]nlMessage, error) {
			answer := c.answers[asked]
			asked++

			if name == "changed past the bound" {
				time.Sleep(time.Until(deadline) + 10*time.Millisecond)
			}

			if answer != nil {
				return nil, answer
			}

			return whole, nil
		})

		if !c.ok && c.asked > 0 && errors.Is(c.answers[0], errDumpChanged) && !errors.Is(err, errDumpChanged) {
			t.Errorf("%s: read as %v, want the change said", name, err)
		}

		if asked != c.asked || (err == nil) != c.ok || (c.ok && len(msgs) != 1) {
			t.Errorf("%s: asked %d times (want %d), read %v (%v), want whole %t", name, asked, c.asked, msgs, err, c.ok)
		}
	}
}

// A DUMP READS WHOLE OR NOT AT ALL, whatever it holds (#1472): the reader never panics, and what it reads is
// IPv4 networks only.
func FuzzADumpReadsWholeOrNotAtAll(f *testing.F) {
	for _, name := range []string{"addr", "route"} {
		recvs, _, _ := recorded(f, name)
		f.Add(slices.Concat(recvs...))
		f.Add(recvs[0])
	}

	f.Add(slices.Concat(anAddress(unix.AF_INET, 24, addrAttr(unix.IFA_LOCAL, "192.0.2.10")), nlDone(0)))

	f.Fuzz(func(t *testing.T, b []byte) {
		var seq, pid uint32
		if len(b) >= unix.NLMSG_HDRLEN {
			seq, pid = binary.NativeEndian.Uint32(b[8:12]), binary.NativeEndian.Uint32(b[12:16])
		}

		d := &dumpReader{what: routesWhat, seq: seq, pid: pid}
		if err := d.read(b); err != nil || !d.done {
			return
		}

		// READ WHOLE MEANS TILED: walked apart from the reader, its messages and its end cover every byte,
		// each padded to four but a last one, and the end is the last.
		walked, rest := 0, b
		for len(rest) > 0 {
			n := int(binary.NativeEndian.Uint32(rest[0:4]))
			if len(rest) < unix.NLMSG_HDRLEN || n < unix.NLMSG_HDRLEN || n > len(rest) {
				t.Fatalf("a dump read whole holds a message of %d bytes in %d", n, len(rest))
			}

			if binary.NativeEndian.Uint16(rest[4:6]) == unix.NLMSG_DONE {
				if n != len(rest) && align4(n) != len(rest) {
					t.Fatalf("a dump read whole holds %d bytes after its end", len(rest)-n)
				}

				break
			}

			walked++
			rest = rest[min(align4(n), len(rest)):]
		}

		if walked != len(d.msgs) {
			t.Fatalf("a dump read whole as %d messages walks as %d", len(d.msgs), walked)
		}

		for _, read := range []func([]nlMessage) ([]netip.Prefix, error){addressesOf, routesOf} {
			got, err := read(d.msgs)
			if err != nil {
				continue
			}

			for _, p := range got {
				if !p.IsValid() || !p.Addr().Is4() || p.Bits() > 32 {
					t.Fatalf("a dump read as %v", p)
				}
			}
		}
	})
}

// THE KERNEL'S DUMPS OF A NAMESPACE READ AS ITS NETWORKS (#1472), through the socket, its deadline and the
// checks of every receive, and refuses a dump's end another netlink socket sends. As root
// (BILLET_TEST_NETLINK_NETNS=1): it makes a network namespace of its own on a thread of its own, builds
// the recordings' namespace there, reads it from that thread, whose sockets and children are the
// namespace's, and puts the thread back before letting it go, so nothing outside the namespace is
// touched and no egress table is.
func TestTheKernelsDumpsReadAsANamespacesNetworks(t *testing.T) {
	t.Parallel()

	if os.Getenv("BILLET_TEST_NETLINK_NETNS") != "1" {
		t.Skip("set BILLET_TEST_NETLINK_NETNS=1, as root, to run this in a network namespace it makes")
	}

	type read struct {
		links                       string
		addrs, routes, narrowRoutes []netip.Prefix
		// rules are billet's policy rules as read at each step: none, both, one gone, and another ahead.
		rules  []RouteRules
		exit   MainExit
		sender error
		err    error
	}

	got := make(chan read, 1)
	ctx := t.Context()

	go func() {
		runtime.LockOSThread()

		var r read

		defer func() { got <- r }()

		// PUT BACK, AND ONLY THEN LET GO: a thread left in the namespace would be the runtime's to reuse.
		home, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			r.err = err

			return
		}

		defer home.Close()

		if r.err = unix.Unshare(unix.CLONE_NEWNET); r.err != nil {
			runtime.UnlockOSThread()

			return
		}

		defer func() {
			if err := unix.Setns(int(home.Fd()), unix.CLONE_NEWNET); err != nil {
				r.err = errors.Join(r.err, err)

				return
			}

			runtime.UnlockOSThread()
		}()

		for _, args := range [][]string{
			{"link", "set", "lo", "up"},
			{"link", "add", "d0", "type", "dummy"},
			{"link", "set", "d0", "up"},
			{"addr", "add", "192.0.2.10/24", "dev", "d0"},
			{"addr", "add", "198.51.100.7/24", "dev", "d0", "noprefixroute"},
			{"route", "add", "203.0.113.0/24", "dev", "d0", "table", "100"},
			{"route", "add", "10.99.0.0/16", "via", "192.0.2.1"},
			{"tuntap", "add", "t0", "mode", "tun"},
			{"link", "set", "t0", "up"},
			{"route", "add", "45.12.7.0/24", "dev", "t0", "table", "100"},
		} {
			if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
				r.err = errors.Join(err, errors.New(string(out)))

				return
			}
		}

		links, err := exec.CommandContext(ctx, "ip", "-o", "link", "show").Output()
		if r.links, r.err = string(links), err; r.err != nil {
			return
		}

		if r.addrs, r.err = localAddresses(); r.err != nil {
			return
		}

		if r.routes, r.err = linkRoutes(); r.err != nil {
			return
		}

		if r.narrowRoutes, r.err = narrowLinkRoutes(); r.err != nil {
			return
		}

		// BILLET'S RULES, IN THE PROVIDER'S OWN WORDS (#2088), read after each step: none; both; the lookup
		// gone; another rule ahead; and that rule gone, a route through a gateway put in the local table.
		pool := netip.MustParsePrefix("10.231.0.0/18")
		lookup, unreachable := workspacenet.RouteLookupArgs(pool), workspacenet.RouteUnreachableArgs(pool)
		add := func(args []string) []string { return append([]string{"rule", "add"}, args...) }
		del := func(args []string) []string { return append([]string{"rule", "del"}, args...) }
		ahead := []string{"priority", "50", "fwmark", "0x1", "lookup", "100"}

		for _, step := range [][][]string{
			nil,
			{add(unreachable), add(lookup)},
			{del(lookup)},
			{add(lookup), add(ahead)},
			{del(ahead), {"route", "add", "203.0.113.128/25", "via", "192.0.2.1", "table", "local"}},
		} {
			for _, args := range step {
				if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
					r.err = errors.Join(err, errors.New(string(out)))

					return
				}
			}

			rules, err := readRouteRules()
			if r.err = err; err != nil {
				return
			}

			r.rules = append(r.rules, rules)
		}

		// MAIN'S WAY OUT, by d0, a dummy, which is an Ethernet device.
		if out, err := exec.CommandContext(ctx, "ip", "route", "add", "default", "via", "192.0.2.1").CombinedOutput(); err != nil {
			r.err = errors.Join(err, errors.New(string(out)))

			return
		}

		if r.exit, r.err = ReadMainExit(); r.err != nil {
			return
		}

		sent := fromAnotherSocket()
		r.sender, r.err = sent.read, sent.setup
	}()

	r := <-got
	if r.err != nil {
		t.Fatal(r.err)
	}

	// ITS OWN: the link this made is there, and the exact networks below could come from nowhere else.
	if !strings.Contains(r.links, " d0:") {
		t.Fatalf("the namespace read holds no d0:\n%s", r.links)
	}

	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24"), netip.MustParsePrefix("198.51.100.7/24")}; !slices.Equal(r.addrs, want) {
		t.Errorf("the namespace's addresses read as %v, want %v", r.addrs, want)
	}

	slices.SortFunc(r.routes, netip.Prefix.Compare)

	if want := []netip.Prefix{
		netip.MustParsePrefix("45.12.7.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
	}; !slices.Equal(r.routes, want) {
		t.Errorf("the namespace's routes read as %v, want %v", r.routes, want)
	}

	// A GUEST ROUTED BY MAIN is refused what table 100 reaches by d0, an Ethernet device, and not what it
	// reaches only by t0, a tun, read from the kernel's own link dump.
	slices.SortFunc(r.narrowRoutes, netip.Prefix.Compare)

	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("203.0.113.0/24")}; !slices.Equal(r.narrowRoutes, want) {
		t.Errorf("the namespace's narrow routes read as %v, want %v", r.narrowRoutes, want)
	}

	for i, want := range []struct {
		proved            bool
		main, unreachable bool
		blocked           string
	}{
		{},
		{proved: true, main: true, unreachable: true},
		{unreachable: true},
		{main: true, unreachable: true, blocked: "priority 50"},
		{main: true, unreachable: true, blocked: "local table"},
	} {
		got := r.rules[i]
		if got.Proved() != want.proved || got.Main != want.main || got.Unreachable != want.unreachable ||
			(want.blocked == "") != (got.Blocked == "") || !strings.Contains(got.Blocked, want.blocked) {
			t.Errorf("billet's rules at step %d read as %+v (proved %v), want %+v", i, got, got.Proved(), want)
		}
	}

	if !slices.Equal(r.exit.Devices, []string{"d0"}) || !r.exit.Ethernet {
		t.Errorf("main's way out read as %+v, want d0, Ethernet", r.exit)
	}

	if r.sender == nil || !strings.Contains(r.sender.Error(), "not from the kernel") {
		t.Errorf("a dump's end sent by another netlink socket read as %v, want refused", r.sender)
	}
}

// senderRead is what a read made of a message from another socket, and what setting it up failed of.
type senderRead struct{ read, setup error }

// fromAnotherSocket has a second netlink socket send a whole dump's end to a first, and answers what the
// first's read makes of it, a kernel's sender required: on the calling thread's namespace.
func fromAnotherSocket() senderRead {
	fds := []int{}

	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()

	for range 2 {
		fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
		if err != nil {
			return senderRead{setup: err}
		}

		fds = append(fds, fd)

		if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
			return senderRead{setup: err}
		}
	}

	sa, err := unix.Getsockname(fds[0])
	if err != nil {
		return senderRead{setup: err}
	}

	local, ok := sa.(*unix.SockaddrNetlink)
	if !ok {
		return senderRead{setup: errors.New("a netlink socket named by another family")}
	}

	end := slices.Concat(nlHeader(unix.NLMSG_HDRLEN+4, unix.NLMSG_DONE, unix.NLM_F_MULTI, 1, local.Pid), make([]byte, 4))
	if err := unix.Sendto(fds[1], end, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Pid: local.Pid}); err != nil {
		return senderRead{setup: err}
	}

	return senderRead{read: receiveDump(fds[0], &dumpReader{what: addressesWhat, seq: 1, pid: local.Pid},
		time.Now().Add(5*time.Second), 1024, true)}
}
