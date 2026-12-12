package browsergateway

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// vec16 is b behind its two-byte length.
func vec16(b []byte) []byte { return binary.BigEndian.AppendUint16(nil, uint16(len(b))) } //nolint:gosec // test-sized

// ext is a TLS extension of typ holding data.
func ext(typ uint16, data []byte) []byte {
	out := binary.BigEndian.AppendUint16(nil, typ)
	out = append(out, vec16(data)...)

	return append(out, data...)
}

// sniExt is a server_name extension listing names as host names.
func sniExt(names ...string) []byte {
	var list []byte

	for _, n := range names {
		list = append(list, nameHost)
		list = append(list, vec16([]byte(n))...)
		list = append(list, n...)
	}

	return ext(extServerName, append(vec16(list), list...))
}

// craftHello is one TLS record holding a ClientHello with exts.
func craftHello(exts ...[]byte) []byte {
	var body []byte

	body = append(body, 3, 3)
	body = append(body, make([]byte, 32)...) // random
	body = append(body, 0)                   // session id
	body = append(body, 0, 2, 0x13, 0x01)    // one cipher suite
	body = append(body, 1, 0)                // one compression method

	var all []byte
	for _, e := range exts {
		all = append(all, e...)
	}

	body = append(body, vec16(all)...)
	body = append(body, all...)

	hs := []byte{handshakeHello, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}
	hs = append(hs, body...)

	rec := []byte{recordHandshake, 3, 1}
	rec = append(rec, vec16(hs)...)

	return append(rec, hs...)
}

// A HELLO NAMING ITS SERVER ONCE, IN THE CLEAR, IS READ; ANY OTHER IS COULD-NOT-TELL: Encrypted
// Client Hello, which hides the name; a server_name extension twice, or one listing two names; and
// a hello with nothing after its extensions' end but its own length's worth are refused.
func TestAHelloIsReadOnlyWhenItNamesItsServerOnceInTheClear(t *testing.T) {
	t.Parallel()

	read := func(b []byte) (string, error) { return serverName(bufio.NewReader(bytes.NewReader(b))) }

	if name, err := read(craftHello(sniExt("Listed.Example"), ext(0x000a, []byte{0, 2, 0, 0x1d}))); err != nil || name != "listed.example" {
		t.Errorf("a crafted hello: %q, %v", name, err)
	}

	for why, b := range map[string][]byte{
		"encrypted client hello":    craftHello(sniExt("public.example"), ext(0xfe0d, []byte{0})),
		"two server_name":           craftHello(sniExt("a.example"), sniExt("b.example")),
		"two names in one list":     craftHello(sniExt("a.example", "b.example")),
		"an empty name":             craftHello(sniExt("")),
		"no extensions":             craftHello(),
		"a name of another type":    craftHello(ext(extServerName, append(vec16([]byte{1, 0, 1, 'a'}), 1, 0, 1, 'a'))),
		"trailing bytes in a field": craftHello(ext(extServerName, append(append(vec16(sniExt("a.example")[4:]), sniExt("a.example")[4:]...), 0))),
	} {
		if name, err := read(b); !errors.Is(err, errNoServerName) {
			t.Errorf("%s: %q, %v, want errNoServerName", why, name, err)
		}
	}
}
