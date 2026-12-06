package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/junioryono/billet/internal/claimrecord"
	"github.com/junioryono/billet/internal/cli"
)

func envOf(vars map[string]string) cli.Env {
	return cli.Env{Stdout: io.Discard, Stderr: io.Discard, Getenv: func(k string) string { return vars[k] }}
}

// THE SERVER RECORDS ITS CLAIM IN ITS UNIT'S RUNTIME DIRECTORY (#1530), with its
// invocation, as a record its own process proves; a server outside a unit that gives it
// one records nothing.
func TestTheServerRecordsItsClaimInItsRuntimeDirectory(t *testing.T) {
	t.Parallel()
	if err := recordClaim(envOf(nil), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 3); err != nil {
		t.Fatalf("a server with no runtime directory: %v", err)
	}
	if runtime.GOOS != "linux" {
		t.Skip("a record names its process from /proc, which only Linux has")
	}
	dir := t.TempDir()
	if err := recordClaim(envOf(map[string]string{"RUNTIME_DIRECTORY": dir, "INVOCATION_ID": "inv-7"}),
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 3); err != nil {
		t.Fatal(err)
	}
	r, err := claimrecord.Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r.Deployment != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || r.Epoch != 3 || r.PID != os.Getpid() ||
		r.InvocationID != "inv-7" {
		t.Fatalf("recorded %+v", r)
	}
	if err := claimrecord.Prove(r); err != nil {
		t.Fatalf("the record does not prove the process that wrote it: %v", err)
	}
	// THE FIRST OF SEVERAL, a directory of the unit's own when none is the record's.
	first, second := t.TempDir(), t.TempDir()
	if err := recordClaim(envOf(map[string]string{"RUNTIME_DIRECTORY": first + ":" + second}),
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 4); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(first, claimrecord.FileName)); err != nil {
		t.Fatalf("the record is not in the first runtime directory: %v", err)
	}
}
