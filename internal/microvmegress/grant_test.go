package microvmegress

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"testing"
)

func testGrant(t *testing.T, gateway string) Grant {
	t.Helper()

	var identity [32]byte
	for i := range identity {
		identity[i] = byte(i + 1)
	}

	return Grant{Credential: marked(t), Gateway: netip.MustParseAddrPort(gateway), Identity: identity}
}

// A GRANT IS READ BACK AS IT WAS WRITTEN, for an IPv4 gateway and an IPv6 one, an IPv4 address
// mapped into IPv6 written as the IPv4 address it is.
func TestAGrantIsReadBackAsWritten(t *testing.T) {
	t.Parallel()

	for _, gw := range []string{"10.0.1.7:3128", "[2600:1f14::7]:3128"} {
		g := testGrant(t, gw)

		b, err := AppendGrant(nil, g)
		if err != nil {
			t.Fatalf("%s: %v", gw, err)
		}

		got, err := ReadGrant(bytes.NewReader(b))
		if err != nil || !got.Credential.Equal(g.Credential) || got.Gateway != g.Gateway || got.Identity != g.Identity {
			t.Errorf("%s: read back %v %v, %v", gw, got.Gateway, got.Identity, err)
		}
	}

	mapped := testGrant(t, "[::ffff:10.0.1.7]:3128")

	b, err := AppendGrant(nil, mapped)
	if err != nil {
		t.Fatal(err)
	}

	if len(b) != grantV4Size {
		t.Errorf("a mapped IPv4 gateway was written in %d bytes, want IPv4's %d", len(b), grantV4Size)
	}

	if got, err := ParseGrant(b); err != nil || got.Gateway != netip.MustParseAddrPort("10.0.1.7:3128") {
		t.Errorf("a mapped IPv4 gateway reads back %v, %v", got.Gateway, err)
	}
}

// A GRANT THAT IS NOT WHOLE IS NEVER WRITTEN: no credential, no gateway, port 0, a zoned or
// unspecified address, or no identity.
func TestAGrantThatIsNotWholeIsNeverWritten(t *testing.T) {
	t.Parallel()

	for why, change := range map[string]func(*Grant){
		"no credential":           func(g *Grant) { g.Credential = Credential{} },
		"no gateway":              func(g *Grant) { g.Gateway = netip.AddrPort{} },
		"port 0":                  func(g *Grant) { g.Gateway = netip.AddrPortFrom(g.Gateway.Addr(), 0) },
		"a zoned address":         func(g *Grant) { g.Gateway = netip.MustParseAddrPort("[fe80::1%eth0]:3128") },
		"an unspecified address":  func(g *Grant) { g.Gateway = netip.MustParseAddrPort("0.0.0.0:3128") },
		"an unspecified IPv6 one": func(g *Grant) { g.Gateway = netip.MustParseAddrPort("[::]:3128") },
		"no identity":             func(g *Grant) { g.Identity = [32]byte{} },
	} {
		g := testGrant(t, "10.0.1.7:3128")
		change(&g)

		if _, err := AppendGrant(nil, g); !errors.Is(err, ErrGrant) {
			t.Errorf("%s: %v, want ErrGrant", why, err)
		}
	}
}

