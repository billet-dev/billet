package state

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// postgresTestList names the tests that need a PostgreSQL server, which scripts/ledger-postgres-tests.sh runs.
const postgresTestList = "testdata/postgres-tests.txt"

func postgresTests(t *testing.T) []string {
	t.Helper()

	body, err := os.ReadFile(filepath.FromSlash(postgresTestList))
	if err != nil {
		t.Fatalf("read the tests that need PostgreSQL: %v", err)
	}

	var names []string

	for line := range strings.Lines(string(body)) {
		if line = strings.TrimSuffix(line, "\n"); line != "" && !strings.HasPrefix(line, "#") {
			names = append(names, line)
		}
	}

	return names
}

// requireListed fails a test that needs PostgreSQL and is not in postgresTestList: the job with a server runs only
// what is listed, so an unlisted one would run nowhere.
func requireListed(t *testing.T) {
	t.Helper()

	name, _, _ := strings.Cut(t.Name(), "/")
	if !slices.Contains(postgresTests(t), name) {
		t.Fatalf("%s needs PostgreSQL and is not in %s, so no job would run it against one: add it there, in order",
			name, postgresTestList)
	}
}

// THE LIST IS SORTED, NAMES NOTHING TWICE, AND NAMES ONLY TESTS OF THIS PACKAGE (#2414): the script that runs it
// joins the names into one pattern and requires each to pass.
func TestTheListOfPostgresTestsNamesTests(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}

	declared := map[string]bool{}

	for _, file := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		for _, decl := range parsed.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") {
				declared[fn.Name.Name] = true
			}
		}
	}

	names := postgresTests(t)
	if len(names) == 0 {
		t.Fatalf("%s names no test", postgresTestList)
	}

	if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("%s is not sorted, or names a test twice", postgresTestList)
	}

	for _, name := range names {
		if !declared[name] {
			t.Errorf("%s names %s, which is no test of this package", postgresTestList, name)
		}
	}
}

// requirePostgresSchema IS THE ONE ROUTE TO A SERVER, which is what makes requireListed's refusal complete (#2414):
// in this package's test files, external ones included, nothing else names the DSN's variable or its constant to
// read it, and nothing asks ledgertest for a PostgreSQL ledger.
func TestOneHelperHandsOutThePostgresServer(t *testing.T) {
	t.Parallel()

	const variable = "BILLET_TEST_POSTGRES_DSN"

	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}

	var named, read []string

	for _, file := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		for _, decl := range parsed.Decls {
			within := file
			if fn, ok := decl.(*ast.FuncDecl); ok {
				within = fn.Name.Name
			}

			if within == "TestOneHelperHandsOutThePostgresServer" {
				continue
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BasicLit:
					if n.Kind == token.STRING && strings.Contains(n.Value, variable) {
						named = append(named, within)
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "PostgresDSN" {
						t.Errorf("%s asks ledgertest for a PostgreSQL ledger, past requirePostgresSchema", within)
					}
				case *ast.CallExpr:
					// A CALL HANDED THE CONSTANT, a report's formatting aside.
					fn, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || strings.HasSuffix(fn.Sel.Name, "f") {
						return true
					}

					for _, arg := range n.Args {
						if id, ok := arg.(*ast.Ident); ok && id.Name == "postgresDSNEnv" {
							read = append(read, within)
						}
					}
				}

				return true
			})
		}
	}

	if !slices.Equal(named, []string{"postgresbackend_test.go"}) {
		t.Errorf("%s is named by %v; want the constant's declaration in postgresbackend_test.go alone", variable, named)
	}

	if !slices.Equal(read, []string{"requirePostgresSchema"}) {
		t.Errorf("the PostgreSQL server's variable is read by %v; want requirePostgresSchema alone", read)
	}
}
