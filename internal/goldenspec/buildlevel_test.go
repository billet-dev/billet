package goldenspec

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// withBuild is theApplication with its build's egress replaced by lines, given as written.
func withBuild(t *testing.T, lines string) string {
	t.Helper()

	const egress = "  egress: [registry.npmjs.org, proxy.golang.org]\n"
	if !strings.Contains(theApplication, egress) {
		t.Fatalf("the declaration holds no %q", egress)
	}

	return strings.Replace(theApplication, egress, lines, 1)
}

// A BUILD'S OWN LEVEL READS AS A WORKSPACE NETWORK'S DOES (#1454): limited given alone adds the
// package managers' hosts, which its reach then holds after its own list, each once; full and
// none take no list; and each encodes and reads back as written.
func TestABuildsLevelReadsAsAWorkspaceNetworksDoes(t *testing.T) {
	t.Parallel()

	limited, err := Parse([]byte(withBuild(t, "  level: limited\n  egress: [registry.npmjs.org, mirror.example]\n")))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	if limited.Build.Level != config.EgressLimited || !limited.Build.PackageManagers || !limited.Build.NamesLevel() {
		t.Fatalf("level limited given alone reads %+v", limited.Build)
	}

	hosts := limited.Build.Hosts()
	if !slices.Equal(hosts[:2], []string{"registry.npmjs.org", "mirror.example"}) ||
		len(slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return h != "registry.npmjs.org" })) != 1 ||
		!slices.Contains(hosts, "pypi.org") || len(hosts) != 2+len(config.PackageHosts())-1 {
		t.Fatalf("a limited build reaches %v, want its list then the package managers' hosts it does not", hosts)
	}

	off, err := Parse([]byte(withBuild(t, "  level: limited\n  package_managers: false\n  egress: [mirror.example]\n")))
	if err != nil || off.Build.PackageManagers || !slices.Equal(off.Build.Hosts(), []string{"mirror.example"}) {
		t.Fatalf("package_managers false reads %+v (%v)", off.Build, err)
	}

	for name, lines := range map[string]string{
		"full": "  level: full\n", "none": "  level: none\n",
	} {
		s, err := Parse([]byte(withBuild(t, lines)))
		if err != nil || string(s.Build.Level) != name || s.Build.PackageManagers || len(s.Build.Egress) != 0 {
			t.Errorf("level %s reads %+v (%v)", name, s.Build, err)

			continue
		}

		enc, err := s.Encode()
		if err != nil || !strings.Contains(string(enc), `"level":"`+name+`"`) {
			t.Errorf("level %s encodes as %s (%v)", name, enc, err)
		}

		back, err := Decode(enc)
		if err != nil || back.Build.Level != s.Build.Level {
			t.Errorf("level %s reads back as %+v (%v)", name, back.Build, err)
		}
	}
}

// A BUILD'S LEVEL IS HELD TO A LEVEL'S RULES (#1454): one billet names, a list only at limited, the
// package managers' hosts only there, and a build that reaches nothing pulls from no registry.
func TestABuildsLevelIsHeldToItsRules(t *testing.T) {
	t.Parallel()

	for lines, want := range map[string]string{
		"  level: everything\n":                           "build.level is",
		"  level: full\n  egress: [registry.npmjs.org]\n": "build.egress lists 1 entries, and level full takes no list",
		"  level: none\n  egress: [registry.npmjs.org]\n": "build.egress lists 1 entries, and level none takes no list",
		"  level: full\n  package_managers: true\n":       "build.package_managers is level limited's",
		"  level: none\n  package_managers: true\n":       "build.package_managers is level limited's",
		"  level: none\n  registries: [docker-hub]\n":     "build.level none reaches none",
	} {
		_, err := Parse([]byte(withBuild(t, lines)))

		if err == nil || !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q answered %v, want refused saying %q", lines, err, want)
		}
	}
}
