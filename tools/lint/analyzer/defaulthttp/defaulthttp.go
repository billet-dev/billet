// Package defaulthttp reports a use of net/http's shared client or transport, in
// billet's own code anywhere and in a test whose binary also serves through
// net/http/httptest.
//
// WHAT THE RULE IS. Every httptest.Server's Close calls
// http.DefaultTransport.CloseIdleConnections (net/http/httptest/server.go,
// go1.26). A test that posts with http.DefaultClient, through
// http.DefaultTransport, with http.Get, Post, Head or PostForm, or with an
// http.Client that names no Transport of its own, takes its connections from that
// one shared pool, and loses a request it has just taken a pooled connection for
// whenever another test's server in the same binary ends:
// "net/http: HTTP/1.x transport connection broken: http: CloseIdleConnections
// called". Main's CI failed that way on 2026-12-07 (run 48118203892, #1762), and
// the rate grows with a package's parallelism and the runner's load (#1763). The
// fix is a client on a transport of its own, or the server's own Client(), and in
// billet's own code internal/httptransport's Shared.
//
// WHICH FILES. Every file that is not a test's, whatever its package imports: it runs in
// the test binary of its own package and of every package that imports it, and
// internal/awscreds' clients failed CI so while this rule read test files alone (#2590).
// And a package's test files, when the package (as its tests compile
// it) imports net/http/httptest anywhere in its imports, directly or through a
// helper such as internal/fakeactions: the hazard is the binary's, and a server
// a helper starts closes the shared transport as surely as one the test starts.
// An internal test file's binary also holds the external test package's files,
// which this pass does not see, so a package whose httptest import is only in its
// external tests reports its internal test files' uses only once they import it
// too; that is the one gap, and it is written here rather than closed with a
// cross-package fact for a rule this narrow.
//
// What it does not look at: generated files, the test files of a package whose test
// binary never serves through httptest, where nothing closes the shared transport
// behind a test's back, a client a library makes where billet hands it none, a client
// declared as a zero value (var c http.Client, or a struct's field), a comparison with the
// shared client or transport (a test asking which one something runs on), and
// http.DefaultTransport.(*http.Transport).Clone(), a transport of its own with the
// default's settings, which is the fix this asks for.
package defaulthttp

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"

	"github.com/billet-dev/billet/tools/lint/suppress"
)

const analyzerName = "defaulthttp"

// Analyzer is the defaulthttp analyzer.
var Analyzer = &analysis.Analyzer{
	Name: analyzerName,
	Doc:  "report a use of net/http's shared client or transport httptest closes",
	Run:  run,
}

// shared are net/http's package-level names that use the shared transport.
var shared = map[string]bool{
	"DefaultClient":    true,
	"DefaultTransport": true,
	"Get":              true,
	"Post":             true,
	"Head":             true,
	"PostForm":         true,
}

func run(pass *analysis.Pass) (any, error) {
	serves := servesThroughHTTPTest(pass.Pkg)

	for _, file := range pass.Files {
		name := pass.Fset.PositionFor(file.Pos(), false).Filename
		if ast.IsGenerated(file) || strings.HasSuffix(name, "_test.go") && !serves {
			continue
		}

		var ignores suppress.Lines

		if suppress.Present(file) {
			src, err := pass.ReadFile(name)
			if err != nil {
				return nil, err
			}

			ignores = suppress.Index(pass, file, src)
		}

		// THE PATH FROM THE FILE TO EACH NODE, so a use is judged by what holds it.
		var path []ast.Node

		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				path = path[:len(path)-1]

				return true
			}

			path = append(path, n)

			switch node := n.(type) {
			case *ast.SelectorExpr:
				if !shared[node.Sel.Name] || !isNetHTTP(pass, node.X) || usesNothing(path) ||
					ignores.Skip(pass, node.Pos(), analyzerName) {
					return true
				}

				pass.Reportf(node.Pos(), "http.%s uses net/http's shared transport, whose idle connections "+
					"every httptest.Server's Close drops, so a request that has just taken a pooled "+
					"connection fails when another test's server in the same binary ends (#1763). Use "+
					"internal/httptransport's Shared in billet's own code, and in a test a transport of "+
					"its own or the server's own Client(); `//billet:ignore %s // <why>` where neither "+
					"can be", node.Sel.Name, analyzerName)
			case *ast.CompositeLit, *ast.CallExpr:
				if !makesBareClient(pass, node) || ignores.Skip(pass, node.Pos(), analyzerName) {
					return true
				}

				pass.Reportf(node.Pos(), "an http.Client with no Transport uses net/http's shared "+
					"transport, whose idle connections every httptest.Server's Close drops, so a request "+
					"that has just taken a pooled connection fails when another test's server in the "+
					"same binary ends (#1763). Give it internal/httptransport's Shared in billet's own "+
					"code, and in a test a transport of its own or the server's own Client(); "+
					"`//billet:ignore %s // <why>` where neither can be", analyzerName)
			}

			return true
		})

		ignores.ReportUnused(pass, analyzerName)
	}

	return nil, nil
}

