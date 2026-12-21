package host

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeending"
)

// BILLET CHECK NAMES A DROPPED KEPT CUSTODY SECRET (#2391): a count read from the node's own state directory is
// said with when the last was and what it means, none is said kept, and a read that failed (another user's
// file, an unusable one) is could-not-tell.
func TestTheCheckNamesADroppedCustodySecret(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{Node: &config.NodeConfig{StateDir: "/var/lib/billet"}}
	last := time.Date(2026, 12, 21, 3, 4, 5, 0, time.UTC)

	for _, tc := range []struct {
		name    string
		dropped nodeending.KeptDropped
		err     error
		want    string
	}{
		{name: "dropped", dropped: nodeending.KeptDropped{Count: 2, Last: last},
			want: "2 kept custody secret(s) have been dropped since the file began, past the most this host keeps, " +
				"the last at 2026-12-21T03:04:05Z"},
		{name: "none dropped", want: "every proved holder's custody secret is kept"},
		{name: "unreadable", err: errors.New("permission denied"), want: "cannot be told (run billet check as the " +
			"node's user): permission denied"},
	} {
		var out bytes.Buffer

		asked := ""

		checkCustodyKept(cli.Env{Stdout: &out}, cfg, func(dir string) (nodeending.KeptDropped, error) {
			asked = dir

			return tc.dropped, tc.err
		})

		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), tc.want)
		}

		if asked != "/var/lib/billet" {
			t.Errorf("%s: the check read %q, want the node's state directory", tc.name, asked)
		}
	}
}

// THE NODE CHECK SAYS THE CUSTODY LINE WITH THE REPORT EVERY PATH PRINTS (#2391), asserted on the source, since
// the check needs a configured node: a statement of printNodeReport's own closure, reading the host's file.
func TestTheNodeCheckSaysTheCustodyLine(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "check.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	const want = "checkCustodyKept(env, cfg, hostCustodyDropped)"

	inClosure, anywhere := 0, 0

	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && printed(t, fset, call) == want {
			anywhere++
		}

		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 {
			return true
		}

		if name, ok := assign.Lhs[0].(*ast.Ident); !ok || name.Name != "printNodeReport" {
			return true
		}

		lit, ok := assign.Rhs[0].(*ast.FuncLit)
		if !ok {
			t.Fatal("printNodeReport is no closure")
		}

		for _, stmt := range lit.Body.List {
			if expr, ok := stmt.(*ast.ExprStmt); ok && printed(t, fset, expr.X) == want {
				inClosure++
			}
		}

		return true
	})

	if inClosure != 1 || anywhere != 1 {
		t.Errorf("check.go calls %s %d times, %d of them as a statement of printNodeReport; want once, there", want,
			anywhere, inClosure)
	}
}
