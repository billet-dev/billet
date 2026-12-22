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

// requirePostgresSchema IS THE ONE ROUTE TO A SERVER, AND REFUSES AN UNLISTED TEST BEFORE IT CAN SKIP (#2414), which
// is what makes requireListed's refusal complete: in this package's test files, external ones included, nothing else
// names the DSN's variable, the variable that lets a job without a server skip, or the DSN's constant except to word
// a failure, and nothing asks ledgertest for a PostgreSQL ledger.
func TestOneHelperHandsOutThePostgresServer(t *testing.T) {
	t.Parallel()

	const self = "TestOneHelperHandsOutThePostgresServer"

	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}

	var (
		helper *ast.FuncDecl
		// Outside any function: the constant's own declaration, once, and no alias of it.
		constants, literals int
	)

	for _, file := range files {
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}

		for _, decl := range parsed.Decls {
			within := file

			if fn, ok := decl.(*ast.FuncDecl); ok {
				within = fn.Name.Name

				if within == "requirePostgresSchema" {
					helper = fn
				}
			}

			if within == self {
				continue
			}

			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BasicLit:
					switch {
					case n.Kind != token.STRING || !strings.Contains(n.Value, "BILLET_TEST_POSTGRES"):
					case within == "postgresbackend_test.go" && n.Value == `"BILLET_TEST_POSTGRES_DSN"`:
						literals++
					case within != "requirePostgresSchema":
						t.Errorf("%s names %s, past requirePostgresSchema", within, n.Value)
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "PostgresDSN" {
						t.Errorf("%s asks ledgertest for a PostgreSQL ledger, past requirePostgresSchema", within)
					}
				case *ast.Ident:
					// EVERY MENTION, an alias of it included; withSearchPath words a failure with it.
					switch {
					case n.Name != "postgresDSNEnv" || within == "requirePostgresSchema" || within == "withSearchPath":
					case within == "postgresbackend_test.go":
						constants++
					default:
						t.Errorf("%s names postgresDSNEnv, past requirePostgresSchema", within)
					}
				}

				return true
			})
		}
	}

	if constants != 1 || literals != 1 {
		t.Errorf("outside its functions postgresbackend_test.go names postgresDSNEnv %d times and its variable %d; want "+
			"the constant's declaration alone", constants, literals)
	}

	if helper == nil {
		t.Fatal("requirePostgresSchema is gone; it is the one helper that hands a test its PostgreSQL server")
	}

	// THE REFUSAL IS A STATEMENT OF THE HELPER'S OWN BODY, before the first that names the variable.
	for _, stmt := range helper.Body.List {
		if expr, ok := stmt.(*ast.ExprStmt); ok {
			if call, ok := expr.X.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "requireListed" {
					return
				}
			}
		}

		ast.Inspect(stmt, func(n ast.Node) bool {
			id, isIdent := n.(*ast.Ident)
			lit, isLiteral := n.(*ast.BasicLit)

			if isIdent && id.Name == "postgresDSNEnv" || isLiteral && strings.Contains(lit.Value, "BILLET_TEST_POSTGRES") {
				t.Fatal("requirePostgresSchema reads the environment before requireListed refuses an unlisted test")
			}

			return true
		})
	}

	t.Fatal("requirePostgresSchema never calls requireListed")
}
