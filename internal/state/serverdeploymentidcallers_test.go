package state

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne: a control plane's identity is
// read through ServerDeploymentID wherever its configuration is at hand, so a configured
// server.deployment_id (#2367) is adopted or refused by every command that founds the
// identity directory, never bypassed by one that mints. Any production call of
// DeploymentID on a configuration's server.identity_dir is refused here.
func TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne(t *testing.T) {
	root := filepath.Join("..", "..")
	seen := 0

	for _, top := range []string{"internal", "cmd", "ee"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			fset := token.NewFileSet()

			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}

				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}

				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "state" && sel.Sel.Name == "ServerDeploymentID" {
					seen++
				}

				arg, ok := call.Args[0].(*ast.SelectorExpr)
				if !ok || arg.Sel.Name != "IdentityDir" {
					return true
				}

				if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "state" && sel.Sel.Name == "DeploymentID" {
					t.Errorf("%s: state.DeploymentID on a configuration's identity_dir mints past "+
						"server.deployment_id; read it through state.ServerDeploymentID", fset.Position(call.Pos()))
				}

				return true
			})

			return nil
		})
		if err != nil && !strings.Contains(err.Error(), "no such file") {
			t.Fatalf("walk %s: %v", top, err)
		}
	}

	// THE WALK SAW THE CALLERS IT GUARDS, or it proves nothing.
	if seen < 8 {
		t.Fatalf("the walk found %d calls of state.ServerDeploymentID; want the control plane's own and the commands'", seen)
	}
}
