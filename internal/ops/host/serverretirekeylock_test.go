package host

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE REQUEST HOLDS THE GLOBAL LOCK FROM ITS KEY JUDGEMENT THROUGH ITS INTENT (#1598): a
// key command refuses on a retiring host from the status the intent publishes, and holds
// the same global lock for its whole run, so a key made on this host either exists before
// the request judges its key files or meets the status. That rests on this span, held here:
// retireRequestUnder's identity access (whose exclusion is the global lock,
// openRetireIdentity) runs one callback that calls judgeRetireRequest, which calls
// judgeSealingKeys, and then applyRetireIntent, which publishes the intent's status. A
// structural test, since the lock's holders are processes.
func TestTheRequestHoldsTheGlobalLockFromItsKeyJudgementThroughItsIntent(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "serverretirerequest.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	funcs := map[string]*ast.FuncDecl{}

	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok {
			funcs[f.Name.Name] = f
		}
	}

	calls := func(n ast.Node, name string) bool {
		found := false

		ast.Inspect(n, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				switch f := c.Fun.(type) {
				case *ast.Ident:
					found = found || f.Name == name
				case *ast.SelectorExpr:
					found = found || f.Sel.Name == name
				}
			}

			return true
		})

		return found
	}

	under := funcs["retireRequestUnder"]
	if under == nil {
		t.Fatal("retireRequestUnder is gone; this gate is watching a name that moved")

		return
	}

	held := false

	ast.Inspect(under.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		if id, ok := c.Fun.(*ast.Ident); !ok || id.Name != "access" {
			return true
		}

		for _, arg := range c.Args {
			lit, ok := arg.(*ast.FuncLit)
			if !ok {
				continue
			}

			// IN THAT ORDER, AND IN THE CALLBACK'S OWN BODY: not deferred, nor in a goroutine.
			var judged, applied token.Pos

			for _, stmt := range lit.Body.List {
				ast.Inspect(stmt, func(n ast.Node) bool {
					switch n.(type) {
					case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt:
						return false
					}

					if c, ok := n.(*ast.CallExpr); ok {
						if id, ok := c.Fun.(*ast.Ident); ok {
							switch id.Name {
							case "judgeRetireRequest":
								judged = c.Pos()
							case "applyRetireIntent":
								applied = c.Pos()
							}
						}
					}

					return true
				})
			}

			if judged.IsValid() && applied.IsValid() && judged < applied {
				held = true
			}
		}

		return true
	})

	if !held {
		t.Error("retireRequestUnder does not judge the request and apply its intent in one identity access")
	}

	if f := funcs["judgeRetireRequest"]; f == nil || !calls(f, "judgeSealingKeys") {
		t.Error("judgeRetireRequest does not judge the sealing keys")
	}

	apply := funcs["applyRetireIntent"]
	if apply == nil || !calls(apply, "WriteStatus") {
		t.Fatal("applyRetireIntent does not publish the intent's status")
	}

	intent := false

	ast.Inspect(apply, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "WriteStatus" && len(c.Args) > 0 {
				if p, ok := c.Args[0].(*ast.SelectorExpr); ok && p.Sel.Name == "PhaseIntent" {
					intent = true
				}
			}
		}

		return true
	})

	if !intent {
		t.Error("applyRetireIntent's status is not the intent's")
	}
}
