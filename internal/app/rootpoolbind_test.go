package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// A POOL IS BOUND TO ITS REGISTRY BEFORE IT IS ACTIVATED, AT THE START AND AT EVERY REOPEN
// (#1496): provePool, which both call, binds the identity its proof read before it activates
// the pool, so a drive holding another pool is never activated over the registry's thin ids.
// Held by the source, since the proof reads the host's sysfs, which no unit test stands in.
func TestAPoolIsBoundBeforeItIsActivated(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "rootpool.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var prove *ast.FuncDecl

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "provePool" {
			prove = fn
		}
	}

	if prove == nil {
		t.Fatal("rootpool.go has no provePool")
	}

	// THE ORDER OF THE CALLS, by position: each selector call's package or receiver and name,
	// and what each was asked of.
	var calls []string

	args := map[string]string{}

	ast.Inspect(prove.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok {
				name := x.Name + "." + sel.Sel.Name
				calls = append(calls, name)

				var rendered []string
				for _, a := range call.Args {
					rendered = append(rendered, types.ExprString(a))
				}

				args[name] = strings.Join(rendered, ", ")
			}
		}

		return true
	})

	// AND ASKED OF WHAT WAS PROVED: the state directory's registry bound to the proof's identity,
	// and the handle to the second proof's attachment.
	if args["thinroot.BindPool"] != "ctx, stateDir, proved.Identity" || args["pool.Bind"] != "again" {
		t.Fatalf("provePool binds the registry with (%s) and the handle with (%s), want (ctx, stateDir, "+
			"proved.Identity) and (again)", args["thinroot.BindPool"], args["pool.Bind"])
	}

	// EACH BIND'S ERROR REFUSES THE POOL: its call is an if statement's init whose body returns
	// no pool and its error.
	for _, name := range []string{"thinroot.BindPool", "pool.Bind"} {
		if !returnsOnError(prove.Body, name) {
			t.Fatalf("provePool does not refuse the pool on %s's error", name)
		}
	}

	// AND WHAT THE HANDLE IS BOUND TO IS THE SECOND PROOF, refused unless it is the first's.
	if !secondProofCompared(prove.Body) {
		t.Fatal("provePool does not prove the pool again into again and refuse it unless it is the first proof")
	}

	index := func(name string) int {
		for i, c := range calls {
			if c == name {
				return i
			}
		}

		return -1
	}

	prove1, bind, activate := index("thinpool.ProveDedicated"), index("thinroot.BindPool"), index("pool.Activate")
	if prove1 < 0 || bind < 0 || activate < 0 || prove1 > bind || bind > activate {
		t.Fatalf("provePool calls %v, want thinpool.ProveDedicated, then thinroot.BindPool, then pool.Activate", calls)
	}

	// AND THE HANDLE BOUND TO THE ATTACHMENT, once it is active and proved again.
	again := -1
	for i, c := range calls {
		if c == "thinpool.ProveDedicated" {
			again = i
		}
	}

	if attach := index("pool.Bind"); attach < 0 || attach < activate || attach < again {
		t.Fatalf("provePool calls %v, want pool.Bind after pool.Activate and the proof after it", calls)
	}
}

// returnsOnError reports whether body holds `if err := <name>(...); err != nil { return ... }`.
func returnsOnError(body *ast.BlockStmt, name string) bool {
	found := false

	ast.Inspect(body, func(n ast.Node) bool {
		stmt, ok := n.(*ast.IfStmt)
		if !ok || stmt.Init == nil || len(stmt.Body.List) == 0 {
			return true
		}

		assign, ok := stmt.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			return true
		}

		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok || types.ExprString(call.Fun) != name {
			return true
		}

		found = found || (types.ExprString(stmt.Cond) == "err != nil" && refuses(stmt.Body))

		return true
	})

	return found
}

// refuses reports whether body ends in a return of no pool and an error that carries err.
func refuses(body *ast.BlockStmt) bool {
	ret, ok := body.List[len(body.List)-1].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 2 || types.ExprString(ret.Results[0]) != "nil" {
		return false
	}

	carries := false

	ast.Inspect(ret.Results[1], func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == "err" {
			carries = true
		}

		return true
	})

	return carries
}

// secondProofCompared reports whether body proves the pool again into again and refuses it
// unless that proof is the first's: `again, err := thinpool.ProveDedicated(ctx, run, pool)`
// followed by `if err != nil || again != proved { return nil, ...err... }`.
func secondProofCompared(body *ast.BlockStmt) bool {
	assigned, compared := false, false

	ast.Inspect(body, func(n ast.Node) bool {
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			if len(stmt.Lhs) == 2 && len(stmt.Rhs) == 1 && types.ExprString(stmt.Lhs[0]) == "again" &&
				types.ExprString(stmt.Rhs[0]) == "thinpool.ProveDedicated(ctx, run, pool)" {
				assigned = true
			}
		case *ast.IfStmt:
			if types.ExprString(stmt.Cond) == "err != nil || again != proved" && refuses(stmt.Body) {
				compared = true
			}
		}

		return true
	})

	return assigned && compared
}
