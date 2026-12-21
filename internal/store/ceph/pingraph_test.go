package ceph

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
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
var pinCalls = map[string]bool{"pinOperation": true, "pinCacheOperation": true, "PinStore": true, "PinWhere": true}

// unpinnedMethods are the exported methods of Client and Homes in files whose call graph, by name (every function
// of a name a call names taken as called, which can only add reach), reaches a destructive command and that do
// not bind their operation first: a top-level statement assigning a pin's context to ctx, unconditionally, with
// an error guard at once after it, and nothing before it that reaches a destructive command, by a call or by a
// command's own words.
func unpinnedMethods(files []*ast.File) []string {
	type fn struct {
		decl *ast.FuncDecl
		recv string
	}

	funcs := map[string][]fn{}

	for _, f := range files {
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

	// pinsCtx says stmt assigns a pin's context to ctx, and names the error it assigns beside it.
	pinsCtx := func(stmt ast.Stmt) (string, bool) {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) < 2 {
			return "", false
		}

		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok {
			return "", false
		}

		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !pinCalls[sel.Sel.Name] {
			return "", false
		}

		first, ok := as.Lhs[0].(*ast.Ident)
		if !ok || first.Name != "ctx" {
			return "", false
		}

		last, ok := as.Lhs[len(as.Lhs)-1].(*ast.Ident)
		if !ok || last.Name == "_" {
			return "", false
		}

		return last.Name, true
	}

	// guards says stmt returns when errName is not nil.
	guards := func(stmt ast.Stmt, errName string) bool {
		is, ok := stmt.(*ast.IfStmt)
		if !ok || is.Init != nil {
			return false
		}

		cond, ok := is.Cond.(*ast.BinaryExpr)
		if !ok || cond.Op != token.NEQ {
			return false
		}

		x, ok := cond.X.(*ast.Ident)
		if !ok || x.Name != errName {
			return false
		}

		if y, ok := cond.Y.(*ast.Ident); !ok || y.Name != "nil" {
			return false
		}

		return len(is.Body.List) > 0 && slices.ContainsFunc(is.Body.List, func(s ast.Stmt) bool {
			_, ok := s.(*ast.ReturnStmt)

			return ok
		})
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

			pinned := false
			list := f.decl.Body.List

			for i, stmt := range list {
				if errName, ok := pinsCtx(stmt); ok {
					pinned = i+1 < len(list) && guards(list[i+1], errName)

					break
				}

				reachedFirst := destructive(stmt)
				for _, c := range callees(stmt) {
					if reaches[c] || pinCalls[c] {
						reachedFirst = true
					}
				}

				if reachedFirst {
					break
				}
			}

			if !pinned {
				unpinned = append(unpinned, key)
			}
		}
	}

	sort.Strings(unpinned)

	return unpinned
}

// EVERY EXPORTED METHOD THAT REACHES A DESTRUCTIVE COMMAND BINDS ITS OPERATION TO ONE CLUSTER BEFORE ANYTHING THAT
// REACHES ONE (#2369): read from the package's own source, so a new method that removes something fails here until
// it pins, or is exempted with a reason.
func TestEveryMethodThatRemovesSomethingIsPinned(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}

	var files []*ast.File

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}

		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}

		files = append(files, f)
	}

	for _, key := range unpinnedMethods(files) {
		t.Errorf("%s reaches a destructive command and binds its operation to no cluster before it: pin it at its "+
			"entry (pinOperation, PinWhere), or exempt it in pinExempt with the reason", key)
	}

	for key, why := range pinExempt {
		if strings.TrimSpace(why) == "" {
			t.Errorf("%s is exempted with no reason", key)
		}
	}
}

// THE CHECK TAKES ONLY A PIN THAT BINDS (#2369): one whose context is discarded, taken only on a branch, deferred,
// left unguarded, or taken after a command that removes something, binds nothing, and the check says so.
func TestTheCheckTakesOnlyAPinThatBinds(t *testing.T) {
	t.Parallel()

	const head = "package ceph\nimport \"context\"\ntype Client struct{}\n" +
		"func (c *Client) pinOperation(ctx context.Context) (context.Context, error) { return ctx, nil }\n" +
		"func (c *Client) run(ctx context.Context, args ...string) error { return nil }\n"

	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"pinned and guarded": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"return c.run(ctx, \"rm\", \"x\")", true},
		"its context discarded": {"_, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"return c.run(ctx, \"rm\", \"x\")", false},
		"its error discarded": {"ctx, _ := c.pinOperation(ctx)\nreturn c.run(ctx, \"rm\", \"x\")", false},
		"unguarded":           {"ctx, err := c.pinOperation(ctx)\n_ = err\nreturn c.run(ctx, \"rm\", \"x\")", false},
		"on a branch": {"if ctx != nil {\nctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n_ = ctx\n}\n" +
			"return c.run(ctx, \"rm\", \"x\")", false},
		"deferred": {"defer c.pinOperation(ctx)\nreturn c.run(ctx, \"rm\", \"x\")", false},
		"after a removal": {"if err := c.run(ctx, \"rm\", \"x\"); err != nil { return err }\n" +
			"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\nreturn c.run(ctx, \"ls\")", false},
	} {
		src := head + "func (c *Client) Remove(ctx context.Context) error {\n" + c.body + "\n}\n"

		f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		got := unpinnedMethods([]*ast.File{f})
		if ok := len(got) == 0; ok != c.ok {
			t.Errorf("%s: the check found %v unpinned, want pinned %t", name, got, c.ok)
		}
	}
}
