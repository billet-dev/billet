package goldenspec

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// withSizes is theApplication with `sizes:` written after it, as given.
func withSizes(sizes string) string {
	return theApplication + "sizes: " + sizes + "\n"
}

// A DECLARATION NAMES THE SIZES ITS GOLDEN IS BUILT IN (#519), each a name and a shape, read as written
// in the order written, the first being the one a create naming none starts from; a declaration naming
// none has none.
func TestSizesReadAsWritten(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(withSizes("[{name: small, vcpu: 2, memory: 4GiB}, {name: large, vcpu: 8, memory: 16GiB}]")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB}, {Name: "large", VCPU: 8, Memory: 16 * config.GiB}}
	if fmt.Sprint(s.Sizes) != fmt.Sprint(want) {
		t.Fatalf("sizes = %+v, want %+v", s.Sizes, want)
	}
	if z, ok := s.Sizes.Named("large"); !ok || z.VCPU != 8 {
		t.Errorf("Named(large) = %+v, %t", z, ok)
	}
	if z, ok := s.Sizes.Shaped(2, 4*config.GiB); !ok || z.Name != "small" {
		t.Errorf("Shaped(2, 4GiB) = %+v, %t", z, ok)
	}
	if _, ok := s.Sizes.Named("medium"); ok {
		t.Error("a size not declared was found")
	}

	plain, err := Parse([]byte(theApplication))
	if err != nil || plain.Sizes != nil {
		t.Errorf("a declaration naming no sizes: %+v, %v; want none", plain.Sizes, err)
	}
}

// SIZES ARE THE CONTROL PLANE'S ALONE: the canonical encoding a node and a guest are handed is the same
// bytes with them as without them, and what Decode reads back names none.
func TestSizesAreNotInTheCanonicalEncoding(t *testing.T) {
	t.Parallel()

	without, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}
	with, err := Parse([]byte(withSizes("[{name: small, vcpu: 2, memory: 4GiB}]")))
	if err != nil {
		t.Fatal(err)
	}

	a, err := without.Encode()
	if err != nil {
		t.Fatal(err)
	}
	b, err := with.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("sizes changed the canonical encoding:\n%s\n%s", a, b)
	}

	back, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if back.Sizes != nil {
		t.Fatalf("a decoded declaration names sizes: %+v", back.Sizes)
	}
}

// EACH LIST OF SIZES THE RULES REFUSE is refused by Parse, saying which rule.
func TestSizesAreHeldToTheirRules(t *testing.T) {
	t.Parallel()

	many := make([]string, MaxSizes+1)
	for i := range many {
		many[i] = fmt.Sprintf("{name: s%d, vcpu: %d, memory: 4GiB}", i, i+1)
	}

	for name, tc := range map[string]struct{ sizes, says string }{
		"a scalar":         {"small", "list"},
		"a null":           {"null", "null"},
		"none":             {"[]", "one or more"},
		"too many":         {"[" + strings.Join(many, ", ") + "]", "past"},
		"an unknown field": {"[{name: small, vcpu: 2, memory: 4GiB, disk: 20GiB}]", "does not read"},
		"a bad name":       {"[{name: Small, vcpu: 2, memory: 4GiB}]", "a size's name"},
		"no vcpu":          {"[{name: small, memory: 4GiB}]", "vCPUs"},
		"too many vcpus":   {"[{name: small, vcpu: 129, memory: 4GiB}]", "vCPUs"},
		"too little":       {"[{name: small, vcpu: 2, memory: 256MiB}]", "of memory"},
		"not whole MiB":    {"[{name: small, vcpu: 2, memory: 4294967297}]", "of memory"},
		"a name twice": {"[{name: small, vcpu: 2, memory: 4GiB}, {name: small, vcpu: 4, memory: 8GiB}]",
			"twice"},
		"a shape twice": {"[{name: small, vcpu: 2, memory: 4GiB}, {name: other, vcpu: 2, memory: 4GiB}]",
			"one shape"},
	} {
		_, err := Parse([]byte(withSizes(tc.sizes)))
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want refused saying %q", name, err, tc.says)
		}
	}
}

// A RECORDED LIST READS BACK ONLY AS ITS CANONICAL ENCODING, held to every rule again.
func TestRecordedSizesReadBackOnlyAsWritten(t *testing.T) {
	t.Parallel()

	s := Sizes{{Name: "small", VCPU: 2, Memory: 4 * config.GiB}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}

	back, err := DecodeSizes(raw)
	if err != nil || fmt.Sprint(back) != fmt.Sprint(s) {
		t.Fatalf("DecodeSizes(%s) = %+v, %v", raw, back, err)
	}

	for name, bad := range map[string]string{
		"empty":          ``,
		"not canonical":  ` ` + string(raw),
		"an extra field": `[{"name":"small","vcpu":2,"memory":4294967296,"disk":1}]`,
		"breaks a rule":  `[{"name":"Small","vcpu":2,"memory":4294967296}]`,
		"none":           `[]`,
	} {
		if _, err := DecodeSizes([]byte(bad)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
}
