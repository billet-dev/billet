package microvmegress

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// A PREAMBLE IS ITS MAGIC, ITS CREDENTIAL IN ONE ENCODING AND A NEWLINE, and reading one takes
// exactly it, leaving what follows to the connection.
func TestAPreambleIsReadExactlyAndNothingPastIt(t *testing.T) {
	t.Parallel()

	c := marked(t)

	p, err := AppendPreamble(nil, c)
	if err != nil {
		t.Fatal(err)
	}

	if want := "billet-egress/1 " + strings.Repeat("p6en", 10) + "p6c\n"; string(p) != want || len(p) != PreambleSize {
		t.Errorf("the preamble is %q (%d bytes), want %q", p, len(p), want)
	}

	r := bytes.NewReader(append(p, "CONNECT example.com:443 HTTP/1.1\r\n"...))

	got, err := ReadPreamble(r)
	if err != nil || !got.Equal(c) {
		t.Fatalf("ReadPreamble = %v", err)
	}

	if rest, err := io.ReadAll(r); err != nil || string(rest) != "CONNECT example.com:443 HTTP/1.1\r\n" {
		t.Errorf("what followed the preamble: %q, %v", rest, err)
	}

	if _, err := AppendPreamble(nil, Credential{}); !errors.Is(err, ErrCredential) {
		t.Errorf("a preamble for an unmade credential: %v, want ErrCredential", err)
	}
}

// ANYTHING BUT A PREAMBLE AS IT IS WRITTEN IS REFUSED, and the refusal quotes none of it.
func TestAnythingButAPreambleIsRefused(t *testing.T) {
	t.Parallel()

	good, err := AppendPreamble(nil, marked(t))
	if err != nil {
		t.Fatal(err)
	}

	with := func(i int, b byte) []byte {
		p := bytes.Clone(good)
		p[i] = b

		return p
	}

	// THE LAST CHARACTER OF THE ENCODING IS 'c' (011100): its top four bits are the credential's
	// last, its bottom two unused.
	enc := len(preambleMagic)

	cases := map[string][]byte{
		"empty":                    nil,
		"short":                    good[:PreambleSize-1],
		"long":                     append(bytes.Clone(good), 'x'),
		"another magic":            with(0, 'B'),
		"another version":          with(len("billet-egress/"), '2'),
		"no newline at its end":    with(PreambleSize-1, ' '),
		"padding":                  with(PreambleSize-2, '='),
		"the standard alphabet":    with(enc, '+'),
		"a slash":                  with(enc, '/'),
		"unused bits set":          with(PreambleSize-2, 'd'), // c's bits with the unused two not zero
		"a newline inside":         with(enc+5, '\n'),
		"a carriage return inside": with(enc+5, '\r'),
		"a NUL inside":             with(enc+5, 0),
	}

	for name, p := range cases {
		_, err := ParsePreamble(p)
		if !errors.Is(err, ErrPreamble) {
			t.Errorf("%s: %v, want ErrPreamble", name, err)

			continue
		}

		if strings.Contains(err.Error(), "p6en") || strings.Contains(err.Error(), "billet-egress") {
			t.Errorf("%s: the refusal %q quotes what it read", name, err)
		}
	}

	if _, err := ReadPreamble(bytes.NewReader(good[:10])); !errors.Is(err, ErrPreamble) {
		t.Errorf("a connection that ended first: %v, want ErrPreamble", err)
	}

	broken := errors.New("broken")
	if _, err := ReadPreamble(io.MultiReader(bytes.NewReader(good[:10]), errReader{broken})); !errors.Is(err, broken) ||
		errors.Is(err, ErrPreamble) {
		t.Errorf("a read that failed: %v, want its own failure, not a preamble refused", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// A PREAMBLE IS ONE ENCODING OF ONE CREDENTIAL: whatever is accepted is exactly what writing its
// credential writes, so no two byte strings name one session.
func FuzzParsePreamble(f *testing.F) {
	good, err := AppendPreamble(nil, credentialOf([CredentialSize]byte{1, 2, 3}))
	if err != nil {
		f.Fatal(err)
	}

	f.Add(good)
	f.Add(append(bytes.Clone(good), '\n'))
	f.Add([]byte("billet-egress/1 " + strings.Repeat("A", 43) + "\n"))
	f.Add([]byte("billet-egress/1 " + strings.Repeat("_", 43) + "\n"))
	f.Add([]byte("billet-egress/1 " + strings.Repeat("A", 42) + "=\n"))
	f.Add([]byte("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com\r\n\r\n"))

	f.Fuzz(func(t *testing.T, p []byte) {
		c, err := ParsePreamble(p)
		if err != nil {
			if !errors.Is(err, ErrPreamble) {
				t.Fatalf("a refusal that is no ErrPreamble: %v", err)
			}

			return
		}

		again, err := AppendPreamble(nil, c)
		if err != nil || !bytes.Equal(again, p) {
			t.Fatalf("accepted %q, which writes as %q", p, again)
		}
	})
}

// EVERY CREDENTIAL'S PREAMBLE READS BACK AS IT, whatever its bytes.
func FuzzAPreambleReadsBackItsCredential(f *testing.F) {
	f.Add(make([]byte, CredentialSize))
	f.Add(bytes.Repeat([]byte{0xff}, CredentialSize))
	f.Add(bytes.Repeat([]byte{0xa7}, CredentialSize))

	f.Fuzz(func(t *testing.T, b []byte) {
		// EVERY INPUT IS A CREDENTIAL: its first bytes, padded with zeros.
		var held [CredentialSize]byte

		copy(held[:], b)

		c := credentialOf(held)

		p, err := AppendPreamble(nil, c)
		if err != nil {
			t.Fatal(err)
		}

		if got, err := ParsePreamble(p); err != nil || !got.Equal(c) {
			t.Fatalf("a preamble for %x read back as another: %v", b, err)
		}
	})
}
