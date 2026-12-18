package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

// EVERY ACCEPTED REGISTRATION WAKES THE WORKSPACE CONTROLLER (#2279), held structurally on the code
// as compiled, never its comments: the control plane makes one kick, gives its node plane a
// WithRegistered that wakes it, and gives the workspace controller that same kick, so a host's
// fingerprints are asked at once. Without either, a cold start's first browser session waited for
// the controller's next pass (#2280's measurement, 5.0 s).
func TestEveryAcceptedRegistrationWakesTheWorkspaceController(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "controlplane.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	var made, told, given bool

	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.KeyValueExpr:
			if types.ExprString(n.Key) == "workspacesKick" && types.ExprString(n.Value) == "workspacectl.NewKick()" {
				made = true
			}
		case *ast.CallExpr:
			switch types.ExprString(n.Fun) {
			case "nodeplane.WithRegistered":
				if len(n.Args) == 1 {
					if lit, ok := n.Args[0].(*ast.FuncLit); ok {
						ast.Inspect(lit.Body, func(m ast.Node) bool {
							if call, ok := m.(*ast.CallExpr); ok && types.ExprString(call.Fun) == "cp.workspacesKick.Wake" {
								told = true
							}

							return true
						})
					}
				}
			case "workspacectl.WithKick":
				if len(n.Args) == 1 && types.ExprString(n.Args[0]) == "cp.workspacesKick" {
					given = true
				}
			}
		}

		return true
	})

	if !made || !told || !given {
		t.Errorf("controlplane.go makes the kick %v, has the node plane wake it %v, gives it the workspace "+
			"controller %v; want all three", made, told, given)
	}
}
