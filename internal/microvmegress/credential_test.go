package microvmegress

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// marked is a credential of one byte repeated, 0xa7, so every rendering of its bytes is
// recognisable by a run of it (decimal 167 167, hex a7a7, base64 p6enp6en, quoted \xa7\xa7),
// which an address a rendering prints carries far more rarely than a single byte's.
func marked(t *testing.T) Credential {
	t.Helper()

	c, err := CredentialFromBytes(bytes.Repeat([]byte{0xa7}, CredentialSize))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// A CREDENTIAL RENDERS ITS REDACTION EVERYWHERE, alone, behind a pointer, in a slice, a map and
// a struct's exported and unexported fields, by every verb, as JSON and in slog's two handlers.
func TestACredentialRendersOnlyItsRedaction(t *testing.T) {
	t.Parallel()

	c := marked(t)

	type exported struct{ C Credential }

	type unexported struct{ c Credential }

	shown := map[string]any{
		"alone":        c,
		"pointer":      &c,
		"slice":        []Credential{c},
		"map":          map[string]Credential{"k": c},
		"exported":     exported{c},
		"unexported":   unexported{c},
		"unexported *": &unexported{c},
	}

	leaks := []string{"167 167", "167,167", "a7a7", "A7A7", "0xa7", "0xA7", "a7 a7", "A7 A7", "p6enp6en",
		`\xa7\xa7`, "\xa7\xa7",
		base64.StdEncoding.EncodeToString(c.Reveal()), hex.EncodeToString(c.Reveal())}

	check := func(what, rendered string) {
		for _, leak := range leaks {
			if strings.Contains(rendered, leak) {
				t.Errorf("%s rendered %q, which carries %q", what, rendered, leak)
			}
		}
	}

	for name, v := range shown {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%w"} {
			check(name+" "+verb, fmt.Sprintf(verb, v))
		}

		js, err := json.Marshal(v)
		if err != nil {
			t.Errorf("%s as JSON: %v", name, err)
		}

		check(name+" as JSON", string(js))
	}

	// CALLED DIRECTLY TOO, as a caller holding a fmt.Stringer or fmt.GoStringer would.
	for what, rendered := range map[string]string{"String": c.String(), "GoString": c.GoString()} {
		check(what, rendered)

		if !strings.Contains(rendered, "redacted") {
			t.Errorf("%s renders a credential as %q, not its redaction", what, rendered)
		}
	}

	// NO TIME IN THE LINE, whose digits could read as a byte's.
	untimed := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}

		return a
	}}

	for _, h := range []func(*bytes.Buffer) slog.Handler{
		func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, untimed) },
		func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, untimed) },
	} {
		var b bytes.Buffer

		slog.New(h(&b)).Info("x", "credential", c, "held", exported{c})
		check("a log line", b.String())

		if !strings.Contains(b.String(), "redacted") {
			t.Errorf("a log line %q carries no redaction", b.String())
		}
	}
}

// A CREDENTIAL IS EXACTLY ITS SIZE, compared in constant time with another made one, and named
// by its digest; one never made equals nothing and has no digest.
func TestACredentialIsItsSizeAndEqualsOnlyItself(t *testing.T) {
	t.Parallel()

	for _, n := range []int{0, CredentialSize - 1, CredentialSize + 1} {
		if _, err := CredentialFromBytes(make([]byte, n)); !errors.Is(err, ErrCredential) {
			t.Errorf("%d bytes: %v, want ErrCredential", n, err)
		}
	}

	a, err := NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	b, err := NewCredential()
	if err != nil {
		t.Fatal(err)
	}

	same, err := CredentialFromBytes(a.Reveal())
	if err != nil {
		t.Fatal(err)
	}

	if !a.Equal(same) || a.Equal(b) || a.Equal(Credential{}) || (Credential{}).Equal(Credential{}) {
		t.Error("a credential equals what it is not, or not itself")
	}

	// ITS BYTES ARE A COPY, never the caller's to change.
	revealed := a.Reveal()
	revealed[0] ^= 0xff

	if !a.Equal(same) {
		t.Error("changing what Reveal answered changed the credential")
	}

	if d, err := a.Digest(); err != nil || d != sha256.Sum256(same.Reveal()) {
		t.Errorf("the digest: %x, %v", d, err)
	}

	if _, err := (Credential{}).Digest(); !errors.Is(err, ErrCredential) {
		t.Errorf("an unmade credential's digest: %v, want ErrCredential", err)
	}

	if (Credential{}).Reveal() != nil {
		t.Error("an unmade credential revealed bytes")
	}
}
