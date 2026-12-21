package ceph

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// destructiveWords are the words of a ceph or rbd command that removes, moves or rewrites what a store holds
// (#2369): a function whose body holds one as a string reaches a destructive command.
var destructiveWords = map[string]bool{
	"rm": true, "purge": true, "unprotect": true, "rename": true, "mv": true, "flatten": true, "resize": true,
	"rollback": true, "remove": true, "deauthorize": true, "evict": true, "del": true,
}

// pinExempt are the exported methods that reach a destructive command and pin nothing at their entry, each with
// why: a method a reviewer exempts says so here, or the test below fails.
var pinExempt = map[string]string{
	"Homes.Ensure": "it delegates whole to EnsureFenced, which pins once its request is one",
}

// pinCalls are the calls that bind an operation to one cluster.
var pinCalls = map[string]bool{"pinOperation": true, "PinStore": true, "PinWhere": true}

// EVERY EXPORTED METHOD THAT REACHES A DESTRUCTIVE COMMAND BINDS ITS OPERATION TO ONE CLUSTER BEFORE ANYTHING THAT
// REACHES ONE (#2369): read from the package's own source, by a call graph by name (every function of a name a
// call names is taken as called, which can only add reach), so a new method that removes something fails here
// until it pins, or is exempted with a reason.
func TestEveryMethodThatRemovesSomethingIsPinned(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}

	type fn struct {
		decl *ast.FuncDecl
		recv string
	}

	funcs := map[string][]fn{}

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}

		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}

			recv := ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				if star, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
					if id, ok := star.X.(*ast.Ident); ok {
						recv = id.Name
					}
				}
			}

			funcs[fd.Name.Name] = append(funcs[fd.Name.Name], fn{decl: fd, recv: recv})
		}
	}

	callees := func(n ast.Node) []string {
		var out []string

		ast.Inspect(n, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			switch f := call.Fun.(type) {
			case *ast.Ident:
				out = append(out, f.Name)
			case *ast.SelectorExpr:
				out = append(out, f.Sel.Name)
			}

			return true
		})

		return out
	}

	destructive := func(n ast.Node) bool {
		found := false

		ast.Inspect(n, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && destructiveWords[s] {
					found = true
				}
			}

			return !found
		})

		return found
	}

	reaches := map[string]bool{}

	for name, fs := range funcs {
		for _, f := range fs {
			if destructive(f.decl.Body) {
				reaches[name] = true
			}
		}
	}

	for changed := true; changed; {
		changed = false

		for name, fs := range funcs {
			if reaches[name] {
				continue
			}

			for _, f := range fs {
				for _, c := range callees(f.decl.Body) {
					if reaches[c] && !pinCalls[c] {
						reaches[name], changed = true, true

						break
					}
				}
			}
		}
	}

	var unpinned []string

	for name, fs := range funcs {
		for _, f := range fs {
			if !ast.IsExported(name) || (f.recv != "Client" && f.recv != "Homes") || !reaches[name] {
				continue
			}

			key := f.recv + "." + name
			if _, ok := pinExempt[key]; ok {
				continue
			}

			// THE PIN AMONG ITS TOP-LEVEL STATEMENTS, nothing before it reaching a destructive command.
			pinnedFirst := false

			for _, stmt := range f.decl.Body.List {
				calls := callees(stmt)

				isPin := false
				for _, c := range calls {
					if pinCalls[c] {
						isPin = true
					}
				}

				if isPin {
					pinnedFirst = true

					break
				}

				reachedFirst := false
				for _, c := range calls {
					if reaches[c] {
						reachedFirst = true
					}
				}

				if reachedFirst {
					break
				}
			}

			if !pinnedFirst {
				unpinned = append(unpinned, key)
			}
		}
	}

	sort.Strings(unpinned)

	for _, key := range unpinned {
		t.Errorf("%s reaches a destructive command and binds its operation to no cluster before it: pin it at its "+
			"entry (pinOperation, PinWhere), or exempt it in pinExempt with the reason", key)
	}

	for key, why := range pinExempt {
		if strings.TrimSpace(why) == "" {
			t.Errorf("%s is exempted with no reason", key)
		}
	}
}
