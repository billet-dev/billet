package host

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/hostauthority"
	"github.com/junioryono/billet/internal/retirement"
)

// `billet check` WAITS OUT THE DAILY BACKUP (#1776): the host role's validation runs it,
// and on 2026-12-10 it gave up after its 30 s on a lock `billet local backup` held. Its
// identity open asks the backup wait it was given, beside the ordinary wait and the
// creation a fresh host needs, and says on standard error, never standard output, that
// it goes on waiting.
func TestTheCheckWaitsOutABackupHoldingTheAuthorityLock(t *testing.T) {
	var out, errOut bytes.Buffer

	intent := checkIntent(cli.Env{Stdout: &out, Stderr: &errOut}, checkOptions{backupWait: 7 * time.Minute})
	if !intent.Create || intent.Wait != hostauthority.Wait || intent.BackupWait != 7*time.Minute || intent.Waiting == nil {
		t.Fatalf("the check's identity open is %+v", intent)
	}

	intent.Waiting("pid 7 (billet local backup)")

	if out.Len() != 0 || !strings.Contains(errOut.String(), "billet check: the authority lock is held by "+
		"pid 7 (billet local backup), a backup; waiting for it to finish, up to 7m0s in all") {
		t.Fatalf("the wait is said on standard error alone: stdout %q, stderr %q", out.String(), errOut.String())
	}
}

// THE FLAG'S DEFAULT IS THE BOOTSTRAP'S: `--backup-wait` is retirement.BackupWait when it
// is not given, what it says when it is, and a flag --config-only refuses beside it.
func TestTheChecksBackupWaitDefaultsToTheBootstrapsBound(t *testing.T) {
	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out}

	opts, configOnly, err := parseCheck(env, nil)
	if err != nil || configOnly != nil {
		t.Fatalf("a plain check parses, got %v, %v", configOnly, err)
	}

	if opts.backupWait != retirement.BackupWait {
		t.Fatalf("the default backup wait is %s, want %s", opts.backupWait, retirement.BackupWait)
	}

	if opts, _, err = parseCheck(env, []string{"--backup-wait", "2m"}); err != nil || opts.backupWait != 2*time.Minute {
		t.Fatalf("--backup-wait 2m gave %s, %v", opts.backupWait, err)
	}

	if _, configOnly, err = parseCheck(env, []string{"--config-only", "--backup-wait", "2m"}); err != nil ||
		len(configOnly) != 1 || configOnly[0] != "--backup-wait" {
		t.Fatalf("--config-only must refuse --backup-wait beside it, got %v, %v", configOnly, err)
	}

	if _, configOnly, err = parseCheck(env, []string{"--config-only"}); err != nil || configOnly == nil || len(configOnly) != 0 {
		t.Fatalf("--config-only alone is a config-only run with nothing beside it, got %#v, %v", configOnly, err)
	}
}
