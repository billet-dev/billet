package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// A NODE'S GUEST BRIDGES' WAY OUT IS KEPT AT ITS START, ONCE ITS EGRESS HOST IS READIED AND BEFORE ANY
// GUEST (GHSA-7m25): nodeEgressOptions calls the provider's KeepBridgeExit, a statement of its own, after
// the host's Prepare.
func TestANodeKeepsItsGuestBridgesWayOutAtItsStart(t *testing.T) {
	t.Parallel()

	calls := topCalls(t, "nodemonitoring.go", "nodeEgressOptions")
	prepared, kept := slices.Index(calls, "host.Prepare"), slices.Index(calls, "fc.KeepBridgeExit")

	if prepared < 0 || kept < 0 || kept < prepared {
		t.Errorf("nodeEgressOptions calls %q, want host.Prepare and then fc.KeepBridgeExit", calls)
	}
}

// topCalls is the selector call of every statement at the top of fn's body in file, in order, as
// "receiver.Method": a call inside a branch, or commented out, is not one.
func topCalls(t *testing.T, file, fn string) []string {
	t.Helper()

	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range f.Decls {
		decl, ok := d.(*ast.FuncDecl)
		if !ok || decl.Name.Name != fn || decl.Body == nil {
			continue
		}

		var out []string

		for _, stmt := range decl.Body.List {
			var expr ast.Expr

			switch st := stmt.(type) {
			case *ast.ExprStmt:
				expr = st.X
			case *ast.AssignStmt:
				if len(st.Rhs) == 1 {
					expr = st.Rhs[0]
				}
			}

			call, ok := expr.(*ast.CallExpr)
			if !ok {
				continue
			}

			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				if x, ok := fun.X.(*ast.Ident); ok {
					out = append(out, x.Name+"."+fun.Sel.Name)
				}
			case *ast.Ident:
				out = append(out, fun.Name)
			}
		}

		return out
	}

	t.Fatalf("%s is not in %s", fn, file)

	return nil
}
