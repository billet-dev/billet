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
			var call *ast.CallExpr

			switch st := stmt.(type) {
			case *ast.ExprStmt:
				call, _ = st.X.(*ast.CallExpr)
			case *ast.AssignStmt:
				if len(st.Rhs) == 1 {
					call, _ = st.Rhs[0].(*ast.CallExpr)
				}
			}

			if call == nil {
				continue
			}

			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if x, ok := sel.X.(*ast.Ident); ok {
					out = append(out, x.Name+"."+sel.Sel.Name)
				}
			} else if id, ok := call.Fun.(*ast.Ident); ok {
				out = append(out, id.Name)
			}
		}

		return out
	}

	t.Fatalf("%s is not in %s", fn, file)

	return nil
}
