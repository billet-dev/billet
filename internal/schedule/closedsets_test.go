package schedule

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// constantsOf is every string constant this package declares of each named type, by the type's name.
func constantsOf(t *testing.T) map[string][]string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string][]string{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Type == nil {
					continue
				}
				typ, ok := vs.Type.(*ast.Ident)
				if !ok {
					continue
				}
				for _, v := range vs.Values {
					if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						s, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatal(err)
						}
						out[typ.Name] = append(out[typ.Name], s)
					}
				}
			}
		}
	}

	return out
}

// sorted is a set's members as sorted strings.
func sorted[T ~string](set []T) []string {
	out := make([]string, 0, len(set))
	for _, v := range set {
		out = append(out, string(v))
	}
	slices.Sort(out)

	return out
}

// EVERY CLOSED SET'S LIST IS EVERY CONSTANT OF ITS TYPE (#2111): the API's words are held to these lists, so
// a constant one of them missed is a word the API's document would never name.
func TestEveryClosedSetsListIsEveryConstantOfItsType(t *testing.T) {
	t.Parallel()

	declared := constantsOf(t)
	for typ, list := range map[string][]string{
		"RunState": sorted(RunStates()), "Outcome": sorted(Outcomes()), "Reason": sorted(Reasons()),
		"EndPolicy": sorted(EndPolicies()), "PermissionMode": sorted(PermissionModes()), "Agent": sorted(Agents()),
		"Removal": sorted(Removals()), "Suspension": sorted(Suspensions()), "PRBy": sorted(PRBys()),
		"Publish": sorted(Publishes()), "Unit": sorted(Units()), "Position": sorted(Positions()),
		"DayKind": sorted(DayKinds()),
	} {
		want := slices.Sorted(slices.Values(declared[typ]))
		if !slices.Equal(list, want) {
			t.Errorf("the list of %s is %v; its constants are %v", typ, list, want)
		}
	}
}
