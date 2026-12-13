package integration

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// ownerIDField is a field holding an application owner's id, beside the field holding its type,
// which every reader of the id reads too: a Local owner's id (alloc.LocalOwnerID) is in its own
// space, never GitHub's (#1031).
type ownerIDField struct {
	typ       string // the struct's package path and name
	id, owner string // the id's field, and the type's
}

var ownerIDFields = []ownerIDField{
	{"github.com/billet-dev/billet/internal/alloc.ApplicationOwner", "ID", "Type"},
	{"github.com/billet-dev/billet/internal/api.ApplicationOwner", "ID", "Type"},
	{"github.com/billet-dev/billet/internal/api.ApplicationView", "OwnerID", "OwnerType"},
	{"github.com/billet-dev/billet/internal/state/ledgerdb.Application", "OwnerID", "OwnerType"},
}

// AN APPLICATION OWNER'S ID IS READ WITH ITS TYPE, EVERYWHERE (#1031): a Local owner's id is 1 in its
// own space, so a function of the binary that reads an owner's id without reading its type could
// take a developer's Local owner for GitHub's account 1. Every production package that depends on
// alloc or api is type-checked against its dependencies' export data, so the type checker, not a
// reading of the syntax, says whose field each selector reads: by the field's own object, so a read
// through an embedding struct is the owner's too. Each top-level declaration is one unit, a
// function's body or a package variable's initializer. A tripwire: reading the type beside the id is
// what it holds, not what is done with it. It reads the files this platform builds.
func TestAnApplicationOwnersIDIsReadWithItsType(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks every package that depends on alloc")
	}

	root := moduleRoot(t)

	golist := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "go", append([]string{"list"}, args...)...)
		cmd.Dir = root

		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %v: %v", args, err)
		}

		return string(out)
	}

	const alloc, api = "github.com/billet-dev/billet/internal/alloc", "github.com/billet-dev/billet/internal/api"

	type pkg struct {
		path, dir string
		files     []string
	}

	var pkgs []pkg

	for line := range strings.Lines(golist("-f", "{{.ImportPath}}\t{{.Dir}}\t{{join .GoFiles \" \"}}\t{{join .Deps \" \"}}",
		"./...")) {
		f := strings.Split(strings.TrimRight(line, "\n"), "\t")
		if len(f) != 4 || f[2] == "" {
			continue
		}

		deps := strings.Fields(f[3])
		if f[0] != alloc && f[0] != api && !slices.Contains(deps, alloc) && !slices.Contains(deps, api) {
			continue
		}

		pkgs = append(pkgs, pkg{path: f[0], dir: f[1], files: strings.Fields(f[2])})
	}

	if len(pkgs) < 3 {
		t.Fatalf("found %d packages depending on alloc or api, which cannot be the binary", len(pkgs))
	}

	paths := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		paths = append(paths, p.path)
	}

	exports := map[string]string{}

	for line := range strings.Lines(golist(append([]string{"-export", "-deps", "-f", "{{.ImportPath}}\t{{.Export}}"},
		paths...)...)) {
		path, file, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && file != "" {
			exports[path] = file
		}
	}

	read := 0

	for _, p := range pkgs {
		fset := token.NewFileSet()

		var files []*ast.File

		for _, name := range p.files {
			file, err := parser.ParseFile(fset, filepath.Join(p.dir, name), nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}

			files = append(files, file)
		}

		info := &types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}}
		conf := types.Config{Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
			return os.Open(exports[path])
		})}

		if _, err := conf.Check(p.path, fset, files, info); err != nil {
			t.Fatalf("type-check %s: %v", p.path, err)
		}

		for _, file := range files {
			for _, decl := range file.Decls {
				reads := map[string]bool{}

				ast.Inspect(decl, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}

					s := info.Selections[sel]
					if s == nil || s.Kind() != types.FieldVal {
						return true
					}

					if field, ok := fieldOwner(s.Obj()); ok {
						reads[field] = true
					}

					return true
				})

				for _, f := range ownerIDFields {
					if !reads[f.typ+"."+f.id] {
						continue
					}

					read++

					if !reads[f.typ+"."+f.owner] {
						t.Errorf("a declaration of %s reads %s.%s without its %s: %s", p.path, f.typ, f.id, f.owner,
							fset.Position(decl.Pos()))
					}
				}
			}
		}
	}

	// THE READS ARE FOUND AT ALL, so a rule that saw none proves nothing.
	if read < 3 {
		t.Errorf("found %d functions reading an application owner's id, fewer than the binary has", read)
	}
}

// fieldOwner names field as its declaring struct's package path, type name and field name, found
// by the field's own position in the named types of its package's scope: a read through an
// embedding struct, or an alias, names the struct that declares the field.
func fieldOwner(obj types.Object) (string, bool) {
	field, ok := obj.(*types.Var)
	if !ok || !field.IsField() || field.Pkg() == nil {
		return "", false
	}

	// A FIELD OF AN INSTANTIATED GENERIC STRUCT is its declaration's.
	field = field.Origin()

	if named, ok := fieldOwners[field]; ok {
		return named, named != ""
	}

	named := declaringStruct(field)
	fieldOwners[field] = named

	return named, named != ""
}

// fieldOwners are the fields already named, so each package's scope is walked once a field.
var fieldOwners = map[*types.Var]string{}

// declaringStruct names field by the named struct of its package that declares it, or "".
func declaringStruct(field *types.Var) string {
	scope := field.Pkg().Scope()

	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}

		st, ok := types.Unalias(tn.Type()).Underlying().(*types.Struct)
		if !ok {
			continue
		}

		for i := range st.NumFields() {
			if st.Field(i) == field {
				return field.Pkg().Path() + "." + tn.Name() + "." + field.Name()
			}
		}
	}

	return ""
}

// moduleRoot is the directory of billet's go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Dir(strings.TrimSpace(string(out)))
}
