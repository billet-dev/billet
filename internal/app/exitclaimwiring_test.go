package app

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"testing"
)

// A NODE RUN WITH ALLOW_UNLOCKED_DEPLOYMENT IS BUILT TO MAKE NO EXIT CLAIM (#2347): Node.Run hands its
// runner node.WithUnlockedCustody exactly when the config allows an unlocked deployment, appended to the
// options the runner is built with, since such a node may not hold the lock that proves an earlier
// process ended. node's own tests hold what the option refuses.
func TestAnUnlockedNodesRunnerMakesNoExitClaim(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	f, err := parser.ParseFile(fset, "node.go", nil, 0)
	if err != nil {
		t.Fatalf("parse node.go: %v", err)
	}

	render := func(n ast.Node) string {
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatalf("render: %v", err)
		}

		return b.String()
	}

	var run *ast.FuncDecl

	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "Run" && fn.Recv != nil &&
			render(fn.Recv.List[0].Type) == "*Node" {
			run = fn
		}
	}

	if run == nil {
		t.Fatal("node.go declares no (*Node).Run")
	}

	gated, built := 0, false

	ast.Inspect(run.Body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.IfStmt:
			if render(s.Cond) == "cfg.Node.AllowUnlockedDeployment" && len(s.Body.List) == 1 &&
				render(s.Body.List[0]) == "runnerOpts = append(runnerOpts, node.WithUnlockedCustody())" &&
				s.Else == nil {
				gated++
			}
		case *ast.CallExpr:
			if render(s.Fun) == "NewNodeRunner" && len(s.Args) == 5 && render(s.Args[4]) == "runnerOpts" &&
				s.Ellipsis.IsValid() {
				built = true
			}
		}

		return true
	})

	calls := 0

	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && render(c.Fun) == "node.WithUnlockedCustody" {
			calls++
		}

		return true
	})

	if gated != 1 || calls != 1 {
		t.Errorf("(*Node).Run appends node.WithUnlockedCustody under cfg.Node.AllowUnlockedDeployment %d times, "+
			"and node.go calls it %d times; want exactly one, gated", gated, calls)
	}

	if !built {
		t.Error("(*Node).Run does not build its runner with runnerOpts, so the option reaches nothing")
	}
}
