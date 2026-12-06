//go:build linux

package agentguest

import (
	"testing"

	"github.com/junioryono/billet/internal/agentauth"
)

// A CEPHFS HOME IS PROVED BY ITS MOUNT LINE ALONE AS MOUNT MAKES IT: CephFS at the target, at
// its file system's root, nosuid and nodev, from an entity of home's cluster, file system and
// path; anything else is another mount than the home's.
func TestACephHomeIsProvedByItsWholeMountLine(t *testing.T) {
	t.Parallel()

	const target = "/var/lib/billet/home"

	home := agentauth.Home{FSID: "6e1b2a3c-0000-4000-8000-000000000001", FS: "homes", Path: "/volumes/billet/h0/uuid",
		Entity: "billet-h0"}
	good := mountLine{root: "/", point: target, fstype: cephType,
		source: "billet-h0@6e1b2a3c-0000-4000-8000-000000000001.homes=/volumes/billet/h0/uuid",
		flags:  []string{"rw", "nosuid", "nodev", "relatime"}}

	if err := cephHomeMatches(good, home, target); err != nil {
		t.Fatalf("the home's own mount line was refused: %v", err)
	}

	for name, change := range map[string]func(*mountLine){
		"another file system type": func(m *mountLine) { m.fstype = nfsType },
		"below its root":           func(m *mountLine) { m.root = "/sub" },
		"elsewhere":                func(m *mountLine) { m.point = "/mnt" },
		"another path":             func(m *mountLine) { m.source += "x" },
		"another cluster":          func(m *mountLine) { m.source = "billet-h0@ffff.homes=/volumes/billet/h0/uuid" },
		"no entity":                func(m *mountLine) { m.source = m.source[len("billet-h0"):] },
		"two sources in one":       func(m *mountLine) { m.source = "a@b" + m.source },
		"setuid allowed":           func(m *mountLine) { m.flags = []string{"rw", "nodev"} },
		"devices allowed":          func(m *mountLine) { m.flags = []string{"rw", "nosuid"} },
	} {
		m := good
		m.flags = append([]string(nil), good.flags...)
		change(&m)

		if err := cephHomeMatches(m, home, target); err == nil {
			t.Errorf("%s: a mount line that is not the home's was proved the home's", name)
		}
	}
}
