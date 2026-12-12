package ceph_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// THE STORE'S DOT-NAMED IMAGES ARE THE ONES THE REAL SANDBOX READS AS ITS OWN, EVERY ONE: each
// constant this package's source declares whose value begins with a dot names an image of the
// store's (a lock, or its claims' intents), and realsandbox reads exactly those as never a
// run's. Here, in the store's own package, a constant the store adds or renames fails the
// store's own tests, which a change to it always runs (#1664, where .cache-index was first left
// out; #1924, where .trash-claims was, and the check in realsandbox, which a store change does
// not select, failed main).
func TestTheStoresDotNamedImagesAreTheOnesTheSandboxReads(t *testing.T) {
	t.Parallel()

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("list the store's source: %d files, %v", len(files), err)
	}

	var declared []string

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}

		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}

			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}

				for _, value := range vs.Values {
					lit, ok := value.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}

					if v, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(v, ".") {
						declared = append(declared, v)
					}
				}
			}
		}
	}

	slices.Sort(declared)

	read := slices.Sorted(slices.Values(realsandbox.LockImages()))
	if !slices.Equal(read, declared) || !slices.Contains(declared, ceph.LockImageName) ||
		!slices.Contains(declared, ceph.GenerationLockName) {
		t.Fatalf("realsandbox reads the images %q as the store's, and the store declares %q", read, declared)
	}
}
