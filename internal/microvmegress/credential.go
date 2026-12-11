// Package microvmegress is a Lambda MicroVM's way out (ADR-057, #1031): the forwarder of the
// agent's that carries each of the engine's relayed connections to the deployment's gateway,
// and the one preamble it opens each with, which names the session to the gateway by its proxy
// credential. The credential is never in the browser's bytes: the forwarder presents it once,
// ahead of a connection, and carries what follows unread, so no request the browser frames can
// carry it to a site, and the gateway parses every request itself. Both halves are here so they
// cannot disagree. A leaf of the standard library.
package microvmegress

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
)

// CredentialSize is a session's proxy credential's size: 256 random bits the node makes.
const CredentialSize = 32

// ErrCredential is a credential that is not CredentialSize bytes, or one never made.
var ErrCredential = errors.New("microvmegress: not a session's proxy credential")

// Credential is a session's proxy credential: what the gateway knows the session by, since a
// connector's interfaces are shared and an address names no session (ADR-057, measured).
//
// IT REDACTS ITSELF ON EVERY RENDERING, on a value receiver, and its bytes are two pointers deep,
// since fmt follows one pointer to a struct, a slice or an array with its methods turned off for
// a verb that does not fit it, never a second (as workspacesecret.Value's are). Reveal is the one
// way to its bytes, and Equal the one comparison: == would compare where two copies are held.
type Credential struct {
	_ [0]func()
	p **[CredentialSize]byte
}

// NewCredential makes a credential from the kernel's random source.
func NewCredential() (Credential, error) {
	var b [CredentialSize]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Credential{}, fmt.Errorf("microvmegress: read the random source: %w", err)
	}

	return credentialOf(b), nil
}

// CredentialFromBytes holds a copy of b, which must be exactly CredentialSize bytes.
func CredentialFromBytes(b []byte) (Credential, error) {
	if len(b) != CredentialSize {
		return Credential{}, fmt.Errorf("%w: %d bytes, want %d", ErrCredential, len(b), CredentialSize)
	}

	return credentialOf([CredentialSize]byte(b)), nil
}

func credentialOf(b [CredentialSize]byte) Credential {
	p := &b

	return Credential{p: &p}
}

func (c Credential) made() bool { return c.p != nil && *c.p != nil }

// Reveal is a copy of the credential's bytes, or nil for one never made.
func (c Credential) Reveal() []byte {
	if !c.made() {
		return nil
	}

	b := **c.p

	return b[:]
}

// Equal is whether c and o are the same made credential, compared in constant time.
func (c Credential) Equal(o Credential) bool {
	if !c.made() || !o.made() {
		return false
	}

	return subtle.ConstantTimeCompare((*c.p)[:], (*o.p)[:]) == 1
}

// Digest is the credential's SHA-256, which names it without granting anything: the gateway's
// key for the session it registered, since only the credential itself opens a connection.
func (c Credential) Digest() ([sha256.Size]byte, error) {
	if !c.made() {
		return [sha256.Size]byte{}, ErrCredential
	}

	return sha256.Sum256((*c.p)[:]), nil
}

const redacted = "[redacted proxy credential]"

// String covers %v and %s.
func (Credential) String() string { return redacted }

// GoString covers %#v, which does not consult String.
func (Credential) GoString() string { return redacted }

// Format covers every other verb.
func (Credential) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, redacted)
}

// MarshalJSON renders the redaction, never the bytes.
func (Credential) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// MarshalText renders the redaction, for encoders that prefer it.
func (Credential) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// LogValue is the slog-safe rendering.
func (Credential) LogValue() slog.Value { return slog.StringValue(redacted) }
