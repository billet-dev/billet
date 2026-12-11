package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/billet-dev/billet/internal/claimrecord"
	"github.com/billet-dev/billet/internal/cli"
)

func envOf(vars map[string]string) cli.Env {
	return cli.Env{Stdout: io.Discard, Stderr: io.Discard, Getenv: func(k string) string { return vars[k] }}
}

// THE SERVER RECORDS ITS CLAIM WHERE THE KEY COMMANDS READ IT (#1530): in its unit's
// runtime directory when that is the one they read, with its invocation, as a record its
// own process proves; at epoch zero, as a standby. A server outside a unit giving it that
// directory, or given another one, records nothing.
func TestTheServerRecordsItsClaimWhereTheKeyCommandsReadIt(t *testing.T) {
	dir := t.TempDir()
	old := serverClaimDir
	serverClaimDir = dir
	t.Cleanup(func() { serverClaimDir = old })

	for name, runtimeDirs := range map[string]string{"no runtime directory": "", "another one": t.TempDir()} {
		if err := recordClaim(envOf(map[string]string{"RUNTIME_DIRECTORY": runtimeDirs}),
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 3); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, claimrecord.FileName)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: a record was written where the commands read (%v)", name, err)
		}
	}
	if runtime.GOOS != "linux" {
		t.Skip("a record names its process from /proc, which only Linux has")
	}
	env := envOf(map[string]string{"RUNTIME_DIRECTORY": t.TempDir() + ":" + dir, "INVOCATION_ID": "inv-7"})
	for _, epoch := range []int64{0, 3} {
		if err := recordClaim(env, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", epoch); err != nil {
			t.Fatal(err)
		}
		r, err := claimrecord.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		if r.Deployment != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || r.Epoch != epoch || r.Standby != (epoch == 0) ||
			r.PID != os.Getpid() || r.InvocationID != "inv-7" {
			t.Fatalf("recorded %+v at epoch %d", r, epoch)
		}
		if err := claimrecord.Prove(r); err != nil {
			t.Fatalf("the record does not prove the process that wrote it: %v", err)
		}
	}

	// A PROMOTION WHOSE RECORD COULD NOT BE WRITTEN LEAVES NO STANDBY'S RECORD: that one
	// names this process and would refuse past any override while it holds the claim.
	if err := recordClaim(env, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 0); err != nil {
		t.Fatal(err)
	}
	oldWrite := writeClaimRecord
	writeClaimRecord = func(string, claimrecord.Record) error { return errors.New("no space left on /run") }
	t.Cleanup(func() { writeClaimRecord = oldWrite })
	if err := recordClaim(env, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 4); err == nil {
		t.Fatal("a claim whose record could not be written answered no error")
	}
	if _, err := os.Lstat(filepath.Join(dir, claimrecord.FileName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the standby's record outlived the promotion (%v)", err)
	}
}
