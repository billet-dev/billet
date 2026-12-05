package app

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"testing"
)

// THE EDGE WRITES ITS KEYS' USES LAST, ONCE IT SERVES NOTHING MORE (#1029): the loop that
// serves it calls srv.FinishKeyUses(loop) as its last statement, after it has waited for
// its stop to drain the requests and close the streams (<-stopped), so what those counted
// is in the last write. Read from the source, since a stack's last write is made as it
// stops, after anything a test of the assembled edge can read.
func TestTheEdgeWritesItsKeysUsesLastOnceItServesNothing(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "edge.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	render := func(n ast.Node) string {
		var b bytes.Buffer
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}

		return b.String()
	}

	loops, last := 0, false

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || render(call.Fun) != "background" || len(call.Args) != 2 || render(call.Args[0]) != `"edge"` {
			return true
		}

		lit, ok := call.Args[1].(*ast.FuncLit)
		if !ok {
			return true
		}

		loops++

		body := lit.Body.List
		if n := len(body); n >= 2 && render(body[n-2]) == "<-stopped" &&
			render(body[n-1]) == "srv.FinishKeyUses(loop)" {
			last = true
		}

		return true
	})

	if loops != 1 || !last {
		t.Fatalf("edge.go has %d loops serving the edge; want one, ending <-stopped then srv.FinishKeyUses(loop) "+
			"(found %v)", loops, last)
	}
}
