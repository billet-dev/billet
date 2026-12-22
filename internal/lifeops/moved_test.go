package lifeops

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A UNIT WHOSE PROCESS ALREADY BECAME THE INSTALLED BINARY IS LEFT ALONE, and any
// other is restarted: both orders of an upgrade (#2439), the shaper noticing first and
// the transaction coming first.
func TestRestartUnlessMovedRestartsOnlyAProcessThatHasNotMoved(t *testing.T) {
	dir := t.TempDir()
	installed, older := filepath.Join(dir, "billet"), filepath.Join(dir, "older")
	for _, path := range []string{installed, older} {
		if err := os.WriteFile(path, []byte(path), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for name, tc := range map[string]struct {
		over map[string]string
		// runs is the file the process runs on the nth time it is asked.
		runs     func(n int) (fs.FileInfo, error)
		unstable bool
		path     string
		restart  bool
	}{
		"moved before the transaction came": {runs: func(int) (fs.FileInfo, error) { return os.Stat(installed) }},
		"moved while the transaction waited": {runs: func(n int) (fs.FileInfo, error) {
			if n < 3 {
				return os.Stat(older)
			}

			return os.Stat(installed)
		}},
		"never moved": {runs: func(int) (fs.FileInfo, error) { return os.Stat(older) }, restart: true},
		"its process could not be read": {
			runs: func(int) (fs.FileInfo, error) { return nil, errors.New("permission denied") }, restart: true},
		"moved and did not hold": {runs: func(int) (fs.FileInfo, error) { return os.Stat(installed) },
			unstable: true, restart: true},
		"ended and waiting to start": {over: map[string]string{"ActiveState": "activating", "MainPID": "0"},
			runs: func(int) (fs.FileInfo, error) { return os.Stat(installed) }, restart: true},
		"the installed binary could not be read": {path: filepath.Join(dir, "gone"),
			runs: func(int) (fs.FileInfo, error) { return os.Stat(installed) }, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			a := &answers{reply: map[string]string{shaperUnit: measured(tc.over)}}
			c, _ := h.converger(t, a)

			var asked int
			c.inspector.processExe = func(pid int) (fs.FileInfo, error) {
				if pid != 1643 {
					t.Errorf("asked about pid %d, want the unit's main process", pid)
				}
				asked++

				return tc.runs(asked)
			}

			restarted := false
			run := c.inspector.run
			c.inspector.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if args[0] == "restart" {
					restarted = true
					a.reply[shaperUnit] = measured(nil)
				}

				return run(ctx, bin, args)
			}

			var waited time.Duration
			c.stabilityWait = func(d time.Duration) {
				waited += d
				if tc.unstable && !restarted && d == c.wait {
					a.reply[shaperUnit] = measured(map[string]string{"NRestarts": "1"})
				}
			}

			path := installed
			if tc.path != "" {
				path = tc.path
			}

			got, err := c.RestartUnlessMoved(t.Context(), shaperUnit, path, time.Second)
			if err != nil {
				t.Fatal(err)
			}

			if got.Restarted != tc.restart || (len(restartCalls(a)) == 1) != tc.restart {
				t.Fatalf("answered %+v with restarts %v, want a restart: %v", got, restartCalls(a), tc.restart)
			}
			if !tc.restart && !strings.Contains(got.How, "runs the installed binary already") {
				t.Errorf("left alone saying %q", got.How)
			}
			if name == "never moved" && waited < time.Second+c.wait {
				t.Errorf("gave up after %s, want the whole settle", waited-c.wait)
			}
			if limit := time.Second + movedEvery + 2*c.wait; waited > limit {
				t.Errorf("waited %s, want at most %s", waited, limit)
			}
		})
	}
}
