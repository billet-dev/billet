package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/workspacectl"
)

// EVERY ACCEPTED REGISTRATION WAKES THE WORKSPACE CONTROLLER (#2279), held structurally on the code
// as compiled, never its comments: the control plane makes one kick, gives its node plane a
// WithRegistered that wakes it, and gives the workspace controller's constructor that same kick
// (which TestTheWorkspaceControllerTakesItsKick holds it to take), so a host's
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
			case "newWorkspaceController":
				for _, arg := range n.Args {
					if types.ExprString(arg) == "cp.workspacesKick" {
						given = true
					}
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

// THE WORKSPACE CONTROLLER newWorkspaceController BUILDS TAKES THE KICK IT IS GIVEN (#2279): a wake
// asked of it is taken by the controller's loop, though its steering names a kick of its own.
func TestTheWorkspaceControllerTakesItsKick(t *testing.T) {
	t.Parallel()

	kick := workspacectl.NewKick()

	ctl, err := newWorkspaceController(workspacesConfig(""), bareAllocator(t), nil, ctlDeployment, kick,
		[]workspacectl.Option{workspacectl.WithInterval(time.Hour, time.Hour), workspacectl.WithKick(workspacectl.NewKick())})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})

	go func() {
		defer close(ran)
		ctl.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-ran
	})

	kick.Wake()

	for deadline := time.Now().Add(10 * time.Second); kick.PendingForTest(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the controller never took its kick")
		}
	}
}
