package goldenspec

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// withRebuild is theApplication with `rebuild:` written after it, as given.
func withRebuild(rebuild string) string {
	return theApplication + "rebuild: " + rebuild + "\n"
}

// A DECLARATION OPTS IN TO ITS GOLDEN'S REBUILD (#1588): the paths it names and its cadence
// read as written, the declaration itself always watched.
func TestARebuildReadsAsWritten(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(withRebuild("{when_changed: [package-lock.json, docker/app.Dockerfile], every: 7d}")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if s.Rebuild == nil {
		t.Fatal("a declaration that says rebuild reads with none")
	}

	if want := []string{"package-lock.json", "docker/app.Dockerfile"}; !slices.Equal(s.Rebuild.WhenChanged, want) {
		t.Fatalf("when_changed = %v, want %v", s.Rebuild.WhenChanged, want)
	}

	if s.Rebuild.Every != 7*24*time.Hour {
		t.Fatalf("every = %s, want 168h", s.Rebuild.Every)
	}

	for path, want := range map[string]bool{
		Path: true, "package-lock.json": true, "docker/app.Dockerfile": true,
		"docker": false, "package-lock.json.bak": false, "Package-lock.json": false, "": false,
	} {
		if got := s.Rebuild.Watches(path); got != want {
			t.Errorf("Watches(%q) = %v, want %v", path, got, want)
		}
	}

	enc, err := s.Rebuild.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if want := `{"when_changed":["package-lock.json","docker/app.Dockerfile"],"every":604800000000000}`; string(enc) != want {
		t.Fatalf("the rebuild encodes as %s, want %s", enc, want)
	}

	back, err := DecodeRebuild(enc)
	if err != nil {
		t.Fatalf("DecodeRebuild: %v", err)
	}

	if !slices.Equal(back.WhenChanged, s.Rebuild.WhenChanged) || back.Every != s.Rebuild.Every {
		t.Fatalf("read back as %+v", back)
	}
}

// `rebuild: {}` WATCHES THE DECLARATION ALONE, with no cadence, and encodes its empty list
// as one.
func TestAnEmptyRebuildWatchesTheDeclarationAlone(t *testing.T) {
	t.Parallel()

	s, err := Parse([]byte(withRebuild("{}")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if s.Rebuild == nil || len(s.Rebuild.WhenChanged) != 0 || s.Rebuild.Every != 0 {
		t.Fatalf("rebuild reads as %+v", s.Rebuild)
	}

	if !s.Rebuild.Watches(Path) || s.Rebuild.Watches("go.sum") {
		t.Fatal("an empty rebuild watches something other than the declaration alone")
	}

	enc, err := s.Rebuild.Encode()
	if err != nil {
		t.Fatal(err)
	}

	if string(enc) != `{"when_changed":[]}` {
		t.Fatalf("an empty rebuild encodes as %s", enc)
	}
}

// A REBUILD IS THE CONTROL PLANE'S ALONE: the canonical encoding a node and a guest are
// handed is the same bytes with it as without it, and what Decode reads back names none.
func TestARebuildIsNotInTheCanonicalEncoding(t *testing.T) {
	t.Parallel()

	without, err := Parse([]byte(theApplication))
	if err != nil {
		t.Fatal(err)
	}

	with, err := Parse([]byte(withRebuild("{when_changed: [go.sum], every: 1d}")))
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
		t.Fatalf("a rebuild changed the canonical encoding:\n%s\n%s", a, b)
	}

	back, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}

	if back.Rebuild != nil {
		t.Fatalf("a decoded declaration names a rebuild: %+v", back.Rebuild)
	}
}

// EACH REBUILD THE RULES REFUSE is refused by Parse, saying which rule.
func TestARebuildIsHeldToItsRules(t *testing.T) {
	t.Parallel()

	many := make([]string, MaxRebuildPaths+1)
	for i := range many {
		many[i] = "f" + strings.Repeat("x", i)
	}

	for name, tc := range map[string]struct{ rebuild, clause string }{
		"a null":              {"null", "a value left empty or null"},
		"nothing after it":    {"", "a value left empty or null"},
		"a scalar":            {"true", "rebuild is a mapping"},
		"a list":              {"[go.sum]", "rebuild is a mapping"},
		"an unknown key":      {"{paths: [go.sum]}", "rebuild does not read"},
		"a scalar path list":  {"{when_changed: go.sum}", "rebuild does not read"},
		"an absolute path":    {"{when_changed: [/etc/passwd]}", "is not a path inside the repository"},
		"a parent path":       {"{when_changed: [a/../b]}", "is not a clean path"},
		"a glob":              {"{when_changed: ['*.lock']}", "holds a character a path here does not"},
		"a path twice":        {"{when_changed: [go.sum, go.sum]}", `names "go.sum" twice`},
		"too many paths":      {"{when_changed: [" + strings.Join(many, ", ") + "]}", "past 32"},
		"hours":               {"{every: 24h}", "a whole number of days"},
		"zero days":           {"{every: 0d}", "a whole number of days"},
		"a fraction":          {"{every: 1.5d}", "a whole number of days"},
		"past ninety days":    {"{every: 91d}", "from 1d to 90d"},
		"a number of seconds": {"{every: 86400}", "a whole number of days"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Parse([]byte(withRebuild(tc.rebuild)))
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), tc.clause) {
				t.Fatalf("Parse = %v, want ErrRefused saying %q", err, tc.clause)
			}
		})
	}
}

// A RECORDED REBUILD IS READ BACK AS ITS CANONICAL ENCODING OR NOT AT ALL, and held to the
// rules again.
func TestARecordedRebuildIsReadBackStrictly(t *testing.T) {
	t.Parallel()

	for name, raw := range map[string]string{
		"empty":              ``,
		"null":               `null`,
		"no list":            `{}`,
		"an unknown field":   `{"when_changed":[],"paths":[]}`,
		"a key out of order": `{"every":86400000000000,"when_changed":[]}`,
		"spaced":             `{"when_changed": []}`,
		"something after":    `{"when_changed":[]} {}`,
		"hours":              `{"when_changed":[],"every":3600000000000}`,
		"25 hours":           `{"when_changed":[],"every":90000000000000}`,
		"an absolute path":   `{"when_changed":["/etc/passwd"]}`,
		"a zero every":       `{"when_changed":[],"every":0}`,
	} {
		if _, err := DecodeRebuild([]byte(raw)); !errors.Is(err, ErrRefused) {
			t.Errorf("%s: DecodeRebuild(%s) = %v, want ErrRefused", name, raw, err)
		}
	}

	if _, err := DecodeRebuild([]byte(`{"when_changed":["go.sum"],"every":86400000000000}`)); err != nil {
		t.Fatalf("the canonical encoding is refused: %v", err)
	}
}
