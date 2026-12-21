package state

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// rawIdentityReads are the production functions outside this package that may name
// DeploymentID or PeekDeploymentID directly, each with why it is not a control plane's
// identity read as its configuration names it (#2367). Every other reads a control
// plane's identity through ServerDeploymentID, PeekServerDeploymentID or
// app.PeekConfiguredDeployment, which hold it to server.deployment_id.
var rawIdentityReads = map[string]string{
	"cmd/billet/acceptance.go:deriveAcceptance":                    "an acceptance run's own deployment, its config stripped of server.deployment_id",
	"cmd/billet/acceptance.go:requireAcceptanceWorkspace":          "an acceptance run's own workspace",
	"internal/app/devbrowsers.go:ServeDevBrowsers":                 "billet dev browsers' own deployment, built in code",
	"internal/app/idlestopbackup.go:takeInto":                      "compared with the controller's own identity, founded through ServerDeploymentID",
	"internal/app/node.go:PeekNodeDeploymentID":                    "the node's own state directory, on a host with no server section",
	"internal/app/node.go:claimIdentity":                           "the node's own state directory, its own deployment's whatever it adopted",
	"internal/deployarchive/plan.go:committedTarget":               "a restore's target, after checkConfigNamesThisDeployment",
	"internal/deployarchive/plan.go:planIdentity":                  "a restore's target, compared with the archive, after checkConfigNamesThisDeployment",
	"internal/ops/host/localbackup.go:mintLoopbackAuthority":       "compared with the identity the backup read through PeekServerDeploymentID",
	"internal/ops/host/nodethinpool.go:nodeThinPoolAbandon":        "the node's own state directory",
	"internal/ops/host/serverretire.go:retireAcknowledge":          "a retirement journal's archived copy",
	"internal/ops/host/serverretiredone.go:retireArchivedIdentity": "a retirement's archived copy",
	"internal/ops/images/images.go:verifyDeploymentID":             "the node's own state directory",
}

// TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne: a reference to DeploymentID
// or PeekDeploymentID in any production Go file of the repository outside this package, a
// call or a function value, through whatever name the file imports this package as, is
// one of rawIdentityReads, each of which holds exactly one, or a failure naming it; and
// an entry no reference holds any more is stale. So a new command reading a control
// plane's identity cannot bypass server.deployment_id without saying why here.
func TestEveryControlPlaneIdentityReadHonoursTheConfiguredOne(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]int{}
	files := 0

	{
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			// NOT A PACKAGE OF THE BINARY: a hidden directory (a worktree, the tools' caches),
			// fixtures, and the app's JavaScript dependencies.
			if d.IsDir() && path != root &&
				(strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}

			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			files++

			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			rel = filepath.ToSlash(rel)
			if filepath.Dir(rel) == "internal/state" {
				return nil
			}

			fset := token.NewFileSet()

			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", rel, err)
			}

			// EVERY NAME THE FILE IMPORTS THE PACKAGE BY, since a file may import it twice.
			names := map[string]bool{}

			for _, im := range file.Imports {
				p, err := strconv.Unquote(im.Path.Value)
				if err != nil {
					t.Fatalf("%s imports %s, which does not unquote: %v", rel, im.Path.Value, err)
				}

				if p != "github.com/billet-dev/billet/internal/state" {
					continue
				}

				name := "state"
				if im.Name != nil {
					name = im.Name.Name
				}

				// A DOT IMPORT WOULD HIDE EVERY REFERENCE, so it is refused outright.
				if name == "." {
					t.Errorf("%s dot-imports internal/state, which this inventory cannot read", rel)
				}

				if name != "_" && name != "." {
					names[name] = true
				}
			}

			if len(names) == 0 {
				return nil
			}

			ast.Inspect(file, func(n ast.Node) bool {
				fn, ok := n.(*ast.FuncDecl)
				if !ok {
					return true
				}

				ast.Inspect(fn, func(m ast.Node) bool {
					sel, ok := m.(*ast.SelectorExpr)
					if !ok {
						return true
					}

					if x, ok := sel.X.(*ast.Ident); ok && names[x.Name] &&
						(sel.Sel.Name == "DeploymentID" || sel.Sel.Name == "PeekDeploymentID") {
						found[rel+":"+fn.Name.Name]++
					}

					return true
				})

				return false
			})

			// A REFERENCE OUTSIDE ANY FUNCTION (a package-level value) is named by its file.
			for _, decl := range file.Decls {
				if gen, ok := decl.(*ast.GenDecl); ok {
					ast.Inspect(gen, func(m ast.Node) bool {
						if sel, ok := m.(*ast.SelectorExpr); ok {
							if x, ok := sel.X.(*ast.Ident); ok && names[x.Name] &&
								(sel.Sel.Name == "DeploymentID" || sel.Sel.Name == "PeekDeploymentID") {
								found[rel+":(package level)"]++
							}
						}

						return true
					})
				}
			}

			return nil
		})
		if err != nil {
			t.Fatalf("walk the repository: %v", err)
		}
	}

	// THE WALK SAW THE REPOSITORY, or the inventory proves nothing.
	if files < 1000 {
		t.Fatalf("the walk read %d production Go files; the repository holds far more", files)
	}

	var unlisted, stale []string

	for at, n := range found {
		_, ok := rawIdentityReads[at]

		switch {
		case !ok:
			unlisted = append(unlisted, at)
		case n != 1:
			t.Errorf("%s names state.DeploymentID or state.PeekDeploymentID %d times, and rawIdentityReads "+
				"allows it once: a second raw read inside an allowed function is no less a bypass", at, n)
		}
	}

	for at := range rawIdentityReads {
		if found[at] == 0 {
			stale = append(stale, at)
		}
	}

	sort.Strings(unlisted)
	sort.Strings(stale)

	for _, at := range unlisted {
		t.Errorf("%s names state.DeploymentID or state.PeekDeploymentID directly, which mints or reads past "+
			"server.deployment_id; read a control plane's identity through state.ServerDeploymentID, "+
			"state.PeekServerDeploymentID or app.PeekConfiguredDeployment, or list it in rawIdentityReads with why", at)
	}

	for _, at := range stale {
		t.Errorf("rawIdentityReads lists %s, which names neither any more; remove it", at)
	}
}
