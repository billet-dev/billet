package microvmegress

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// Grant is what the node hands a session's agent over the bridge, after the bridge's secret,
// for its forwarder (ADR-057): the session's proxy credential, the gateway's address, and the
// gateway's TLS identity, the SHA-256 of its certificate's public key, which the forwarder pins.
// The address is an IP literal: the connector's VPC has DNS turned off, so no name is resolved
// in a session, the gateway's included.
type Grant struct {
	Credential Credential
	Gateway    netip.AddrPort
	Identity   [32]byte
}

// The grant's one encoding: a version, the credential, the identity, the address's family (4 or
// 6), its bytes, and its port, big-endian; of exactly the length its family gives.
const (
	grantVersion = 1
	grantFixed   = 1 + CredentialSize + 32 + 1
	grantV4Size  = grantFixed + 4 + 2
	grantV6Size  = grantFixed + 16 + 2

	// MaxGrantSize is a grant's largest encoding, which a reader bounds what it reads by.
	MaxGrantSize = grantV6Size
)

// ErrGrant is bytes that are no grant as AppendGrant writes one, or a grant that is not whole.
var ErrGrant = errors.New("microvmegress: not a session's egress grant")

// AppendGrant appends g's encoding to b. A grant without a credential, an address that is no
// IP or a zoned one, or port 0 is refused.
func AppendGrant(b []byte, g Grant) ([]byte, error) {
	addr := g.Gateway.Addr()

	switch {
	case !g.Credential.made():
		return nil, fmt.Errorf("%w: no credential", ErrGrant)
	case !g.Gateway.IsValid() || g.Gateway.Port() == 0:
		return nil, fmt.Errorf("%w: no gateway address and port", ErrGrant)
	case addr.Zone() != "":
		return nil, fmt.Errorf("%w: a zoned gateway address", ErrGrant)
	case addr.IsUnspecified():
		return nil, fmt.Errorf("%w: an unspecified gateway address", ErrGrant)
	case g.Identity == [32]byte{}:
		return nil, fmt.Errorf("%w: no gateway identity", ErrGrant)
	}

	b = append(b, grantVersion)
	b = append(b, (*g.Credential.p)[:]...)
	b = append(b, g.Identity[:]...)

	if addr.Is4() || addr.Is4In6() {
		b = append(b, 4)
		a := addr.Unmap().As4()
		b = append(b, a[:]...)
	} else {
		b = append(b, 6)
		a := addr.As16()
		b = append(b, a[:]...)
	}

	return append(b, byte(g.Gateway.Port()>>8), byte(g.Gateway.Port())), nil
}

// ReadGrant reads exactly one grant from r, its fixed part and then what its family says follows,
// and nothing past it, so what follows on r is r's own. Its error never quotes what it read.
func ReadGrant(r io.Reader) (Grant, error) {
	b := make([]byte, grantFixed, MaxGrantSize)

	if _, err := io.ReadFull(r, b); err != nil {
		return Grant{}, readGrantErr(err)
	}

	var rest int

	switch b[grantFixed-1] {
	case 4:
		rest = grantV4Size - grantFixed
	case 6:
		rest = grantV6Size - grantFixed
	default:
		return Grant{}, fmt.Errorf("%w: an address family it does not know", ErrGrant)
	}

	b = b[:grantFixed+rest]

	if _, err := io.ReadFull(r, b[grantFixed:]); err != nil {
		return Grant{}, readGrantErr(err)
	}

	return ParseGrant(b)
}

func readGrantErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: it ended first", ErrGrant)
	}

	return fmt.Errorf("microvmegress: read the grant: %w", err)
}

// ParseGrant answers the grant b encodes, which must be exactly one encoding as AppendGrant
// writes it. Its error never quotes b.
func ParseGrant(b []byte) (Grant, error) {
	if len(b) < grantFixed {
		return Grant{}, fmt.Errorf("%w: %d bytes", ErrGrant, len(b))
	}

	if b[0] != grantVersion {
		return Grant{}, fmt.Errorf("%w: another version", ErrGrant)
	}

	var (
		cred     [CredentialSize]byte
		identity [32]byte
	)

	copy(cred[:], b[1:1+CredentialSize])
	copy(identity[:], b[1+CredentialSize:1+CredentialSize+32])

	var addr netip.Addr

	switch family, rest := b[grantFixed-1], b[grantFixed:]; family {
	case 4:
		if len(b) != grantV4Size {
			return Grant{}, fmt.Errorf("%w: %d bytes for an IPv4 gateway", ErrGrant, len(b))
		}

		addr = netip.AddrFrom4([4]byte(rest[:4]))
	case 6:
		if len(b) != grantV6Size {
			return Grant{}, fmt.Errorf("%w: %d bytes for an IPv6 gateway", ErrGrant, len(b))
		}

		addr = netip.AddrFrom16([16]byte(rest[:16]))

		// ONE ENCODING: an IPv4 address is written as one, never mapped into IPv6.
		if addr.Is4In6() {
			return Grant{}, fmt.Errorf("%w: an IPv4 gateway written as IPv6", ErrGrant)
		}
	default:
		return Grant{}, fmt.Errorf("%w: an address family it does not know", ErrGrant)
	}

	port := uint16(b[len(b)-2])<<8 | uint16(b[len(b)-1])
	if port == 0 || addr.IsUnspecified() {
		return Grant{}, fmt.Errorf("%w: no gateway address and port", ErrGrant)
	}

	if identity == [32]byte{} {
		return Grant{}, fmt.Errorf("%w: no gateway identity", ErrGrant)
	}

	return Grant{Credential: credentialOf(cred), Gateway: netip.AddrPortFrom(addr, port), Identity: identity}, nil
}
