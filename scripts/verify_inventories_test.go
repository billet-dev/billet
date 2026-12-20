package scripts_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// inventoryExempt is each test, "<file> <Test>", or each test of a file, "<file>", that walks a
// directory from above its own package and still holds nothing across the tree's Go, so verify
// need not run it for another package's change: the reason is its own.
var inventoryExempt = map[string]string{
	"internal/guestbrowser/pack_test.go":            "walks the profile packs it made, beside paths it names that climb",
	"internal/guestcheckout/publish_test.go":        "walks the repositories it made",
	"internal/guestclone/fork_test.go":              "walks the checkout it forked",
	"internal/hostarchive/hostarchive_test.go":      "walks the archive it wrote and restored",
	"internal/ops/fleetops/jobsite_test.go":         "walks the jobs site it rendered and the example under docs/",
	"internal/ops/host/localbackup_sealing_test.go": "walks the archive it wrote and reads one unit file",
	"internal/tfclass/tfclass_test.go":              "walks terraform/, which no Go change edits and the reader map selects it for",
	"internal/realsandbox/cephuse_test.go TestTheCephWalkFindsARead": "walks the fixture tree it made, " +
		"proving the walk the inventory beside it runs",
	// THE ASSEMBLY'S PROOF AUDIT lists its own package, ".", with its dependencies' export data,
	// and holds internal/app's own source, which its own changes select it for.
	"internal/app/proofs_test.go TestEachMakerDoesItsStepBeforeItsProof": "lists and audits internal/app " +
		"alone",
	"internal/app/proofs_test.go TestOnlyTheProvingStepsMakeTheirProofs": "lists and audits internal/app alone",
}

// inventoryRun is verify-changed.sh's inventory runs, `inventory <dir> -run '^(A|B)$' ./<dir>`.
var inventoryRun = regexp.MustCompile(`(?m)^\s*inventory ([A-Za-z0-9_/.-]+) -run '\^\(([A-Za-z0-9_|]+)\)\$' \./([A-Za-z0-9_/.-]+)$`)

// walkKind is how a call reads the tree: a walk of a directory, which reads the tree only from a
// path above its package, or a listing of the whole module, which always does.
type walkKind int

const (
	noWalk walkKind = iota
	dirWalk
	moduleWalk
)

// callWalks is how call reads the tree, as its source spells it.
func callWalks(call *ast.CallExpr) walkKind {
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return noWalk
	}

	x, ok := fn.X.(*ast.Ident)
	if !ok {
		return noWalk
	}

	switch {
	case x.Name == "filepath" && (fn.Sel.Name == "Walk" || fn.Sel.Name == "WalkDir"),
		x.Name == "parser" && fn.Sel.Name == "ParseDir":
		return dirWalk
	case x.Name == "importcheck", x.Name == "packages" && fn.Sel.Name == "Load":
		return moduleWalk
	case x.Name == "exec" && (fn.Sel.Name == "Command" || fn.Sel.Name == "CommandContext"):
		args := call.Args
		if fn.Sel.Name == "CommandContext" && len(args) > 0 {
			args = args[1:]
		}

		// `go list`, its arguments spelled or appended.
		if len(args) >= 2 && isString(args[0], "go") && mentionsString(args[1], "list") {
			return moduleWalk
		}
	}

	return noWalk
}

func isString(e ast.Expr, s string) bool {
	lit, ok := e.(*ast.BasicLit)

	return ok && lit.Kind == token.STRING && lit.Value == `"`+s+`"`
}

func mentionsString(e ast.Expr, s string) bool {
	found := false

	ast.Inspect(e, func(n ast.Node) bool {
		if lit, ok := n.(ast.Expr); ok && isString(lit, s) {
			found = true
		}

		return !found
	})

	return found
}

// climbs reports whether src names a path above its package: a join of two or more "..", or a
// string beginning "../".
func climbs(src []byte) bool {
	return strings.Contains(string(src), `filepath.Join("..", ".."`) || strings.Contains(string(src), `"../`)
}