// ANYTHING BUT A GRANT AS IT IS WRITTEN IS REFUSED, and the refusal quotes none of it.
func TestAnythingButAGrantIsRefused(t *testing.T) {
	t.Parallel()

	good, err := AppendGrant(nil, testGrant(t, "10.0.1.7:3128"))
	if err != nil {
		t.Fatal(err)
	}

	with := func(i int, v byte) []byte {
		b := bytes.Clone(good)
		b[i] = v

		return b
	}

	six, err := AppendGrant(nil, testGrant(t, "[2600:1f14::7]:3128"))
	if err != nil {
		t.Fatal(err)
	}

	mappedAsSix := bytes.Clone(six)
	copy(mappedAsSix[grantFixed:grantFixed+16], netip.MustParseAddr("::ffff:10.0.1.7").AsSlice())

	for why, b := range map[string][]byte{
		"nothing":                   nil,
		"short":                     good[:grantFixed-1],
		"one byte short":            good[:len(good)-1],
		"one byte past":             append(bytes.Clone(good), 0),
		"another version":           with(0, 2),
		"another family":            with(grantFixed-1, 5),
		"an IPv6 family's length":   with(grantFixed-1, 6),
		"port 0":                    append(bytes.Clone(good[:len(good)-2]), 0, 0),
		"no identity":               append(append(bytes.Clone(good[:1+CredentialSize]), make([]byte, 32)...), good[grantFixed-1:]...),
		"an unspecified address":    append(append(bytes.Clone(good[:grantFixed]), 0, 0, 0, 0), good[len(good)-2:]...),
		"an IPv4 address as IPv6":   mappedAsSix,
		"an IPv6 grant cut to four": six[:grantV4Size],
	} {
		_, err := ParseGrant(b)
		if !errors.Is(err, ErrGrant) {
			t.Errorf("%s: %v, want ErrGrant", why, err)

			continue
		}

		if strings.Contains(err.Error(), "10.0.1.7") || strings.Contains(err.Error(), "p6en") {
			t.Errorf("%s: the refusal %q quotes what it read", why, err)
		}
	}

	// READ EXACTLY: what follows a grant is left to its reader, and one that ends first is refused.
	r := bytes.NewReader(append(bytes.Clone(good), "after"...))
	if _, err := ReadGrant(r); err != nil {
		t.Fatalf("a grant followed by more: %v", err)
	}

	if rest, err := io.ReadAll(r); err != nil || string(rest) != "after" {
		t.Errorf("what followed the grant: %q, %v", rest, err)
	}

	for _, cut := range []int{0, 1, grantFixed - 1, grantFixed, len(good) - 1} {
		if _, err := ReadGrant(bytes.NewReader(good[:cut])); !errors.Is(err, ErrGrant) {
			t.Errorf("a grant cut at %d: %v, want ErrGrant", cut, err)
		}
	}

	if _, err := ReadGrant(bytes.NewReader(with(grantFixed-1, 9))); !errors.Is(err, ErrGrant) {
		t.Errorf("a grant of another family read whole: %v, want ErrGrant", err)
	}
}

// A GRANT RENDERS NO CREDENTIAL, by any verb.
func TestAGrantRendersNoCredential(t *testing.T) {
	t.Parallel()

	g := testGrant(t, "10.0.1.7:3128")

	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if r := fmt.Sprintf(verb, g); strings.Contains(r, "167 167") || strings.Contains(r, "a7a7") || !strings.Contains(r, "redacted") {
			t.Errorf("%s rendered a grant as %q", verb, r)
		}
	}
}

// A GRANT IS ONE ENCODING: whatever is accepted is exactly what writing it writes.
func FuzzParseGrant(f *testing.F) {
	var identity [32]byte
	identity[0] = 1

	for _, gw := range []string{"10.0.1.7:3128", "[2600:1f14::7]:443"} {
		b, err := AppendGrant(nil, Grant{Credential: credentialOf([CredentialSize]byte{1}), Gateway: netip.MustParseAddrPort(gw),
			Identity: identity})
		if err != nil {
			f.Fatal(err)
		}

		f.Add(b)
	}

	f.Add(make([]byte, grantV4Size))
	f.Add(make([]byte, grantV6Size))

	f.Fuzz(func(t *testing.T, b []byte) {
		g, err := ParseGrant(b)
		if err != nil {
			if !errors.Is(err, ErrGrant) {
				t.Fatalf("a refusal that is no ErrGrant: %v", err)
			}

			return
		}

		again, err := AppendGrant(nil, g)
		if err != nil || !bytes.Equal(again, b) {
			t.Fatalf("accepted %x, which writes as %x (%v)", b, again, err)
		}
	})
}

// READING A GRANT TAKES EXACTLY ONE: whatever is read is one encoding, and nothing past it.
func FuzzReadGrant(f *testing.F) {
	var identity [32]byte
	identity[0] = 1

	b, err := AppendGrant(nil, Grant{Credential: credentialOf([CredentialSize]byte{1}), Gateway: netip.MustParseAddrPort("10.0.1.7:3128"),
		Identity: identity})
	if err != nil {
		f.Fatal(err)
	}

	f.Add(b)
	f.Add(append(bytes.Clone(b), "after"...))
	f.Add(b[:len(b)-1])

	f.Fuzz(func(t *testing.T, in []byte) {
		r := bytes.NewReader(in)

		g, err := ReadGrant(r)
		if err != nil {
			return
		}

		read := len(in) - r.Len()

		again, err := AppendGrant(nil, g)
		if err != nil || !bytes.Equal(again, in[:read]) {
			t.Fatalf("read %x of %x as a grant that writes as %x (%v)", in[:read], in, again, err)
		}
	})
}
