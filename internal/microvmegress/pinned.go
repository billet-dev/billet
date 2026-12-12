package microvmegress

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"net"
)

// ErrGatewayIdentity is a gateway whose certificate's public key is not the one its grant pins.
var ErrGatewayIdentity = errors.New("microvmegress: the gateway is not the one its grant names")

// PinnedDialer opens TLS 1.3 connections to g's gateway, at its address alone, and admits one only
// when the gateway's certificate's public key is the one g pins: no name is resolved or checked
// and no authority is trusted, so nothing else on the connector, whatever certificate it holds,
// is answered with the session's preamble. The handshake is done within the dial's context.
func PinnedDialer(g Grant) Dialer {
	identity := g.Identity
	d := &tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS13,
		// THE IDENTITY IS THE PINNED KEY, checked below, never a name under an authority.
		InsecureSkipVerify: true, //nolint:gosec // G402: VerifyConnection holds the peer to its pinned key
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return ErrGatewayIdentity
			}

			sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(sum[:], identity[:]) != 1 {
				return ErrGatewayIdentity
			}

			return nil
		},
	}}
	addr := g.Gateway.String()

	return func(ctx context.Context) (net.Conn, error) {
		return d.DialContext(ctx, "tcp", addr)
	}
}
