package host

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// BILLET CHECK SAYS WHETHER A SUSPENDED WORKSPACE'S SCRATCH CAN BE MADE HERE, AND WHAT IS MISSING
// WHEN IT CANNOT, without the provider's prefix (#514).
func TestBilletCheckSaysWhatAScratchLacks(t *testing.T) {
	t.Parallel()

	missing := scratchSummary(errors.New("firecracker: this host cannot make a suspension's encrypted scratch " +
		"without dmsetup"))
	if !strings.Contains(missing, "none here") || !strings.Contains(missing, "without dmsetup") ||
		strings.Contains(missing, "firecracker:") {
		t.Errorf("a host without dmsetup = %q", missing)
	}

	if ready := scratchSummary(nil); !strings.Contains(ready, "can be made here") {
		t.Errorf("a ready host = %q", ready)
	}

	// COULD-NOT-TELL IS NEVER "NONE", and every line the provider said is one clause of one line.
	untold := scratchSummary(errors.New("firecracker: whether this host can make a suspension's encrypted scratch " +
		"could not be told: the kernel's modules.dep could not be read"))
	if strings.Contains(untold, "none here") || !strings.Contains(untold, "could not tell") {
		t.Errorf("a host that could not be told = %q", untold)
	}

	both := scratchSummary(errors.Join(
		errors.New("firecracker: this host cannot make a suspension's encrypted scratch without dmsetup"),
		errors.New("firecracker: whether this host can make a suspension's encrypted scratch could not be told: x")))
	if strings.Contains(both, "\n") || strings.Contains(both, "firecracker:") || !strings.Contains(both, "none here") ||
		!strings.Contains(both, "without dmsetup") || !strings.Contains(both, "could not be told") {
		t.Errorf("a host missing one thing and unsure of another = %q", both)
	}
}

// THE FIRECRACKER CHECK SAYS ITS OWN PROVIDER'S READINESS (#514): checkFirecrackerHost prints
// scratchSummary of the provider's ScratchReady, its argument the call itself, never another
// error. A structural test, because the check needs a real Firecracker host to reach the line.
func TestTheFirecrackerCheckSaysItsProvidersScratch(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "preflight.go", nil, 0)
	if err != nil {
		t.Fatalf("parse preflight.go: %v", err)
	}

	var check *ast.FuncDecl

	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "checkFirecrackerHost" {
			check = fn
		}
	}

	if check == nil {
		t.Fatal("checkFirecrackerHost is gone from preflight.go; this guard is checking nothing")
	}

	said := false

	ast.Inspect(check, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}

		if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "scratchSummary" {
			return true
		}

		inner, ok := call.Args[0].(*ast.CallExpr)
		if !ok {
			return true
		}

		if sel, ok := inner.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ScratchReady" && len(inner.Args) == 0 {
			said = true
		}

		return true
	})

	if !said {
		t.Error("checkFirecrackerHost does not say scratchSummary of its provider's ScratchReady")
	}
}
