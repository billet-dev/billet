package realsandbox

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// guardedCephVars are the variables naming a cluster or a pool a real test writes to, which
// only Ceph reads.
func guardedCephVars() []string {
	guarded := []string{"BILLET_CEPH_TEST_POOL"}
	for _, v := range []CephVars{TestCeph, StoreCeph} {
		guarded = append(guarded, v.Conf, v.ImagePool, v.CachePool)
	}

	return guarded
}

// cephReads is each Go file under root, but skip, that reads a guarded variable through a
// Getenv or LookupEnv call, as "path: reads NAME".
func cephReads(root, skip string, guarded []string) ([]string, error) {
	var found []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}

		switch {
		case d.IsDir() && path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" ||
			d.Name() == "testdata" || rel == skip):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go"):
			return nil
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}

			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Getenv" && sel.Sel.Name != "LookupEnv") {
				return true
			}

			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}

			if name, err := strconv.Unquote(lit.Value); err == nil && slices.Contains(guarded, name) {
				found = append(found, rel+": reads "+name)
			}

			return true
		})

		return nil
	})

	return found, err
}

// EVERY REAL TEST REACHES CEPH THROUGH Ceph (#1701): no file outside this package reads the
// variables that name a cluster or the pools a test writes to, so none can write to
// production's without Ceph's refusal first. Read from the source, since the tests
// themselves skip everywhere but a prepared host.
func TestEveryRealTestReachesCephThroughTheGuard(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	found, err := cephReads(root, filepath.Join("internal", "realsandbox"), guardedCephVars())
	if err != nil {
		t.Fatal(err)
	}

	if len(found) > 0 {
		t.Fatalf("these read a Ceph cluster or pool for a test without realsandbox.Ceph, which refuses "+
			"production's:\n%s", strings.Join(found, "\n"))
	}
}

// THE WALK FINDS A READ: a guarded variable read by Getenv or LookupEnv, in any file but
// the skipped directory's, and never another variable or a mention in a message.
func TestTheCephWalkFindsARead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	for path, src := range map[string]string{
		"a/reads.go":    `os.Getenv("BILLET_TEST_CACHE_POOL")`,
		"a/looks.go":    `os.LookupEnv("BILLET_CEPH_CONF")`,
		"b/other.go":    `os.Getenv("BILLET_TEST_KERNEL")`,
		"b/message.go":  `t.Skip("set BILLET_TEST_IMAGE_POOL")`,
		"skip/guard.go": `os.Getenv("BILLET_TEST_IMAGE_POOL")`,
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}

		body := "package p\n\nfunc f() { _ = " + src + " }\n"
		if strings.HasPrefix(src, "os.LookupEnv") {
			body = "package p\n\nfunc f() { _, _ = " + src + " }\n"
		}

		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	found, err := cephReads(root, "skip", guardedCephVars())
	if err != nil {
		t.Fatal(err)
	}

	slices.Sort(found)

	want := []string{
		filepath.Join("a", "looks.go") + ": reads BILLET_CEPH_CONF",
		filepath.Join("a", "reads.go") + ": reads BILLET_TEST_CACHE_POOL",
	}
	if !slices.Equal(found, want) {
		t.Errorf("found %q, want %q", found, want)
	}
}
