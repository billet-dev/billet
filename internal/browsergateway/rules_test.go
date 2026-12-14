package browsergateway

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"testing"

	"github.com/billet-dev/billet/internal/microvmegress"
)

func strconvItoa(n int) string { return strconv.Itoa(n) }

// AN ADDRESS IS PUBLIC ONLY OUTSIDE EVERY SPECIAL-PURPOSE RANGE, AND ADMITTED ONLY OUTSIDE WHAT IS
// DENIED: private, shared, loopback, link-local (a cloud's metadata), documentation, benchmarking,
// reserved and multicast ranges, and IPv6's ways to an IPv4 address, are none of the public
// internet's; an IPv4 address mapped into IPv6 is judged as itself.
func TestAnAddressIsPublicOnlyOutsideEverySpecialRange(t *testing.T) {
	t.Parallel()

	for _, a := range []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111", "::ffff:1.1.1.1"} {
		if !public(netip.MustParseAddr(a)) {
			t.Errorf("%s is not public", a)
		}
	}

	for _, a := range []string{
		"10.1.2.3", "172.16.0.1", "192.168.1.1", "100.64.0.1", "127.0.0.1", "169.254.169.254", "0.0.0.1",
		"192.0.0.8", "192.0.2.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "240.0.0.1", "255.255.255.255",
		"224.0.0.1", "::1", "fe80::1", "fc00::1", "fd00:ec2::254", "64:ff9b::a00:1", "2002:a00:1::1",
		"2001:0:1::1", "2001:db8::1", "ff02::1", "::", "::ffff:10.0.0.1", "fec0::1",
	} {
		if public(netip.MustParseAddr(a)) {
			t.Errorf("%s is public", a)
		}
	}

	g, err := New(Config{Registry: NewRegistry(), Resolver: names{}, Deny: []netip.Prefix{
		netip.MustParsePrefix("1.1.1.0/24"), netip.MustParsePrefix("::ffff:9.9.9.0/120"),
	}, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}

	if g.reachable(netip.MustParseAddr("1.1.1.1")) || g.reachable(netip.MustParseAddr("::ffff:1.1.1.1")) ||
		g.reachable(netip.MustParseAddr("9.9.9.9")) || !g.reachable(netip.MustParseAddr("8.8.8.8")) {
		t.Error("a denied prefix is not held")
	}
}

// A RULE IS A LIST OF EXACT LOWER-CASE NAMES, OR NONE AT ALL: an empty list, a wildcard, an upper
// case, a trailing dot or an address is refused; nil is every public host.
func TestARuleIsExactNamesOrNone(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()

	cred, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	for _, ok := range []Rule{{}, {Hosts: []string{"a.example", "b-c.example"}}} {
		if err := reg.Register(testNode, digestOf(t, cred), ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}

	for _, bad := range [][]string{{}, {"*.example"}, {"A.example"}, {"a.example."}, {"1.2.3.4:80"}, {""}, {"-a.example"}} {
		if err := reg.Register(testNode, digestOf(t, cred), Rule{Hosts: bad}); !errors.Is(err, ErrRule) {
			t.Errorf("%q: %v, want ErrRule", bad, err)
		}
	}

	if err := reg.Register("", digestOf(t, cred), Rule{}); !errors.Is(err, ErrRegistrant) {
		t.Errorf("a registration with no registrant: %v, want ErrRegistrant", err)
	}
}

// A TUNNEL'S SERVER NAME IS READ FROM ITS CLIENTHELLO, EXACTLY ONE, OR NOT AT ALL: a real TLS
// client's hello names its server, lower case, and nothing is consumed; bytes that are not a
// ClientHello, one cut short, or one naming no server, are could-not-tell.
func TestATunnelsServerNameIsReadFromItsClientHello(t *testing.T) {
	t.Parallel()

	hello := func(name string) []byte {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()

		go func() {
			_ = tls.Client(a, &tls.Config{ServerName: name, InsecureSkipVerify: true}).HandshakeContext(t.Context()) //nolint:errcheck // only its hello is read
		}()

		br := bufio.NewReader(b)

		head, err := br.Peek(5)
		if err != nil {
			t.Fatal(err)
		}

		n := int(head[3])<<8 | int(head[4])

		rec, err := br.Peek(5 + n)
		if err != nil {
			t.Fatal(err)
		}

		return bytes.Clone(rec)
	}

	rec := hello("Listed.Example")
	br := bufio.NewReader(bytes.NewReader(rec))

	if name, err := serverName(br); err != nil || name != "listed.example" || br.Buffered() != len(rec) {
		t.Errorf("a real hello: %q, %v, %d buffered of %d", name, err, br.Buffered(), len(rec))
	}

	for why, b := range map[string][]byte{
		"plain HTTP":   []byte("GET / HTTP/1.1\r\n\r\n"),
		"cut short":    rec[:len(rec)-1],
		"nothing":      {},
		"another type": append([]byte{23}, rec[1:]...),
		"no name":      hello(""),
	} {
		if _, err := serverName(bufio.NewReader(bytes.NewReader(b))); !errors.Is(err, errNoServerName) {
			t.Errorf("%s: %v, want errNoServerName", why, err)
		}
	}
}

// FuzzServerName holds the hello reader to never panicking and never naming a server it was not
// given: whatever it answers is lower case and was in the bytes.
func FuzzServerName(f *testing.F) {
	f.Add([]byte{22, 3, 1, 0, 4, 1, 0, 0, 0})
	f.Add([]byte("GET / HTTP/1.1\r\n\r\n"))

	f.Fuzz(func(t *testing.T, b []byte) {
		name, err := serverName(bufio.NewReader(bytes.NewReader(b)))
		if err != nil {
			return
		}

		if name == "" || !bytes.Contains(asciiLowerBytes(b), []byte(name)) {
			t.Errorf("named %q, which the bytes do not hold", name)
		}
	})
}

// asciiLowerBytes is b with A to Z lower-cased and nothing else changed, as the hello reader folds.
func asciiLowerBytes(b []byte) []byte {
	out := bytes.Clone(b)

	for i, c := range out {
		if c >= 'A' && c <= 'Z' {
			out[i] = c + 'a' - 'A'
		}
	}

	return out
}

// A REGISTRATION IS ITS REGISTRANT'S: another may neither replace nor forget it, and each reads
// back only its own.
func TestARegistrationIsItsRegistrants(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()

	a, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	b, err := microvmegress.NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	da, db := digestOf(t, a), digestOf(t, b)

	if err := reg.Register("node-a", da, Rule{}); err != nil {
		t.Fatal(err)
	}

	if err := reg.Register("node-b", db, Rule{}); err != nil {
		t.Fatal(err)
	}

	if err := reg.Register("node-b", da, Rule{Hosts: []string{"x.example"}}); !errors.Is(err, ErrRegistrant) {
		t.Errorf("another registrant replacing a session: %v, want ErrRegistrant", err)
	}

	reg.Forget("node-b", da)

	if got := reg.Registered("node-a"); len(got) != 1 || got[0] != da {
		t.Errorf("node-a holds %v after node-b forgot its session, want it kept", got)
	}

	if got := reg.Registered("node-b"); len(got) != 1 || got[0] != db {
		t.Errorf("node-b reads back %v, want its own alone", got)
	}

	reg.Forget("node-a", da)

	if got := reg.Registered("node-a"); len(got) != 0 {
		t.Errorf("node-a holds %v after forgetting its session", got)
	}
}