// usesNothing reports whether the name that ends path is held in a way that takes no
// connection from the shared pool: compared with == or != (a test asking whether
// something runs on the shared client), or cloned
// (http.DefaultTransport.(*http.Transport).Clone(), a transport of its own with the
// default's settings, which is the fix).
func usesNothing(path []ast.Node) bool {
	at := len(path) - 1

	if at >= 1 {
		if binary, ok := path[at-1].(*ast.BinaryExpr); ok && (binary.Op == token.EQL || binary.Op == token.NEQ) {
			return true
		}
	}

	if at < 3 {
		return false
	}

	assert, ok := path[at-1].(*ast.TypeAssertExpr)
	if !ok {
		return false
	}

	clone, ok := path[at-2].(*ast.SelectorExpr)
	if !ok || clone.X != assert || clone.Sel.Name != "Clone" {
		return false
	}

	call, ok := path[at-3].(*ast.CallExpr)

	return ok && call.Fun == clone
}

// servesThroughHTTPTest reports whether net/http/httptest is among the package's
// imports, at any depth.
func servesThroughHTTPTest(pkg *types.Package) bool {
	seen := map[*types.Package]bool{}

	var walk func(*types.Package) bool

	walk = func(p *types.Package) bool {
		if seen[p] {
			return false
		}

		seen[p] = true

		for _, imported := range p.Imports() {
			if imported.Path() == "net/http/httptest" || walk(imported) {
				return true
			}
		}

		return false
	}

	return walk(pkg)
}

// isNetHTTP reports whether an expression names the net/http package.
func isNetHTTP(pass *analysis.Pass, expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	if !ok {
		return false
	}

	name, ok := pass.TypesInfo.Uses[ident].(*types.PkgName)

	return ok && name.Imported().Path() == "net/http"
}

// makesBareClient reports whether a node makes an http.Client that names no Transport: a
// literal, or new(http.Client).
func makesBareClient(pass *analysis.Pass, n ast.Node) bool {
	switch node := n.(type) {
	case *ast.CompositeLit:
		return isHTTPClient(pass, node) && !namesTransport(pass, node)
	case *ast.CallExpr:
		fun, ok := ast.Unparen(node.Fun).(*ast.Ident)
		if !ok || len(node.Args) != 1 {
			return false
		}

		builtin, ok := pass.TypesInfo.Uses[fun].(*types.Builtin)

		return ok && builtin.Name() == "new" && pass.TypesInfo.Types[node.Args[0]].IsType() &&
			isHTTPClient(pass, node.Args[0])
	}

	return false
}

// isHTTPClient reports whether an expression's type is http.Client.
func isHTTPClient(pass *analysis.Pass, expr ast.Expr) bool {
	named, ok := types.Unalias(pass.TypesInfo.TypeOf(expr)).(*types.Named)
	if !ok {
		return false
	}

	obj := named.Obj()

	return obj.Pkg() != nil && obj.Pkg().Path() == "net/http" && obj.Name() == "Client"
}

// namesTransport reports whether an http.Client literal sets its Transport, to other than
// nil.
func namesTransport(pass *analysis.Pass, lit *ast.CompositeLit) bool {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			// AN UNKEYED LITERAL NAMES EVERY FIELD, Transport first.
			return true
		}

		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Transport" {
			return !pass.TypesInfo.Types[kv.Value].IsNil()
		}
	}

	return false
}
