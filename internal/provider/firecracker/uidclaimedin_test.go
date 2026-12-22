package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

// A LIVE UID CLAIM IS READ AS ITS UID (#1336): a claim on a uid in the range whose jail is
// under one of the base's exec directories holds it; one outside the range, one whose jail
// is gone (an orphan a crash left, which nothing reaps outside the current range), and a
// claim's staging do not; no claims directory holds none; and a name that is no uid's
// claim, or a claim naming no jail, is could-not-tell, which a node registering a new range
// answers by keeping the old one.
func TestUIDClaimedInReadsTheLiveClaimsByTheirUIDs(t *testing.T) {
	t.Parallel()

	const jail = "billet-0123456789abcdef0123456789abcdef"

	type claim struct{ name, body string }

	for name, tc := range map[string]struct {
		claims  []claim
		jailed  bool
		held    bool
		unknown bool
		// recorded is a lifecycle record of the jail, which a teardown whose cgroup would not go
		// leaves with its jail gone (#1403).
		recorded bool
	}{
		"no claims directory":                        {},
		"a live claim in it":                         {claims: []claim{{"901023", jail}}, jailed: true, held: true},
		"an orphan in it":                            {claims: []claim{{"901023", jail}}},
		"a jail gone, its lifecycle record standing": {claims: []claim{{"901023", jail}}, recorded: true, held: true},
		"a claim outside it":                         {claims: []claim{{"901024", jail}, {"899999", jail}}, jailed: true},
		"a claim's staging":                          {claims: []claim{{".staging-900001", jail}}, jailed: true},
		"a stray name":                               {claims: []claim{{"lost+found", jail}}, unknown: true},
		"a uid spelled twice":                        {claims: []claim{{"0900001", jail}}, unknown: true},
		"a claim of no jail":                         {claims: []claim{{"900001", "nothing"}}, unknown: true},
		"a claim of a path":                          {claims: []claim{{"900001", "billet-../../etc"}}, jailed: true, unknown: true},
		"an exec dir not ours":                       {claims: []claim{{"900001", jail}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()

			if tc.claims != nil {
				dir := filepath.Join(base, ".billet-uids")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				for _, c := range tc.claims {
					if err := os.WriteFile(filepath.Join(dir, c.name), []byte(c.body+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			exec := "firecracker-v1.16.1"
			if name == "an exec dir not ours" {
				exec, tc.jailed = "other-v1", true
			}

			if tc.jailed {
				if err := os.MkdirAll(filepath.Join(base, exec, jail), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			if tc.recorded {
				if err := os.MkdirAll(filepath.Join(base, lifecycleDirName), 0o700); err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(base, lifecycleDirName, jail), []byte("owner\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			held, err := UIDClaimedIn(base, 900000, 1024)

			switch {
			case tc.unknown && err == nil:
				t.Fatalf("UIDClaimedIn = %v, want could-not-tell", held)
			case !tc.unknown && (err != nil || held != tc.held):
				t.Fatalf("UIDClaimedIn = %v, %v, want %v", held, err, tc.held)
			}
		})
	}
}
