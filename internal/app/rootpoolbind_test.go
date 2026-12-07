package app

import (
	"go/ast"
	"go/parser"
	"go/token"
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

	// THE ORDER OF THE CALLS, by position: each selector call's package or receiver and name.
	var calls []string

	ast.Inspect(prove.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok {
				calls = append(calls, x.Name+"."+sel.Sel.Name)
			}
		}

		return true
	})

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
