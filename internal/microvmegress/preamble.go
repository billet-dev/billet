package microvmegress

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
)

// The preamble is the first bytes of every connection the forwarder opens to the gateway, and
// nothing else is: the magic and its version, the credential in unpadded base64url, a newline.
// Its length is fixed, so the gateway reads exactly it and nothing of what follows.
const (
	preambleMagic = "billet-egress/1 "
	// PreambleSize is the preamble's exact length in bytes.
	PreambleSize = len(preambleMagic) + 43 + 1
)

// ErrPreamble is a connection that does not open with a preamble exactly as WritePreamble
// writes one: another magic or version, a credential in another encoding, no newline where it
// ends, or fewer bytes than a preamble's before the connection ended.
var ErrPreamble = errors.New("microvmegress: the connection does not open with a preamble")

var credentialEncoding = base64.RawURLEncoding.Strict()

// AppendPreamble appends the preamble that names c to b.
func AppendPreamble(b []byte, c Credential) ([]byte, error) {
	if !c.made() {
		return nil, ErrCredential
	}

	b = append(b, preambleMagic...)
	b = credentialEncoding.AppendEncode(b, (*c.p)[:])

	return append(b, '\n'), nil
}

// ReadPreamble reads exactly PreambleSize bytes from r and answers the credential they name. It
// reads nothing past them, so what follows is the connection's own; the caller bounds how long
// it waits. Its error never quotes what it read.
func ReadPreamble(r io.Reader) (Credential, error) {
	var b [PreambleSize]byte

	if _, err := io.ReadFull(r, b[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Credential{}, fmt.Errorf("%w: it ended first", ErrPreamble)
		}

		return Credential{}, fmt.Errorf("microvmegress: read the preamble: %w", err)
	}

	return ParsePreamble(b[:])
}

// ParsePreamble answers the credential the preamble p names, which must be exactly PreambleSize
// bytes and the one encoding AppendPreamble writes. Its error never quotes p.
func ParsePreamble(p []byte) (Credential, error) {
	rest, ok := bytes.CutPrefix(p, []byte(preambleMagic))

	switch {
	case len(p) != PreambleSize:
		return Credential{}, fmt.Errorf("%w: %d bytes, want %d", ErrPreamble, len(p), PreambleSize)
	case !ok:
		return Credential{}, fmt.Errorf("%w: another magic or version", ErrPreamble)
	case rest[len(rest)-1] != '\n':
		return Credential{}, fmt.Errorf("%w: no newline where it ends", ErrPreamble)
	// A LINE BREAK INSIDE IT, which base64's decoder skips even when strict, is no encoding of one.
	case bytes.ContainsAny(rest[:len(rest)-1], "\r\n"):
		return Credential{}, fmt.Errorf("%w: a line break inside the credential", ErrPreamble)
	}

	// STRICT, AND ONE ENCODING: no padding, the URL alphabet, and the last character's unused bits
	// zero, so no two preambles name one credential.
	var b [CredentialSize]byte

	n, err := credentialEncoding.Decode(b[:], rest[:len(rest)-1])
	if err != nil || n != CredentialSize {
		return Credential{}, fmt.Errorf("%w: the credential is not in its encoding", ErrPreamble)
	}

	return credentialOf(b), nil
}