// inventoriesIn is each Test function of the file at path that reads the tree beyond its package:
// one that reaches, itself or through a function of the same file, a listing of the whole module,
// or a walk of a directory in a file that names a path above its package.
func inventoriesIn(t *testing.T, path string) []string {
	t.Helper()

	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	above := climbs(src)
	funcs := map[string]bool{}
	reads := map[string]bool{}
	calls := map[string][]string{}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil {
			continue
		}

		name := fn.Name.Name
		funcs[name] = true

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			switch callWalks(call) {
			case moduleWalk:
				reads[name] = true
			case dirWalk:
				reads[name] = reads[name] || above
			case noWalk:
			}

			if id, ok := call.Fun.(*ast.Ident); ok {
				calls[name] = append(calls[name], id.Name)
			}

			return true
		})
	}

	var reaches func(name string, seen map[string]bool) bool

	reaches = func(name string, seen map[string]bool) bool {
		if reads[name] {
			return true
		}

		if seen[name] {
			return false
		}

		seen[name] = true

		for _, c := range calls[name] {
			if funcs[c] && reaches(c, seen) {
				return true
			}
		}

		return false
	}

	var out []string

	for name := range funcs {
		if strings.HasPrefix(name, "Test") && reaches(name, map[string]bool{}) {
			out = append(out, name)
		}
	}

	sort.Strings(out)

	return out
}

// EVERY TEST THAT READS THE TREE BEYOND ITS PACKAGE IS RUN FOR ANY GO CHANGE (#2355): a test that
// holds what it finds in every package's source, or every package's listing, fails on a change to
// some other package, which verify's selection never tests it for, as #2352 broke main on
// internal/ops/host's inventory of the backup block's readers. Each such test outside scripts/ is
// run by name in its own package by verify-changed.sh's inventories, or exempted above with its
// reason; and every test an inventory runs is one this finds, in that very package.
func TestEveryInventoryOfTheTreeIsRunForAnyGoChange(t *testing.T) {
	t.Parallel()

	root := ".."
	script := readFile(t, "verify-changed.sh")

	runs := map[string][]string{}

	for _, m := range inventoryRun.FindAllStringSubmatch(script, -1) {
		if m[1] != m[3] {
			t.Errorf("verify-changed.sh's inventory for %s runs ./%s; want the package it names", m[1], m[3])
		}

		runs[m[1]] = append(runs[m[1]], strings.Split(m[2], "|")...)
	}

	// EVERY inventory LINE IS ONE THIS READS: another shape would be passed over unread.
	if lines := len(regexp.MustCompile(`(?m)^\s*inventory `).FindAllString(script, -1)); lines != len(runs) {
		t.Errorf("verify-changed.sh gives %d inventory lines and %d read as `inventory <dir> -run '^(A)$' ./<dir>`",
			lines, len(runs))
	}

	// THIS TEST IS ITSELF AN INDEX, run for any Go change: an inventory added in a package of its
	// own, with nothing under scripts/ changed, would otherwise be found only by CI.
	for _, gate := range []string{"verify-changed.sh", "gates/premerge.sh"} {
		if !strings.Contains(readFile(t, gate), "|TestEveryInventoryOfTheTreeIsRunForAnyGoChange)$' ./scripts") {
			t.Errorf("%s does not run TestEveryInventoryOfTheTreeIsRunForAnyGoChange among the tree's indexes", gate)
		}
	}

	found := map[string][]string{}
	exemptSeen := map[string]bool{}

	for _, top := range []string{"cmd", "internal", "ee"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}

			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			rel = filepath.ToSlash(rel)

			for _, name := range inventoriesIn(t, path) {
				for _, key := range []string{rel, rel + " " + name} {
					if _, ok := inventoryExempt[key]; ok {
						exemptSeen[key] = true

						name = ""
					}
				}

				if name != "" {
					dir := filepath.ToSlash(filepath.Dir(rel))
					found[dir] = append(found[dir], name)
				}
			}

			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}

	for dir, names := range found {
		for _, name := range names {
			if !slices.Contains(runs[dir], name) {
				t.Errorf("%s's %s reads the tree beyond its package, and verify-changed.sh runs no inventory of it; "+
					"name it in `inventory %s -run '^(...)$' ./%s`, or exempt it here with its reason", dir, name, dir, dir)
			}
		}
	}

	for dir, names := range runs {
		for _, name := range names {
			if !slices.Contains(found[dir], name) {
				t.Errorf("verify-changed.sh runs %s in %s as an inventory, and it is no test there reading the tree",
					name, dir)
			}
		}
	}

	for key := range inventoryExempt {
		if !exemptSeen[key] {
			t.Errorf("%s is exempted as an inventory, and is no test reading the tree", key)
		}
	}

	// THE WALK FINDS WHAT IT IS FOR: the inventory #2355 was found by, one through a helper of its
	// file, and one listing the module.
	for dir, name := range map[string]string{
		"internal/ops/host":    "TestNoRunningNodeReadsTheBackupBlock",
		"internal/realsandbox": "TestEveryRealTestReachesCephThroughTheGuard",
		"internal/integration": "TestAnApplicationOwnersIDIsReadWithItsType",
	} {
		if !slices.Contains(found[dir], name) {
			t.Errorf("the walk did not find %s's %s; found %v", dir, name, found)
		}
	}
}
