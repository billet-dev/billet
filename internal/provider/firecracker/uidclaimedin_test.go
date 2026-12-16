package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

// A UID CLAIM IS READ AS ITS UID (#1336): a claim on a uid in the range holds it, one outside
// does not, a claim's staging is none, no claims directory holds none, and a name that is no
// uid's claim is could-not-tell, which a node registering a new range answers by keeping the
// old one.
func TestUIDClaimedInReadsTheClaimsByTheirUIDs(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		names   []string
		held    bool
		unknown bool
	}{
		"no claims directory": {names: nil},
		"a claim in it":       {names: []string{"901023"}, held: true},
		"a claim outside it":  {names: []string{"901024", "899999"}},
		"a claim's staging":   {names: []string{".staging-900001"}},
		"a stray name":        {names: []string{"lost+found"}, unknown: true},
		"a uid spelled twice": {names: []string{"0900001"}, unknown: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()

			if tc.names != nil {
				dir := filepath.Join(base, ".billet-uids")
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				for _, n := range tc.names {
					if err := os.WriteFile(filepath.Join(dir, n), []byte("billet-x\n"), 0o600); err != nil {
						t.Fatal(err)
					}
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
