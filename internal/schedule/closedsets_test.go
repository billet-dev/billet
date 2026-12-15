package schedule

import (
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// constantsOf is every string constant this package declares, as the type checker evaluates it (a literal,
// a conversion, an expression or iota's, whatever its spelling): typed is by its named type, and untyped by
// its name for those of no named type.
func constantsOf(t *testing.T) (typed map[string][]string, untyped map[string]string) {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}

	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	pkg, err := conf.Check("schedule", fset, files, nil)
	if err != nil {
		t.Fatalf("type-check the package: %v", err)
	}

	typed, untyped = map[string][]string{}, map[string]string{}
	for _, name := range pkg.Scope().Names() {
		c, ok := pkg.Scope().Lookup(name).(*types.Const)
		if !ok || c.Val().Kind() != constant.String {
			continue
		}
		v := constant.StringVal(c.Val())
		if named, ok := c.Type().(*types.Named); ok {
			if !slices.Contains(typed[named.Obj().Name()], v) {
				typed[named.Obj().Name()] = append(typed[named.Obj().Name()], v)
			}

			continue
		}
		untyped[name] = v
	}

	return typed, untyped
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

	declared, untyped := constantsOf(t)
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

	// AND THE UNTYPED SETS, BY NAME: every untyped constant named Publish is a publish's detail, and what GitHub
	// said of a branch is its three words.
	var details []string
	for name, v := range untyped {
		if strings.HasPrefix(name, "Publish") {
			details = append(details, v)
		}
	}
	slices.Sort(details)
	if got := sorted(PublishDetails()); !slices.Equal(got, details) {
		t.Errorf("the publish details are %v; the untyped Publish constants are %v", got, details)
	}
	pushes := []string{untyped["Pushed"], untyped["NotPushed"], untyped["Unknown"]}
	slices.Sort(pushes)
	if got := sorted(BranchPushes()); !slices.Equal(got, pushes) {
		t.Errorf("what GitHub said of a branch is listed as %v; its constants are %v", got, pushes)
	}
}
