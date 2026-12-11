package app

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// A STANDBY RECORDS ITSELF BEFORE IT WAITS, AND ITS CLAIM ONCE PROMOTED: becomeController's
// standby branch, which needs a PostgreSQL ledger to drive, calls recordClaim before
// AwaitController and again after it, and its claiming branch once, after ClaimController.
func TestAStandbyRecordsItselfBeforeItWaits(t *testing.T) {
	t.Parallel()
	f, err := parser.ParseFile(token.NewFileSet(), "controlplane.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	ast.Inspect(f, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "becomeController" {
			return true
		}
		ast.Inspect(fn.Body, func(m ast.Node) bool {
			call, ok := m.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				if fun.Name == "recordClaim" {
					order = append(order, "record")
				}
			case *ast.SelectorExpr:
				if fun.Sel.Name == "ClaimController" || fun.Sel.Name == "AwaitController" {
					order = append(order, fun.Sel.Name)
				}
			}

			return true
		})

		return false
	})
	want := []string{"ClaimController", "record", "record", "AwaitController", "record"}
	if !slices.Equal(order, want) {
		t.Fatalf("becomeController calls %v, want %v", order, want)
	}
}

// A CONTROLLER RECORDS ITS CLAIM ONCE IT HOLDS IT, with its deployment and the claim's
// epoch, where the sealing key commands look (#1530); a record it cannot write stops
// nothing, since those commands then only cannot tell.
func TestAControllerRecordsItsClaimOnceItHoldsIt(t *testing.T) {
	t.Parallel()
	for _, fails := range []bool{false, true} {
		identity := ledgertest.Dir(t)
		cfg := &config.Config{Server: &config.ServerConfig{
			Listen: "127.0.0.1:0", IdentityDir: identity, MaxVCPU: 8, MaxMemory: 16 * config.GiB,
		}}
		type recorded struct {
			deployment string
			epoch      int64
		}
		var calls []recorded
		host := Host{
			ServerAccess: noIdentityAccess, AuthorityLock: noIdentityAccess,
			Ready: func() error { return nil }, Status: func(string) error { return nil }, Out: io.Discard,
			ClaimRecord: func(deployment string, epoch int64) error {
				calls = append(calls, recorded{deployment, epoch})
				if fails {
					return errors.New("the runtime directory is read-only")
				}

				return nil
			},
		}
		cp, err := OpenControlPlane(t.Context(), cfg, host, nil, ControlPlaneOptions{})
		if err != nil {
			t.Fatalf("OpenControlPlane: %v", err)
		}
		if len(calls) != 0 {
			t.Fatalf("the claim was recorded before it was taken: %+v", calls)
		}
		ctl, err := cp.BecomeController(t.Context(), func() {})
		if err != nil {
			_ = cp.Close()
			t.Fatalf("BecomeController with a record that fails %v: %v", fails, err)
		}
		if len(calls) != 1 || calls[0].deployment != cp.deployment || calls[0].epoch != ctl.claim.Epoch ||
			ctl.claim.Epoch <= 0 {
			t.Errorf("recorded %+v for deployment %s at epoch %d", calls, cp.deployment, ctl.claim.Epoch)
		}
		ctl.Close()
		_ = cp.Close()
	}
}
