package app

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
	"testing"
)

// A PROBE'S ROOT DISKS ARE RECORDED FOR ITS NODE'S DEPLOYMENT (#1518): NewProbeProvider builds the
// provider under the probe's own identity and hands the root-disk store the node's deployment, which
// its discards are recorded for and its node's purge runs as; recorded for the probe's identity, no
// purge would ever delete them.
func TestAProbesRootDisksAreRecordedForItsNodesDeployment(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()

	file, err := parser.ParseFile(fset, "node.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "NewProbeProvider" {
			continue
		}

		var body strings.Builder
		if err := printer.Fprint(&body, fset, fn.Body); err != nil {
			t.Fatal(err)
		}

		if want := "return NewProvider(cfg, owner, ceph.WithDeployment(deployment))"; !strings.Contains(body.String(), want) {
			t.Fatalf("NewProbeProvider is %s, want %s", body.String(), want)
		}

		return
	}

	t.Fatal("node.go declares no NewProbeProvider")
}
