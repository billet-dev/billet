package nodeapi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
)

// A BUILD'S DENY LIST IS ONE ITS NODE CAN REFUSE (#1454): masked IPv4 networks, each spelled as
// its node reads it, none twice, at most the configuration's bound; anything else is refused
// without quoting it.
func TestABuildsDenyListIsHeldToWhatItsNodeRefuses(t *testing.T) {
	t.Parallel()

	ok := agApplication(t)
	ok.Deny = []string{"198.51.100.0/24", "203.0.113.7/32"}

	if err := ok.Check(); err != nil {
		t.Fatalf("a build denying two networks = %v", err)
	}

	many := make([]string, config.MaxEgressDeny+1)
	for i := range many {
		many[i] = fmt.Sprintf("10.%d.0.0/16", i)
	}

	for name, deny := range map[string][]string{
		"unmasked":  {"198.51.100.7/24"},
		"ipv6":      {"2001:db8::/32"},
		"twice":     {"198.51.100.0/24", "198.51.100.0/24"},
		"no prefix": {"198.51.100.0"},
		"spelled":   {"198.051.100.0/24"},
		"too many":  many,
	} {
		bad := agApplication(t)
		bad.Deny = deny

		err := bad.Check()
		if err == nil {
			t.Errorf("%s: a build's deny list %v passed", name, deny)

			continue
		}

		if name != "too many" && strings.Contains(err.Error(), deny[0]) {
			t.Errorf("%s: the refusal quotes the entry: %v", name, err)
		}
	}
}

// levelApplication is agApplication whose build is buildLines.
func levelApplication(t *testing.T, buildLines string) GoldenApplication {
	t.Helper()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"build:\n" + buildLines + "services:\n  db: {class: warm, health: compose}\n"))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := spec.Encode()
	if err != nil {
		t.Fatal(err)
	}

	a := agApplication(t)
	a.Declaration = string(raw)

	return a
}

// A BUILD NAMING ITS OWN LEVEL OR THE PACKAGE MANAGERS' HOSTS IS SENT ONLY AT THE WIRE THAT READS THEM
// (#1454), whichever it names; and its launch may carry the package managers' hosts its plane checked,
// as a build naming registries carries theirs, while one naming neither carries none.
func TestABuildNamingItsLevelIsSentAtItsWire(t *testing.T) {
	t.Parallel()

	for lines, want := range map[string]int{
		"  level: full\n": VersionBuildLevel,
		"  level: none\n": VersionBuildLevel,
		"  level: limited\n  package_managers: false\n":          VersionBuildLevel,
		"  package_managers: true\n  egress: [mirror.example]\n": VersionBuildLevel,
		"  egress: [mirror.example]\n":                           VersionApplicationStarts,
	} {
		if got := levelApplication(t, lines).Wire(); got != want {
			t.Errorf("%q: Wire = %d, want %d", lines, got, want)
		}
	}

	packages := levelApplication(t, "  level: limited\n  egress: [mirror.example]\n")
	packages.BuildHosts = []string{"mirror.example", "pypi.org", "registry.npmjs.org"}

	if err := packages.Check(); err != nil {
		t.Errorf("a build adding the package managers carrying their hosts = %v", err)
	}

	plain := levelApplication(t, "  egress: [mirror.example]\n")
	plain.BuildHosts = []string{"mirror.example", "pypi.org"}

	if err := plain.Check(); err == nil || !strings.Contains(err.Error(), "no package managers' hosts") {
		t.Errorf("a build naming neither registries nor the package managers carrying hosts = %v, want refused", err)
	}
}
