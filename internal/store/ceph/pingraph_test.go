package ceph

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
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
var pinCalls = map[string]bool{"pinOperation": true, "PinStore": true, "PinWhere": true}

// unpinnedMethods are the exported methods of Client and Homes in files whose call graph, by name (every function
// of a name a call names taken as called, which can only add reach), reaches a destructive command and that do
// not bind their operation first: a top-level statement assigning to ctx a pin the method's own receiver takes of
// ctx, unconditionally, with an error guard at once after it, nothing before it, in its arguments or in its guard
// that reaches a destructive command, by a call or by a command's own words, and ctx never assigned again but
// from itself.
func unpinnedMethods(files []*ast.File) []string {
	type fn struct {
		decl     *ast.FuncDecl
		recv     string
		recvName string
	}

	funcs := map[string][]fn{}

	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}

			recv, recvName := "", ""
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				if star, ok := fd.Recv.List[0].Type.(*ast.StarExpr); ok {
					if id, ok := star.X.(*ast.Ident); ok {
						recv = id.Name
					}
				}

				if len(fd.Recv.List[0].Names) == 1 {
					recvName = fd.Recv.List[0].Names[0].Name
				}
			}

			funcs[fd.Name.Name] = append(funcs[fd.Name.Name], fn{decl: fd, recv: recv, recvName: recvName})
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

	// reachesDestructive says n reaches a destructive command, by a call or by a command's own words.
	reachesDestructive := func(n ast.Node) bool {
		if destructive(n) {
			return true
		}

		for _, c := range callees(n) {
			if reaches[c] {
				return true
			}
		}

		return false
	}

	isIdent := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)

		return ok && id.Name == name
	}

	// pinsCtx says stmt assigns to ctx a pin recv takes of ctx, reaching nothing destructive in its arguments, and
	// names the error it assigns beside it.
	pinsCtx := func(stmt ast.Stmt, recv string) (string, bool) {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || len(as.Rhs) != 1 || len(as.Lhs) < 2 {
			return "", false
		}

		call, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok || len(call.Args) == 0 || !isIdent(call.Args[0], "ctx") ||
			slices.ContainsFunc(call.Args, func(a ast.Expr) bool { return reachesDestructive(a) }) {
			return "", false
		}

		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !pinCalls[sel.Sel.Name] || !isIdent(sel.X, recv) {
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

		return is.Else == nil && !reachesDestructive(is.Body) &&
			slices.ContainsFunc(is.Body.List, func(s ast.Stmt) bool {
				_, ok := s.(*ast.ReturnStmt)

				return ok
			})
	}

	// takesContext says e is a callback that takes a context, which the call it is given hands one.
	takesContext := func(e ast.Expr) bool {
		lit, ok := e.(*ast.FuncLit)
		if !ok || lit.Type.Params == nil {
			return false
		}

		return slices.ContainsFunc(lit.Type.Params.List, func(f *ast.Field) bool {
			sel, ok := f.Type.(*ast.SelectorExpr)

			return ok && isIdent(sel.X, "context") && sel.Sel.Name == "Context"
		})
	}

	// argBuilders build a command's arguments and run nothing, so a destructive word in them is not a call that
	// reaches a command.
	argBuilders := map[string]bool{"append": true, "noBlocklist": true}

	// keepsCtx says, walking stmts in order, that ctx is never assigned but from itself, and every call that reaches a
	// destructive command, by its name or by a destructive word anywhere in its arguments, is given as its first
	// argument ctx or a context made from it: a name assigned from a derived call (a cleanup's
	// `context.WithTimeout(context.WithoutCancel(ctx), …)`), trusted only until it is assigned anything else, every
	// context constructor taking its parent first.
	keepsCtx := func(stmts []ast.Stmt, recv string) bool {
		names := map[string]bool{"ctx": true}

		// locals are the method's own closures, whose bodies the walk checks where they are written.
		locals := map[string]bool{}

		var derived func(e ast.Expr) bool
		derived = func(e ast.Expr) bool {
			if id, ok := e.(*ast.Ident); ok {
				return names[id.Name]
			}

			call, ok := e.(*ast.CallExpr)

			return ok && len(call.Args) > 0 && derived(call.Args[0])
		}

		kept := true

		// TRUST IS SCOPED: what a block grants (a name made derived inside an if, a loop or a case) ends with it,
		// and what it revokes outlives it, so no branch establishes a context the code after it relies on.
		type frame struct {
			node  ast.Node
			saved map[string]bool
		}

		var stack []frame

		for _, s := range stmts {
			ast.Inspect(s, func(n ast.Node) bool {
				if n == nil {
					top := stack[len(stack)-1]
					stack = stack[:len(stack)-1]

					if top.saved != nil {
						for name, d := range names {
							if !d && top.saved[name] {
								top.saved[name] = false
							}
						}

						names = top.saved
					}

					return true
				}

				var saved map[string]bool

				switch n.(type) {
				case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
					saved = maps.Clone(names)
				}

				stack = append(stack, frame{node: n, saved: saved})

				switch n := n.(type) {
				case *ast.AssignStmt:
					for i, l := range n.Lhs {
						id, ok := l.(*ast.Ident)
						if !ok || id.Name == "_" {
							continue
						}

						rhs := n.Rhs[0]
						if len(n.Rhs) == len(n.Lhs) {
							rhs = n.Rhs[i]
						} else if i > 0 {
							// A CALL'S LATER RESULTS (a cancel, an error) are no context of it.
							names[id.Name] = false

							continue
						}

						if _, ok := rhs.(*ast.FuncLit); ok {
							locals[id.Name] = true
						}

						isDerived := derived(rhs)
						if id.Name == "ctx" && !isDerived {
							kept = false
						}

						names[id.Name] = isDerived
					}
				case *ast.CallExpr:
					// BY NAME, ONLY THE PACKAGE'S OWN FUNCTIONS AND THE RECEIVER'S METHODS: another package's
					// function of the same name (slices.Clone) is judged by its words alone.
					name, local := "", false

					switch f := n.Fun.(type) {
					case *ast.Ident:
						name, local = f.Name, true
					case *ast.SelectorExpr:
						if isIdent(f.X, recv) {
							name = f.Sel.Name
						}
					}

					if argBuilders[name] || (local && locals[name]) {
						return kept
					}

					words := slices.ContainsFunc(n.Args, func(a ast.Expr) bool { return destructive(a) })

					if (reaches[name] || words) && len(n.Args) > 0 && !derived(n.Args[0]) {
						kept = false
					}

					// A CONTEXT MADE FROM NOTHING, given to anything, and a callback that takes a context given
					// to a call that is not handed the pin's: whatever builds the command, it runs unbound.
					if slices.ContainsFunc(n.Args, func(a ast.Expr) bool {
						c, ok := a.(*ast.CallExpr)
						if !ok {
							return false
						}

						sel, ok := c.Fun.(*ast.SelectorExpr)

						return ok && isIdent(sel.X, "context") && (sel.Sel.Name == "Background" || sel.Sel.Name == "TODO")
					}) {
						kept = false
					}

					if slices.ContainsFunc(n.Args, takesContext) && (len(n.Args) == 0 || !derived(n.Args[0])) {
						kept = false
					}
				}

				return kept
			})
		}

		return kept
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
				if errName, ok := pinsCtx(stmt, f.recvName); ok {
					pinned = i+1 < len(list) && guards(list[i+1], errName) && keepsCtx(list[i+2:], f.recvName)

					break
				}

				if reachesDestructive(stmt) || slices.ContainsFunc(callees(stmt), func(c string) bool {
					return pinCalls[c]
				}) {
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
		"func noBlocklist(args ...string) []string { return args }\n" +
		"func (c *Client) pinOperation(ctx context.Context) (context.Context, error) { return ctx, nil }\n" +
		"func (c *Client) run(ctx context.Context, args ...string) error { return nil }\n" +
		"func (c *Client) undo(ctx context.Context, f func(context.Context) error) error { return f(ctx) }\n"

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
		"another client's": {"other := &Client{}\nctx, err := other.pinOperation(ctx)\nif err != nil { return err }\n" +
			"return c.run(ctx, \"rm\", \"x\")", false},
		"of another context": {"ctx, err := c.pinOperation(context.Background())\nif err != nil { return err }\n" +
			"return c.run(ctx, \"rm\", \"x\")", false},
		"removing in its guard": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return c.run(ctx, \"rm\", \"x\") }\n" +
			"return c.run(ctx, \"rm\", \"y\")", false},
		"its binding dropped": {"orig := ctx\nctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"ctx = orig\nreturn c.run(ctx, \"rm\", \"x\")", false},
		"its binding dropped for another": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"ctx = context.Background()\nreturn c.run(ctx, \"rm\", \"x\")", false},
		"derived from its binding": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"ctx = context.WithoutCancel(ctx)\nreturn c.run(ctx, \"rm\", \"x\")", true},
		"its binding replaced, its values kept": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"ctx = context.WithValue(context.Background(), \"k\", ctx.Value(\"k\"))\n" +
			"return c.run(ctx, \"rm\", \"x\")", false},
		"removing under another context": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"_ = ctx\nreturn c.run(context.Background(), \"rm\", \"x\")", false},
		"its words built apart": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"_ = ctx\nreturn c.run(context.Background(), noBlocklist(\"trash\", \"mv\", \"x\")...)", false},
		"a cleanup's context replaced": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"cleanupCtx := context.WithoutCancel(ctx)\ncleanupCtx = context.Background()\n" +
			"return c.run(cleanupCtx, \"rm\", \"x\")", false},
		"a context by another name": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"_ = ctx\ncleanup := context.Background()\nreturn c.run(cleanup, \"rm\", \"x\")", false},
		"its arguments built apart": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"_ = ctx\nargs := noBlocklist(\"trash\", \"mv\", \"x\")\nreturn c.run(context.Background(), args...)", false},
		"a rollback handed another context": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"_ = ctx\nreturn c.undo(nil, func(ctx context.Context) error { return c.run(ctx, \"rm\", \"x\") })", false},
		"a rollback handed the pin's": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"return c.undo(ctx, func(ctx context.Context) error { return c.run(ctx, \"rm\", \"x\") })", true},
		"a context trusted on one branch": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"var cleanup context.Context\nif ctx.Err() == nil {\ncleanup = ctx\n}\nreturn c.run(cleanup, \"rm\", \"x\")",
			false},
		"a cleanup's context in its own block": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"if ctx.Err() == nil {\ncleanupCtx := context.WithoutCancel(ctx)\nreturn c.run(cleanupCtx, \"rm\", \"x\")\n}\n" +
			"return nil", true},
		"a cleanup's context kept": {"ctx, err := c.pinOperation(ctx)\nif err != nil { return err }\n" +
			"cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 0)\ndefer cancel()\n" +
			"return c.run(cleanupCtx, \"rm\", \"x\")", true},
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
