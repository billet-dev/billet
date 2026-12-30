package nodeclient_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// THE CONTROL PLANE'S TEND RUNS WITH CUSTODY HELD IN THE DESTROYS' LINE, and releases it before its report; and every
// sweep takes it once its list is in, before anything is changed. A launch taken since may be taking custody of a
// report it lost, and a sweep that ran beside that would see its retirement of the lease overwritten. The behavioural
// tests can stage the interleaving but not prove the lock blocked, since a goroutine may pause between its hook and the
// lock; this holds the order in the source.
func TestTheQueuedTendAndEverySweepHoldCustodyAcrossWhatTheyChange(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "loop.go", nil, 0)
	if err != nil {
		t.Fatalf("parse loop.go: %v", err)
	}

	// THE LAST FUNCTION GIVEN TO each: the queued branch, and what a sweep calls once its list is in.
	queued := lastFuncGivenTo(file, "destroys", "after")
	listed := lastFuncGivenTo(file, "compute", "SweepWithin")

	if queued == nil || listed == nil {
		t.Fatalf("destroys.after's function found %v, compute.SweepWithin's %v", queued != nil, listed != nil)
	}

	var lock, execute, unlock, report token.Pos

	ast.Inspect(queued, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}

		switch {
		case isIdentCall(call, "changing"):
			lock = call.Pos()
		case isIdentCall(call, "executePolled") && lock.IsValid():
			execute = call.Pos()
		case isIdentCall(call, "release"):
			unlock = call.Pos()
		case isIdentCall(call, "reportOutcome"):
			report = call.Pos()
		}

		return true
	})

	if !lock.IsValid() || lock >= execute || execute >= unlock || unlock >= report {
		t.Errorf("the queued tend runs out of order: changing at %s, executePolled at %s, release at %s, "+
			"reportOutcome at %s; want them in that order", fset.Position(lock), fset.Position(execute),
			fset.Position(unlock), fset.Position(report))
	}

	if !contains(listed, func(call *ast.CallExpr) bool { return isIdentCall(call, "changing") }) {
		t.Error("a sweep whose list is in goes on without holding custody")
	}

	changing := funcNamed(file, "changing")
	if changing == nil {
		t.Fatal("loop.go names no changing")
	}

	for _, method := range []string{"Lock", "Unlock"} {
		if !contains(changing, func(call *ast.CallExpr) bool { return isCall(call, "custody", method) }) {
			t.Errorf("changing calls no custody.%s", method)
		}
	}
}

// lastFuncGivenTo is the body of the last function literal given to receiver.method as its last argument.
func lastFuncGivenTo(file *ast.File, receiver, method string) *ast.BlockStmt {
	var body *ast.BlockStmt

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !isCall(call, receiver, method) || len(call.Args) == 0 {
			return true
		}

		if lit, ok := call.Args[len(call.Args)-1].(*ast.FuncLit); ok {
			body = lit.Body
		}

		return true
	})

	return body
}

// funcNamed is the body of the function literal assigned to name.
func funcNamed(file *ast.File, name string) *ast.BlockStmt {
	var body *ast.BlockStmt

	ast.Inspect(file, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}

		id, named := assign.Lhs[0].(*ast.Ident)
		lit, isFunc := assign.Rhs[0].(*ast.FuncLit)

		if named && isFunc && id.Name == name {
			body = lit.Body
		}

		return true
	})

	return body
}

func contains(in ast.Node, want func(*ast.CallExpr) bool) bool {
	found := false

	ast.Inspect(in, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && want(call) {
			found = true
		}

		return !found
	})

	return found
}

func isCall(call *ast.CallExpr, receiver, method string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}
	id, ok := sel.X.(*ast.Ident)

	return ok && id.Name == receiver
}

func isIdentCall(call *ast.CallExpr, name string) bool {
	id, ok := call.Fun.(*ast.Ident)

	return ok && id.Name == name
}
