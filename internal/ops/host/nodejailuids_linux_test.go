//go:build linux

package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/jailuid"
)

func procStatus(uid, gid string) string {
	return "Name:\tfirecracker\nUid:\t" + uid + "\nGid:\t" + gid + "\nGroups:\t\n"
}

// THE PROOF A RANGE IS UNUSED READS EVERY PROCESS'S IDS: a process running with any of its
// uids or gids in the range refuses, whichever of the four it is, one that ended while it was
// read is none, and a status it cannot read is could-not-tell.
func TestTheProofReadsEveryProcesssIDs(t *testing.T) {
	r := jailuid.Range{Min: 900000, Count: 1024}

	for name, tc := range map[string]struct {
		status  map[string]string
		refused string
	}{
		"none in it":          {status: map[string]string{"1": procStatus("0\t0\t0\t0", "0\t0\t0\t0")}},
		"its real uid":        {status: map[string]string{"7": procStatus("900003\t0\t0\t0", "0\t0\t0\t0")}, refused: "7 as 900003"},
		"its saved uid":       {status: map[string]string{"8": procStatus("0\t0\t901023\t0", "0\t0\t0\t0")}, refused: "8 as 901023"},
		"its filesystem gid":  {status: map[string]string{"9": procStatus("0\t0\t0\t0", "0\t0\t0\t900500")}, refused: "9 as 900500"},
		"just past it":        {status: map[string]string{"10": procStatus("901024\t901024\t901024\t901024", "899999\t0\t0\t0")}},
		"no Gid line":         {status: map[string]string{"11": "Name:\tx\nUid:\t0\t0\t0\t0\n"}, refused: "could not read process 11"},
		"a short Uid line":    {status: map[string]string{"12": procStatus("0\t0\t0", "0\t0\t0\t0")}, refused: "could not read process 12"},
		"one that ended":      {status: map[string]string{"13": ""}},
		"not a process's dir": {status: map[string]string{"self-ish": procStatus("900001\t0\t0\t0", "0\t0\t0\t0")}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()

			for pid, status := range tc.status {
				if err := os.Mkdir(filepath.Join(root, pid), 0o700); err != nil {
					t.Fatal(err)
				}

				// AN EMPTY STATUS STANDS FOR ONE THAT ENDED: its directory, and no status in it.
				if status == "" {
					continue
				}

				if err := os.WriteFile(filepath.Join(root, pid, "status"), []byte(status), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			was := jailUIDProcRoot
			jailUIDProcRoot = root

			t.Cleanup(func() { jailUIDProcRoot = was })

			err := processesOutside(r)

			switch {
			case tc.refused == "" && err != nil:
				t.Fatalf("processesOutside = %v, want none in the range", err)
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Fatalf("processesOutside = %v, want refused naming %q", err, tc.refused)
			}
		})
	}
}
