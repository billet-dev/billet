package schedule

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// EVERY REASON DECLARED IS IN THE CLOSED SET (#1424): read from the source, so a reason added without
// its place in closed.reasons, which MoveRun refuses as unknown, fails here.
func TestEveryReasonDeclaredIsKnown(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "run.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	declared := 0

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}

		for _, spec := range gen.Specs {
			v, ok := spec.(*ast.ValueSpec)
			if !ok || v.Type == nil || len(v.Values) != 1 {
				continue
			}

			if typ, ok := v.Type.(*ast.Ident); !ok || typ.Name != "Reason" {
				continue
			}

			lit, ok := v.Values[0].(*ast.BasicLit)
			if !ok {
				t.Fatalf("reason %s is not a literal", v.Names[0].Name)
			}

			word, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}

			declared++

			if !Reason(word).Known() {
				t.Errorf("reason %s (%q) is declared but not in the closed set", v.Names[0].Name, word)
			}
		}
	}

	if declared < 20 {
		t.Fatalf("read %d reasons from run.go, want every one declared there", declared)
	}
}
