//go:build linux

package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/jailuid"
)

func procStatus(uid, gid string) string {
	return "Name:\tfirecracker\nUid:\t" + uid + "\nGid:\t" + gid + "\nGroups:\t\n"
}

const noIDs = "0\t0\t0\t0"

// THE PROOF A RANGE IS UNUSED READS EVERY THREAD'S IDS: a thread running with any of its uids
// or gids in the range refuses, whichever of the four it is and whichever thread of its
// process, one that ended while it was read is none, and a status it cannot read is
// could-not-tell.
func TestTheProofReadsEveryThreadsIDs(t *testing.T) {
	r := jailuid.Range{Min: 900000, Count: 1024}

	type task struct{ pid, tid, status string }

	for name, tc := range map[string]struct {
		tasks   []task
		refused string
	}{
		"none in it":         {tasks: []task{{"1", "1", procStatus(noIDs, noIDs)}}},
		"its real uid":       {tasks: []task{{"7", "7", procStatus("900003\t0\t0\t0", noIDs)}}, refused: "7 as 900003"},
		"its saved uid":      {tasks: []task{{"8", "8", procStatus("0\t0\t901023\t0", noIDs)}}, refused: "8 as 901023"},
		"its filesystem gid": {tasks: []task{{"9", "9", procStatus(noIDs, "0\t0\t0\t900500")}}, refused: "9 as 900500"},
		"another of its threads": {tasks: []task{{"14", "14", procStatus(noIDs, noIDs)}, {"14", "15", procStatus("0\t900077\t0\t0", noIDs)}},
			refused: "14 as 900077"},
		"just past it":        {tasks: []task{{"10", "10", procStatus("901024\t901024\t901024\t901024", "899999\t0\t0\t0")}}},
		"no Gid line":         {tasks: []task{{"11", "11", "Name:\tx\nUid:\t0\t0\t0\t0\n"}}, refused: "could not read process 11"},
		"a short Uid line":    {tasks: []task{{"12", "12", procStatus("0\t0\t0", noIDs)}}, refused: "could not read process 12"},
		"one that ended":      {tasks: []task{{"13", "", ""}}},
		"a thread that ended": {tasks: []task{{"16", "16", ""}}},
		"not a process's dir": {tasks: []task{{"self-ish", "1", procStatus("900001\t0\t0\t0", noIDs)}}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()

			for _, tk := range tc.tasks {
				dir := filepath.Join(root, tk.pid)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}

				// NO TID: a process gone before its threads were listed. NO STATUS: a thread gone.
				if tk.tid == "" {
					continue
				}

				tdir := filepath.Join(dir, "task", tk.tid)
				if err := os.MkdirAll(tdir, 0o700); err != nil {
					t.Fatal(err)
				}

				if tk.status == "" {
					continue
				}

				if err := os.WriteFile(filepath.Join(tdir, "status"), []byte(tk.status), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			was, wasInit := jailUIDProcRoot, inInitPIDNamespace
			jailUIDProcRoot, inInitPIDNamespace = root, func() (bool, error) { return true, nil }

			t.Cleanup(func() { jailUIDProcRoot, inInitPIDNamespace = was, wasInit })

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

// OUTSIDE THE HOST'S FIRST PID NAMESPACE, OR WHERE IT CANNOT TELL, THE PROOF REFUSES: its /proc
// lists only some of the host's processes, and an empty list there proves nothing.
func TestTheProofRefusesOutsideTheHostsPIDNamespace(t *testing.T) {
	r := jailuid.Range{Min: 900000, Count: 1024}
	unread := errors.New("unread")

	for name, answer := range map[string]func() (bool, error){
		"another namespace": func() (bool, error) { return false, nil },
		"could not tell":    func() (bool, error) { return false, unread },
	} {
		t.Run(name, func(t *testing.T) {
			was, wasInit := jailUIDProcRoot, inInitPIDNamespace
			jailUIDProcRoot, inInitPIDNamespace = t.TempDir(), answer

			t.Cleanup(func() { jailUIDProcRoot, inInitPIDNamespace = was, wasInit })

			if err := processesOutside(r); err == nil {
				t.Fatal("processesOutside passed from outside the host's first pid namespace")
			}
		})
	}
}
