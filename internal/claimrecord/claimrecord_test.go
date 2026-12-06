package claimrecord

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeProc points the package at a /proc of the test's own, with this boot's id and a
// process table of pid to start time, and puts the real one back after.
func fakeProc(t *testing.T, boot string, procs map[int]uint64) {
	t.Helper()
	root := t.TempDir()
	if boot != "" {
		dir := filepath.Join(root, "proc", "sys", "kernel", "random")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "boot_id"), []byte(boot+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for pid, start := range procs {
		dir := filepath.Join(root, "proc", fmt.Sprint(pid))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// THE COMM HOLDS A SPACE AND A PARENTHESIS, as a process's name may.
		stat := fmt.Sprintf("%d (billet (server)) S 1 %s%d 0 0\n", pid, strings.Repeat("0 ", 17), start)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
}

// A RECORD PROVES ITS CONTROLLER ONLY WHILE THAT PROCESS RUNS: written by this process
// and read back, it proves itself; from another boot, of a pid that is gone or is
// another process now, or where the boot cannot be read, it proves nothing, and that is
// could-not-tell.
func TestARecordProvesOnlyAControllerStillRunning(t *testing.T) {
	fakeProc(t, "boot-1", map[int]uint64{os.Getpid(): 4242})
	self, err := Self("dep-1", 7, "inv-1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Write(dir, self); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir)
	if err != nil || got != self {
		t.Fatalf("read back %+v, %v, want %+v", got, err, self)
	}
	if err := Prove(got); err != nil {
		t.Fatalf("a record of a process still running: %v", err)
	}
	// A STANDBY'S RECORD SAYS SO, with no epoch.
	standby, err := Self("dep-1", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, standby); err != nil {
		t.Fatal(err)
	}
	if r, err := Read(dir); err != nil || !r.Standby || r.Epoch != 0 {
		t.Fatalf("a standby's record read back as %+v, %v", r, err)
	}

	for name, c := range map[string]struct {
		boot  string
		procs map[int]uint64
		want  string
	}{
		"another boot":        {"boot-2", map[int]uint64{os.Getpid(): 4242}, "another boot"},
		"a process gone":      {"boot-1", map[int]uint64{}, "is not running"},
		"a pid reused":        {"boot-1", map[int]uint64{os.Getpid(): 4243}, "another process now"},
		"a boot not readable": {"", map[int]uint64{os.Getpid(): 4242}, "boot's id"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeProc(t, c.boot, c.procs)
			if err := Prove(got); !errors.Is(err, ErrNotProved) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("answered %v, want could-not-tell saying %q", err, c.want)
			}
		})
	}
}

// A RECORD THAT CANNOT BE TRUSTED IS NO RECORD: absent, a link, writable by another,
// carrying a member it does not know, of another schema, or naming no process, each is
// could-not-tell; and none is written.
func TestARecordThatCannotBeTrustedIsNone(t *testing.T) {
	good := Record{Schema: schema, Deployment: "dep-1", Epoch: 7, PID: 42, StartTicks: 4242, BootID: "boot-1"}
	if err := Write(t.TempDir(), Record{Schema: schema, Deployment: "dep-1"}); err == nil {
		t.Fatal("a record naming no process was written")
	}
	dir := t.TempDir()
	if _, err := Read(dir); !errors.Is(err, ErrNotProved) || !strings.Contains(err.Error(), "not there") {
		t.Fatalf("an absent record answered %v", err)
	}
	if err := Write(dir, good); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(string){
		"a link": func(p string) {
			target := p + ".real"
			if err := os.WriteFile(target, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
		},
		"writable by others": func(p string) {
			if err := os.Chmod(p, 0o622); err != nil {
				t.Fatal(err)
			}
		},
		"an unknown member": func(p string) {
			if err := os.WriteFile(p, []byte(strings.Replace(string(body), "{", `{"holder":"x",`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"another schema": func(p string) {
			if err := os.WriteFile(p, []byte(strings.Replace(string(body), `"schema":1`, `"schema":2`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"no epoch": func(p string) {
			if err := os.WriteFile(p, []byte(strings.Replace(string(body), `"epoch":7`, `"epoch":0`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a standby with an epoch": func(p string) {
			if err := os.WriteFile(p, []byte(strings.Replace(string(body), `"epoch":7`, `"standby":true,"epoch":7`, 1)),
				0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := t.TempDir()
			p := filepath.Join(d, FileName)
			if err := os.WriteFile(p, body, 0o600); err != nil {
				t.Fatal(err)
			}
			mutate(p)
			if r, err := Read(d); !errors.Is(err, ErrNotProved) {
				t.Fatalf("read %+v, %v, want could-not-tell", r, err)
			}
		})
	}
}
