package scripts_test

import (
	"bufio"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// devicesFileOff is a use_devicesfile of 0 however it is spaced: what a --config, an
// lvm.conf or lvmlocal.conf line says to turn LVM's devices file off.
var devicesFileOff = regexp.MustCompile(`use_devicesfile\s*=\s*"?0`)

// devicesFileOffReadings are the lines that hold an LVM answer to "use_devicesfile=0" and run
// nothing with it, each by its file and its whole trimmed text.
var devicesFileOffReadings = map[string][]string{
	"internal/ops/host/lvmfilter.go": {
		`case strings.TrimSpace(files) == "use_devicesfile=0":`,
	},
	"ansible_collections/billet_dev/billet/roles/host/tasks/lvm-rbd-filter.yml": {
		`that: billet_lvm_operator_devicesfile.stdout | trim == 'use_devicesfile=0'`,
	},
}

// NO BILLET CODE RUNS LVM WITH ITS DEVICES FILE TURNED OFF (#1760). While use_devicesfile is 0,
// lvm2 2.03.31 renames the devices file its configuration names to <name>-unused.<date> at
// any command but lvmconfig (a plain pvs, an lvs --readonly, a listing lvmdevices), and from
// then on LVM reads every device, a volume group a guest wrote into a disk billet gives it
// included, with nothing saying so (measured 2026-12-09). A command that must see every
// device asks `--devicesfile ""`, which reads them all and leaves the file in place. So no
// role task, script, unit or Go source that runs anything says use_devicesfile=0, in a
// --config or a configuration it writes; a line that only compares lvmconfig's answer is
// listed above. Comments, Markdown and tests are not read.
func TestNoBilletCodeRunsLVMWithItsDevicesFileOff(t *testing.T) {
	t.Parallel()

	root := ".."
	seen := map[string]map[string]bool{}

	var offenders []string

	for _, top := range []string{"internal", "cmd", "deploy", "scripts", "actions", "tools", "ee",
		"ansible_collections/billet_dev/billet/roles", "ansible_collections/billet_dev/billet/playbooks"} {
		start := filepath.Join(root, top)
		if _, err := os.Stat(start); os.IsNotExist(err) {
			continue
		}

		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if d.IsDir() {
				name := d.Name()
				if name == "testdata" || name == "node_modules" || (path != start && strings.HasPrefix(name, ".")) {
					return filepath.SkipDir
				}

				return nil
			}

			name := d.Name()
			if strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".txt") {
				return nil
			}

			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)

			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()

			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

			for n := 1; scanner.Scan(); n++ {
				line := strings.TrimSpace(scanner.Text())
				if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") || !devicesFileOff.MatchString(line) {
					continue
				}

				if readingListed(rel, line) {
					if seen[rel] == nil {
						seen[rel] = map[string]bool{}
					}
					seen[rel][line] = true

					continue
				}

				offenders = append(offenders, rel+":"+itoa(n)+": "+line)
			}

			return scanner.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, offender := range offenders {
		t.Errorf("%s: runs LVM with use_devicesfile=0, which retires the devices file LVM's configuration "+
			"names; ask `--devicesfile \"\"` to read every device", offender)
	}

	// A LISTED READING THAT IS GONE is a stale exception another line could hide behind.
	for file, lines := range devicesFileOffReadings {
		for _, line := range lines {
			if !seen[file][line] {
				t.Errorf("%s no longer says %q; take it out of devicesFileOffReadings", file, line)
			}
		}
	}
}

func readingListed(file, line string) bool {
	for _, listed := range devicesFileOffReadings[file] {
		if line == listed {
			return true
		}
	}

	return false
}
