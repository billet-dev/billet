package scripts_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// inventoryExempt is each test file that walks a directory and joins a path from above its own
// package, and still holds nothing across the tree, so verify need not run it for another
// package's change: the reason is the file's own.
var inventoryExempt = map[string]string{
	// It walks the archive it wrote; the path above its package is one unit file it reads.
	"internal/ops/host/localbackup_sealing_test.go": "walks its own archive and reads one unit file",
	// It walks one directory of examples under docs/, which no Go change edits.
	"internal/ops/fleetops/jobsite_test.go": "walks the jobs site's example under docs/",
}

var (
	// A walk, and a path joined from above the package: together the shape of a test that reads
	// the tree beyond its own directory.
	walkCall  = regexp.MustCompile(`filepath\.Walk(Dir)?\(`)
	aboveJoin = regexp.MustCompile(`filepath\.Join\("\.\.", "\.\."`)
	// verify-changed.sh's inventory runs, `inventory <dir> -run '^(A|B)$' ./<dir>`.
	inventoryRun = regexp.MustCompile(`(?m)^\s*inventory ([A-Za-z0-9_/.-]+) -run '\^\([A-Za-z0-9_|]+\)\$' \./([A-Za-z0-9_/.-]+)$`)
)

// EVERY TEST THAT READS THE TREE FROM ABOVE ITS PACKAGE IS RUN FOR ANY GO CHANGE (#2355): a test
// that holds what it finds in every package's source fails on a change to some other package,
// which verify's selection never tests it for, as #2352 broke main on internal/ops/host's
// inventory of the backup block's readers. So each test file outside scripts/ that walks a
// directory and joins a path from above its own package is either run by name in its package by
// verify-changed.sh's inventories, or exempted above with its reason; and every inventory names a
// package that holds such a file, run in that very package.
func TestEveryInventoryOfTheTreeIsRunForAnyGoChange(t *testing.T) {
	t.Parallel()

	root := ".."
	script := readFile(t, "verify-changed.sh")

	runs := map[string]bool{}

	for _, m := range inventoryRun.FindAllStringSubmatch(script, -1) {
		if m[1] != m[2] {
			t.Errorf("verify-changed.sh's inventory for %s runs ./%s; want the package it is skipped for", m[1], m[2])
		}

		runs[m[1]] = true
	}

	// EVERY inventory LINE IS ONE THIS READS: another shape would be passed over unread.
	if lines := strings.Count(script, "\n\tinventory "); lines != len(runs) {
		t.Errorf("verify-changed.sh gives %d inventory lines and %d read as `inventory <dir> -run '^(A)$' ./<dir>`",
			lines, len(runs))
	}

	var found []string

	for _, top := range []string{"cmd", "internal", "ee"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
				return nil
			}

			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}

			if !walkCall.Match(body) || !aboveJoin.Match(body) {
				return nil
			}

			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}

			found = append(found, filepath.ToSlash(rel))

			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}

	covered := map[string]bool{}

	for _, file := range found {
		dir := filepath.ToSlash(filepath.Dir(file))

		switch _, exempt := inventoryExempt[file]; {
		case exempt:
		case runs[dir]:
			covered[dir] = true
		default:
			t.Errorf("%s walks the tree from above its package, and verify-changed.sh runs no inventory in %s; "+
				"add `inventory %s -run '^(TestName)$' ./%s` beside the others, or exempt it here with its reason",
				file, dir, dir, dir)
		}
	}

	for dir := range runs {
		if !covered[dir] {
			t.Errorf("verify-changed.sh runs an inventory in %s, which holds no test file walking the tree", dir)
		}
	}

	for file := range inventoryExempt {
		if !slices.Contains(found, file) {
			t.Errorf("%s is exempted as an inventory, and is not a test file walking the tree", file)
		}
	}

	// THE WALK FINDS WHAT IT IS FOR: the inventory #2355 was found by.
	if !slices.Contains(found, "internal/ops/host/nodeconfigchange_test.go") || len(runs) < 5 {
		t.Fatalf("found %v and %d inventories; want internal/ops/host's of the backup block among five or more",
			found, len(runs))
	}
}
