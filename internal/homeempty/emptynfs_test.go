package homeempty

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"testing"
)

// EMPTYNFS IS InNFS WITH Empty, AND NOTHING ELSE: a live test of a home's removal observes the walk by asking InNFS
// with Empty in EmptyNFS's place, once it has proved the node installed EmptyNFS, so that holds only while EmptyNFS's
// whole body is that one call, its arguments passed straight through.
func TestEmptyNFSIsInNFSWithEmpty(t *testing.T) {
	t.Parallel()

	f, err := parser.ParseFile(token.NewFileSet(), "mount_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var fn *ast.FuncDecl

	for _, d := range f.Decls {
		if decl, ok := d.(*ast.FuncDecl); ok && decl.Recv == nil && decl.Name.Name == "EmptyNFS" {
			fn = decl
		}
	}

	if fn == nil || fn.Body == nil || len(fn.Body.List) != 1 {
		t.Fatal("EmptyNFS is not one statement in mount_linux.go")
	}

	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		t.Fatal("EmptyNFS's one statement is not a return of one value")
	}

	call, ok := ret.Results[0].(*ast.CallExpr)
	if !ok {
		t.Fatal("EmptyNFS returns no call")
	}

	if name, ok := call.Fun.(*ast.Ident); !ok || name.Name != "InNFS" {
		t.Fatalf("EmptyNFS returns a call of %v, not InNFS", call.Fun)
	}

	var params []string

	for _, field := range fn.Type.Params.List {
		for _, n := range field.Names {
			params = append(params, n.Name)
		}
	}

	want := append(slices.Clone(params), "Empty")
	if len(call.Args) != len(want) {
		t.Fatalf("EmptyNFS passes InNFS %d arguments; want %d: %v", len(call.Args), len(want), want)
	}

	for i, arg := range call.Args {
		if id, ok := arg.(*ast.Ident); !ok || id.Name != want[i] {
			t.Errorf("EmptyNFS's argument %d to InNFS is %v; want %s, passed straight through", i, arg, want[i])
		}
	}
}
