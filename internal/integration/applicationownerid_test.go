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
}

// AN APPLICATION OWNER'S ID IS READ WITH ITS TYPE, EVERYWHERE (#1031): a Local owner's id is 1 in its
// own space, so a function of the binary that reads an owner's id without reading its type could
// take a developer's Local owner for GitHub's account 1. Every production package that depends on
// alloc or api is type-checked against its dependencies' export data, so the type checker, not a
// reading of the syntax, says whose field each selector reads.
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
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}

				reads := map[string]bool{}

				ast.Inspect(fn.Body, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}

					s := info.Selections[sel]
					if s == nil || s.Kind() != types.FieldVal {
						return true
					}

					recv := s.Recv()
					if ptr, ok := recv.(*types.Pointer); ok {
						recv = ptr.Elem()
					}

					if named, ok := recv.(*types.Named); ok && named.Obj().Pkg() != nil {
						reads[named.Obj().Pkg().Path()+"."+named.Obj().Name()+"."+s.Obj().Name()] = true
					}

					return true
				})

				for _, f := range ownerIDFields {
					if !reads[f.typ+"."+f.id] {
						continue
					}

					read++

					if !reads[f.typ+"."+f.owner] {
						t.Errorf("%s reads %s.%s without its %s: %s", p.path+"."+fn.Name.Name, f.typ, f.id, f.owner,
							fset.Position(fn.Pos()))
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

// moduleRoot is the directory of billet's go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}

	return filepath.Dir(strings.TrimSpace(string(out)))
}
