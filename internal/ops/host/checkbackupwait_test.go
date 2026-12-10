package host

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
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

// THE CHECK OPENS ITS IDENTITY THROUGH checkIntent, and `billet local up`'s check asks the
// backup wait: every hostauthority.Open in check.go passes checkIntent's answer, and the
// checkOptions local up hands its check name retirement.BackupWait as its backupWait.
func TestTheChecksIdentityOpenIsCheckIntent(t *testing.T) {
	fset := token.NewFileSet()

	found := 0

	for _, file := range []string{"check.go", "localup.go"} {
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			switch fn := types.ExprString(call.Fun); {
			case fn == "hostauthority.Open" && file == "check.go":
				found++

				if len(call.Args) != 3 || !strings.HasPrefix(types.ExprString(call.Args[2]), "checkIntent(") {
					t.Errorf("%s: the check opens its identity with %s, not checkIntent", fset.Position(call.Pos()),
						types.ExprString(call.Args[len(call.Args)-1]))
				}
			case fn == "check" && file == "localup.go" && len(call.Args) == 3:
				found++

				if !asksBackupWait(call.Args[2]) {
					t.Errorf("%s: local up's check is without the backup wait", fset.Position(call.Pos()))
				}
			}

			return true
		})
	}

	if found != 2 {
		t.Fatalf("found %d of the check's identity open and local up's check, want one of each", found)
	}
}

// asksBackupWait says whether opts is a checkOptions literal whose backupWait is
// retirement.BackupWait.
func asksBackupWait(opts ast.Expr) bool {
	lit, ok := opts.(*ast.CompositeLit)
	if !ok {
		return false
	}

	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if ok && types.ExprString(kv.Key) == "backupWait" && types.ExprString(kv.Value) == "retirement.BackupWait" {
			return true
		}
	}

	return false
}
