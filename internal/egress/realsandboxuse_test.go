package egress_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/realsandbox"
)

// EVERY REAL TEST OF THE EGRESS HOST RUNS IN A SANDBOX OF ITS OWN (#1299): it drops and
// rewrites the tables of the namespace it runs in and makes namespaces under the host's
// /run/netns, so it never runs in one a node's guests depend on, nor shares a name with
// another run. Read from the source, since the tests skip everywhere but a prepared host.
// RealSandbox is the internal tests' way in (realsandbox_test.go).
func TestEveryRealEgressTestRunsInASandbox(t *testing.T) {
	t.Parallel()

	missing, err := realsandbox.Unsandboxed(".", "TestReal", "RealSandbox")
	if err != nil {
		t.Fatal(err)
	}

	// THE ONE THAT RUNS BESIDE A NODE ON PURPOSE (#1300), and only for that finding: it proves the
	// exclusion in the namespace a production node owns, builds nothing unless that node holds it,
	// and takes it only as a probe, which changes nothing whatever it meets.
	const beside = "TestRealEgressExclusionRefusesBesideTheNode"

	missing = slices.DeleteFunc(missing, func(finding string) bool {
		return finding == beside+": reaches no realsandbox.Enter"
	})

	if len(missing) > 0 {
		t.Fatalf("these real tests could run beside a production node:\n%s", strings.Join(missing, "\n"))
	}

	// AND ITS HOST IS A PROBE FROM THE STATEMENT THAT BUILDS IT, the only thing that makes the
	// exemption safe: one NewHost, the very next statement setting its exclusion's probe true, and
	// nothing else in the function writing probe.
	if why := probedFromItsBuild("realexclusion_node_linux_test.go", beside); why != "" {
		t.Fatalf("%s: %s", beside, why)
	}
}

// probedFromItsBuild says what is wrong with fn in file's making its one host a probe, or nothing.
func probedFromItsBuild(file, fn string) string {
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		return err.Error()
	}

	var body *ast.BlockStmt

	for _, d := range parsed.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == fn && f.Body != nil {
			body = f.Body
		}
	}

	if body == nil {
		return "not found in " + file
	}

	builds, probes := 0, 0

	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if calls(n, "NewHost") {
				builds++
			}
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "probe" {
					probes++
				}
			}
		}

		return true
	})

	if builds != 1 || probes != 1 {
		return fmt.Sprintf("builds %d hosts and writes probe %d times, want one of each", builds, probes)
	}

	for i, stmt := range body.List {
		build, ok := stmt.(*ast.AssignStmt)
		if !ok || len(build.Lhs) != 1 || len(build.Rhs) != 1 {
			continue
		}

		if call, ok := build.Rhs[0].(*ast.CallExpr); !ok || !calls(call, "NewHost") {
			continue
		}

		host, ok := build.Lhs[0].(*ast.Ident)
		if !ok || i+1 >= len(body.List) {
			return "its host is not built into a name with a statement after it"
		}

		if probe, ok := body.List[i+1].(*ast.AssignStmt); ok && isProbeOn(probe, host.Name) {
			return ""
		}

		return "the statement after its NewHost does not set " + host.Name + ".owner.probe = true"
	}

	return "its NewHost is not a statement of the function's own body"
}

// calls says whether call calls the function named name.
func calls(call *ast.CallExpr, name string) bool {
	id, ok := call.Fun.(*ast.Ident)

	return ok && id.Name == name
}

// isProbeOn says whether a is exactly `<host>.owner.probe = true`.
func isProbeOn(a *ast.AssignStmt, host string) bool {
	if a.Tok != token.ASSIGN || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
		return false
	}

	probe, ok := a.Lhs[0].(*ast.SelectorExpr)
	if !ok || probe.Sel.Name != "probe" {
		return false
	}

	owner, ok := probe.X.(*ast.SelectorExpr)
	if !ok || owner.Sel.Name != "owner" {
		return false
	}

	h, ok := owner.X.(*ast.Ident)
	val, isIdent := a.Rhs[0].(*ast.Ident)

	return ok && h.Name == host && isIdent && val.Name == "true"
}
