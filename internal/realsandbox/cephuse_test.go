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
	var guarded []string
	for _, v := range []CephVars{TestCeph, StoreCeph, OtherStoreCeph, CompactionCeph, HomesCeph} {
		guarded = append(guarded, v.Conf, v.ImagePool, v.CachePool)
	}

	return slices.Compact(slices.Sorted(slices.Values(nonEmpty(guarded))))
}

// guardedFields are the CephVars fields that name a cluster or a pool, and cephFamilies the
// families realsandbox gives.
var (
	guardedFields = []string{"Conf", "ImagePool", "CachePool"}
	cephFamilies  = []string{"TestCeph", "StoreCeph", "OtherStoreCeph", "CompactionCeph", "HomesCeph"}
)

// cephReads is each Go file under root, but the files allowed (relative to root), that names
// a guarded variable: an exact string literal of its name in any call or none (a helper's
// argument, a constant, a map's key) or one expanding it ($NAME, ${NAME}), a family's field
// (TestCeph.CachePool) anywhere but as a map's key, or a CephVars of its own. A mention inside
// a longer message is no read.
func cephReads(root string, allowed []string, guarded []string) ([]string, error) {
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
			d.Name() == "testdata"):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || slices.Contains(allowed, rel):
			return nil
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		// A FAMILY'S FIELD AS A MAP'S KEY is a name in a message, never a read.
		keys := map[ast.Node]bool{}

		ast.Inspect(file, func(n ast.Node) bool {
			if kv, ok := n.(*ast.KeyValueExpr); ok {
				keys[kv.Key] = true
			}

			return true
		})

		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind != token.STRING {
					return true
				}

				value, err := strconv.Unquote(n.Value)
				if err != nil {
					return true
				}

				for _, name := range guarded {
					if value == name || strings.Contains(value, "$"+name) || strings.Contains(value, "${"+name+"}") {
						found = append(found, rel+": names "+name)
					}
				}
			case *ast.SelectorExpr:
				family, ok := n.X.(*ast.SelectorExpr)
				if !ok || !slices.Contains(guardedFields, n.Sel.Name) || keys[n] ||
					!slices.Contains(cephFamilies, family.Sel.Name) {
					return true
				}

				found = append(found, rel+": reads "+family.Sel.Name+"."+n.Sel.Name)
			case *ast.CompositeLit:
				if sel, ok := n.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "CephVars" {
					found = append(found, rel+": makes a CephVars")
				}
			}

			return true
		})

		return nil
	})

	return found, err
}

// moduleRoot is the module's root, two directories up, proved by its go.mod's module line.
func moduleRoot(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !strings.HasPrefix(string(mod), "module github.com/billet-dev/billet\n") {
		t.Fatalf("%s is not billet's module's root: %v", root, err)
	}

	return root
}

// EVERY REAL TEST REACHES CEPH THROUGH Ceph (#1701): no file outside this package reads the
// variables that name a cluster or the pools a test writes to, so none can write to
// production's without Ceph's refusal first. Read from the source, since the tests
// themselves skip everywhere but a prepared host.
func TestEveryRealTestReachesCephThroughTheGuard(t *testing.T) {
	t.Parallel()

	root := moduleRoot(t)
	// THE GUARD, AND THIS WALK, whose plants name what it finds.
	allowed := []string{filepath.Join("internal", "realsandbox", "ceph.go"),
		filepath.Join("internal", "realsandbox", "cephuse_test.go")}

	// THE WALK REACHES THE REAL TESTS: each of these names a variable outside the guard
	// literally, in a directory the walk must visit.
	seen, err := cephReads(root, allowed, []string{"BILLET_TEST_KERNEL", "BILLET_CEPH_RBD"})
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		filepath.Join("internal", "e2e", "realworkspace_linux_test.go") + ": names BILLET_TEST_KERNEL",
		filepath.Join("internal", "thinroot", "realthinroot_test.go") + ": names BILLET_CEPH_RBD",
	} {
		if !slices.Contains(seen, want) {
			t.Fatalf("the walk did not see %q, so it may not reach the real tests", want)
		}
	}

	found, err := cephReads(root, allowed, guardedCephVars())
	if err != nil {
		t.Fatal(err)
	}

	if len(found) > 0 {
		t.Fatalf("these read a Ceph cluster or pool for a test without realsandbox.Ceph, which refuses "+
			"production's:\n%s", strings.Join(found, "\n"))
	}
}

// THE WALK FINDS A READ, however it is written: a guarded name as a literal in a Getenv, a
// LookupEnv, a helper's argument or a constant, or a family's field handed to Getenv; never
// another variable, a mention in a message, or the allowed file.
func TestTheCephWalkFindsARead(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	for path, src := range map[string]string{
		"a/reads.go":   `_ = os.Getenv("BILLET_TEST_CACHE_POOL")`,
		"a/looks.go":   `_, _ = os.LookupEnv("BILLET_CEPH_CONF")`,
		"a/helper.go":  `_ = requiredEnv(t, "BILLET_TEST_IMAGE_POOL", "the image pool")`,
		"a/const.go":   `const v = "BILLET_CEPH_TEST_POOL"; _ = v`,
		"a/field.go":   `_ = os.Getenv(realsandbox.TestCeph.CachePool)`,
		"a/passed.go":  `_ = requiredEnv(t, realsandbox.StoreCeph.Conf, "the cluster")`,
		"a/expand.go":  `_ = os.ExpandEnv("rbd -c ${BILLET_TEST_CEPH_CONF} ls")`,
		"a/family.go":  `_ = realsandbox.CephVars{Conf: x}`,
		"b/key.go":     `_ = map[string]string{realsandbox.TestCeph.ImagePool: pool}`,
		"b/other.go":   `_ = os.Getenv("BILLET_TEST_KERNEL")`,
		"b/message.go": `t.Skip("set BILLET_TEST_IMAGE_POOL to a pool")`,
		"b/user.go":    `_ = os.Getenv(realsandbox.TestCeph.User)`,
		"g/guard.go":   `_ = os.Getenv("BILLET_TEST_IMAGE_POOL")`,
	} {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, []byte("package p\n\nfunc f() { "+src+" }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	found, err := cephReads(root, []string{filepath.Join("g", "guard.go")}, guardedCephVars())
	if err != nil {
		t.Fatal(err)
	}

	slices.Sort(found)

	want := []string{
		filepath.Join("a", "const.go") + ": names BILLET_CEPH_TEST_POOL",
		filepath.Join("a", "expand.go") + ": names BILLET_TEST_CEPH_CONF",
		filepath.Join("a", "family.go") + ": makes a CephVars",
		filepath.Join("a", "field.go") + ": reads TestCeph.CachePool",
		filepath.Join("a", "helper.go") + ": names BILLET_TEST_IMAGE_POOL",
		filepath.Join("a", "looks.go") + ": names BILLET_CEPH_CONF",
		filepath.Join("a", "passed.go") + ": reads StoreCeph.Conf",
		filepath.Join("a", "reads.go") + ": names BILLET_TEST_CACHE_POOL",
	}
	if !slices.Equal(found, want) {
		t.Errorf("found %q, want %q", found, want)
	}
}
