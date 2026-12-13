package host

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"testing"
)

// A UNIT MASKED BY A LINK TO /dev/null KEEPS ITS MASK THROUGH A ROLLBACK (#2011): the
// preserve copies the link as a link, and the restore puts it back over whatever the
// candidate left at the name, so billet's proof that a role is retired inert (a masked
// unit whose fragment is /dev/null) holds after it as before.
func TestAMaskedUnitIsPreservedAndRestoredAsItsLink(t *testing.T) {
	dir := t.TempDir()
	unit := filepath.Join(dir, "etc", "billet-node.service")
	preserved := filepath.Join(dir, "recovery", "billet-node.service")

	for _, d := range []string{filepath.Dir(unit), filepath.Dir(preserved)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(os.DevNull, unit); err != nil {
		t.Fatal(err)
	}

	if err := copyEntryIfPresent(unit, preserved); err != nil {
		t.Fatalf("preserving the masked unit: %v", err)
	}

	requireLinkTo(t, preserved, os.DevNull)

	// THE CANDIDATE LEFT A UNIT FILE AT THE NAME, as an upgrade that installed one would.
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}

	f, err := os.OpenFile(unit, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("[Unit]\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := copyEntry(preserved, unit); err != nil {
		t.Fatalf("restoring the masked unit: %v", err)
	}

	requireLinkTo(t, unit, os.DevNull)

	if _, err := os.Lstat(unit + ".billet-upgrade"); !os.IsNotExist(err) {
		t.Fatalf("the restore left its staging name (lstat: %v)", err)
	}
}

// A RELATIVE LINK IS PUT BACK AS WRITTEN, never followed from the recovery directory,
// where it would name nothing.
func TestARelativeLinkIsRestoredAsWritten(t *testing.T) {
	dir := t.TempDir()
	preserved := filepath.Join(dir, "recovery", "billet.yaml")
	target := filepath.Join(dir, "etc", "billet.yaml")

	for _, d := range []string{filepath.Dir(preserved), filepath.Dir(target)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink("../shared/billet.yaml", preserved); err != nil {
		t.Fatal(err)
	}

	if err := copyEntry(preserved, target); err != nil {
		t.Fatalf("restoring a relative link: %v", err)
	}

	requireLinkTo(t, target, "../shared/billet.yaml")
}

// An absent source preserves nothing, as before.
func TestAnAbsentEntryPreservesNothing(t *testing.T) {
	dir := t.TempDir()
	to := filepath.Join(dir, "preserved")

	if err := copyEntryIfPresent(filepath.Join(dir, "absent"), to); err != nil {
		t.Fatalf("an absent source: %v", err)
	}

	if _, err := os.Lstat(to); !os.IsNotExist(err) {
		t.Fatalf("an absent source made %s (lstat: %v)", to, err)
	}
}

// BOTH HALVES COPY BY ENTRY, a structural test because the paths they act on are the
// host's own: PreserveCurrent and RestorePreserved each name copyEntry or
// copyEntryIfPresent, so a link is neither followed on its way out nor on its way back.
func TestBothHalvesCopyALinkAsALink(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "hostupgrade.go", nil, 0)
	if err != nil {
		t.Fatalf("parse hostupgrade.go: %v", err)
	}

	for name, want := range map[string]string{
		"PreserveCurrent": "copyEntryIfPresent", "RestorePreserved": "copyEntry",
	} {
		fn := methodNamed(file, name)
		if fn == nil {
			t.Fatalf("%s is gone; this gate is watching a name that moved", name)

			return
		}

		names := false

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == want {
				names = true
			}

			return true
		})

		if !names {
			t.Errorf("%s does not copy by entry (%s), so a masked unit's link is followed into an empty "+
				"file", name, want)
		}
	}

	// AND THE RESTORE FINDS A PRESERVED ENTRY BY LSTAT: by Stat, a relative link is followed
	// from the recovery directory, found missing, and passed over with the candidate's left.
	restore := methodNamed(file, "RestorePreserved")

	lstat, stat := false, false

	ast.Inspect(restore.Body, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "os" {
				lstat = lstat || sel.Sel.Name == "Lstat"
				stat = stat || sel.Sel.Name == "Stat"
			}
		}

		return true
	})

	if !lstat || stat {
		t.Error("RestorePreserved does not find its preserved entries by os.Lstat alone")
	}
}

func requireLinkTo(t *testing.T, path, target string) {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is not a link (err %v, info %v)", path, err, info)
	}

	got, err := os.Readlink(path)
	if err != nil || got != target {
		t.Fatalf("%s links to %q (err %v), want %q", path, got, err, target)
	}
}
