package browsergateway

import (
	"bufio"
	"encoding/binary"
	"errors"
	"strings"
)

// maxClientHello bounds how much of a tunnel's first bytes are read for its server name: one TLS
// record, at most 16 KiB of handshake, and its header (the connection's reader holds as much).
const maxClientHello = 5 + 16384

// The TLS words a ClientHello's server name is read through (RFC 8446, RFC 6066, and ECH's
// draft's extension type, which hides the name the gateway must read).
const (
	recordHandshake   = 22
	handshakeHello    = 1
	extServerName     = 0
	extEncryptedHello = 0xfe0d
	nameHost          = 0
)

var errNoServerName = errors.New("browsergateway: the tunnel's first bytes name no server the gateway can read")

// serverName reads, without consuming, the server name a tunnel's TLS ClientHello names: one
// whole record, a ClientHello in it, and exactly one host name in its server_name extension, lower
// case. Anything else (not TLS, a hello split across records, no name, more than one, or Encrypted
// Client Hello, which hides it) is errNoServerName: could-not-tell, which a listed session's
// tunnel is refused on.
func serverName(br *bufio.Reader) (string, error) {
	head, err := br.Peek(5)
	if err != nil {
		return "", errNoServerName
	}

	if head[0] != recordHandshake || head[1] != 3 {
		return "", errNoServerName
	}

	n := int(binary.BigEndian.Uint16(head[3:5]))
	if n < 4 || 5+n > maxClientHello {
		return "", errNoServerName
	}

	rec, err := br.Peek(5 + n)
	if err != nil {
		return "", errNoServerName
	}

	return helloServerName(rec[5:])
}

// helloServerName is the one host name a ClientHello handshake message h names.
func helloServerName(h []byte) (string, error) {
	r := reader{h}

	typ, ok := r.u8()
	if !ok || typ != handshakeHello {
		return "", errNoServerName
	}

	body, ok := r.vec(3)
	if !ok || len(r.b) != 0 {
		return "", errNoServerName
	}

	b := reader{body}

	if _, ok := b.take(2 + 32); !ok { // legacy_version, random
		return "", errNoServerName
	}

	for _, width := range []int{1, 2, 1} { // session id, cipher suites, compression methods
		if _, ok := b.vec(width); !ok {
			return "", errNoServerName
		}
	}

	exts, ok := b.vec(2)
	if !ok || len(b.b) != 0 {
		return "", errNoServerName
	}

	e := reader{exts}
	name := ""

	for len(e.b) > 0 {
		typ, ok1 := e.u16()
		data, ok2 := e.vec(2)

		if !ok1 || !ok2 {
			return "", errNoServerName
		}

		switch typ {
		case extEncryptedHello:
			return "", errNoServerName
		case extServerName:
			if name != "" {
				return "", errNoServerName
			}

			n, err := serverNameList(data)
			if err != nil {
				return "", err
			}

			name = n
		}
	}

	if name == "" {
		return "", errNoServerName
	}

	return name, nil
}

// serverNameList is the one host name a server_name extension's list holds.
func serverNameList(data []byte) (string, error) {
	d := reader{data}

	list, ok := d.vec(2)
	if !ok || len(d.b) != 0 {
		return "", errNoServerName
	}

	l := reader{list}

	typ, ok1 := l.u8()
	host, ok2 := l.vec(2)

	if !ok1 || !ok2 || typ != nameHost || len(l.b) != 0 || len(host) == 0 {
		return "", errNoServerName
	}

	// ASCII ALONE, lower-cased as ASCII: a Unicode case mapping (U+212A KELVIN SIGN to "k") would
	// make a name the origin never sees compare equal to a listed one.
	for _, c := range host {
		if c >= 0x80 {
			return "", errNoServerName
		}
	}

	return strings.ToLower(string(host)), nil
}

// reader reads big-endian TLS fields from b, answering false past its end.
type reader struct{ b []byte }

func (r *reader) take(n int) ([]byte, bool) {
	if n < 0 || len(r.b) < n {
		return nil, false
	}

	out := r.b[:n]
	r.b = r.b[n:]

	return out, true
}

func (r *reader) u8() (byte, bool) {
	b, ok := r.take(1)
	if !ok {
		return 0, false
	}

	return b[0], true
}

func (r *reader) u16() (uint16, bool) {
	b, ok := r.take(2)
	if !ok {
		return 0, false
	}

	return binary.BigEndian.Uint16(b), true
}

// vec reads a vector whose length is a width-byte big-endian number.
func (r *reader) vec(width int) ([]byte, bool) {
	lb, ok := r.take(width)
	if !ok {
		return nil, false
	}

	n := 0
	for _, c := range lb {
		n = n<<8 | int(c)
	}

	return r.take(n)
}
