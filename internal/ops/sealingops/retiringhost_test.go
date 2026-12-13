package sealingops

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/retirement"
)

// A KEY FILE IS REFUSED ON A HOST WHOSE RETIREMENT HAS WRITTEN ITS INTENT (#1598), from
// the status the retirement publishes: absent makes the key; any phase from intent to done
// refuses, naming it; a status that cannot be read refuses as could-not-tell. NOT
// PARALLEL: retirement.Root is the package's.
func TestAKeyFileIsRefusedOnARetiringHost(t *testing.T) {
	old, oldHere := retirement.Root, retirementHere
	retirement.Root, retirementHere = t.TempDir(), func() bool { return true }

	t.Cleanup(func() { retirement.Root, retirementHere = old, oldHere })

	if err := refuseOnRetiringHost(); err != nil {
		t.Fatalf("a host with no retirement refused: %v", err)
	}

	for _, phase := range []retirement.Phase{retirement.PhaseIntent, retirement.PhaseStopped, retirement.PhaseDone} {
		if err := retirement.WriteStatus(phase, retirement.VariantServerOnly, time.Now()); err != nil {
			t.Fatal(err)
		}

		err := refuseOnRetiringHost()
		if !errors.Is(err, errRetiringHost) || !strings.Contains(err.Error(), string(phase)) {
			t.Fatalf("at %s: %v, want a refusal naming the phase", phase, err)
		}
	}

	f, err := os.OpenFile(retirement.StatusPath(), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.WriteString("not a status\n"); err != nil {
		t.Fatal(err)
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	err = refuseOnRetiringHost()
	if err == nil || errors.Is(err, errRetiringHost) || !strings.Contains(err.Error(), "could not be told") {
		t.Fatalf("a malformed status answered %v, want could-not-tell", err)
	}
}

// BOTH KEY-FILE PATHS REFUSE FIRST (#1598), before the claim is asked or a key file made,
// and whatever --not-the-controller says: a structural test, since the status is the host's.
func TestBothKeyFilePathsAskWhetherTheHostIsRetiringFirst(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "sealing.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"initKeyFile", "rotateKeyFile"} {
		var fn *ast.FuncDecl

		for _, d := range file.Decls {
			if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == name {
				fn = f
			}
		}

		if fn == nil {
			t.Fatalf("%s is gone; this gate is watching a name that moved", name)

			return
		}

		first, ok := fn.Body.List[0].(*ast.IfStmt)
		if !ok {
			t.Fatalf("%s does not begin with the retiring host's refusal", name)
		}

		call, ok := first.Init.(*ast.AssignStmt).Rhs[0].(*ast.CallExpr)
		if id, isIdent := call.Fun.(*ast.Ident); !ok || !isIdent || id.Name != "refuseOnRetiringHost" {
			t.Fatalf("%s does not begin with refuseOnRetiringHost", name)
		}

		if _, returns := first.Body.List[0].(*ast.ReturnStmt); !returns || len(first.Body.List) != 1 {
			t.Fatalf("%s does not return at refuseOnRetiringHost's refusal", name)
		}
	}
}
