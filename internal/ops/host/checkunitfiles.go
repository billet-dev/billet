package host

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// unitFileDirs are where systemd loads billet's units from, the administrator's first.
var unitFileDirs = []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system",
	"/lib/systemd/system"}

// adminUnitDir is the directory a rollback from before #2011 wrote a masked unit into as a
// file any account could write.
const adminUnitDir = "/etc/systemd/system"

// errWritableUnit is billet check's failure for a unit file any local account can write.
var errWritableUnit = errors.New("a billet unit file is writable by every account")

// unitFileFinding is one billet unit file, or a drop-in of one, that every account can
// write: the name systemd reads, and the file it resolves to when that name is a link.
type unitFileFinding struct {
	name, file string
	mode       fs.FileMode
	rootOwned  bool
	admin      bool
}

// checkUnitFiles reports every billet unit file, and every drop-in beside one, that any
// local account can write (#2023), and fails on one that is root's and under
// /etc/systemd/system: what a rollback from before #2011 left of a masked unit, an empty
// file at 0666 systemd loads at the next daemon-reload. A unit masked by a link to
// /dev/null is a device, never a finding. A directory or a file it could not read is said
// as could-not-tell, never as nothing found.
func checkUnitFiles(out io.Writer, dirs []string, admin string) error {
	findings, unread := writableUnitFiles(dirs, admin)

	return reportUnitFindings(out, findings, unread)
}

// reportUnitFindings says each finding and each path that could not be read, and fails on
// a finding that is root's and in the administrator's directory.
func reportUnitFindings(out io.Writer, findings []unitFileFinding, unread []string) error {
	for _, u := range unread {
		fmt.Fprintf(out, "units    WARN could not read %s, so whether a billet unit there is writable by every "+
			"account cannot be told\n", u)
	}

	var failed []string

	for _, f := range findings {
		where := f.name
		if f.file != f.name {
			where = fmt.Sprintf("%s (a link to %s)", f.name, f.file)
		}

		fatal := f.rootOwned && f.admin

		level := "WARN"
		if fatal {
			level = "FAIL"

			failed = append(failed, f.name)
		}

		fmt.Fprintf(out, "units    %s %s is %s, writable by every account, and systemd loads it: if it was a "+
			"mask, remove it and run `systemctl mask` again; otherwise `chmod o-w %s`\n",
			level, where, f.mode.Perm(), f.file)
	}

	if len(failed) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %s", errWritableUnit, strings.Join(failed, ", "))
}

// writableUnitFiles finds the billet unit files and drop-ins in dirs that every account
// can write, and the paths it could not read; adminDir is the administrator's directory.
func writableUnitFiles(dirs []string, adminDir string) ([]unitFileFinding, []string) {
	var (
		findings []unitFileFinding
		unread   []string
	)

	consider := func(name string, admin bool) {
		f, found, err := writableUnitFile(name, admin)

		switch {
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s: %v", name, err))
		case found:
			findings = append(findings, f)
		}
	}

	for _, dir := range dirs {
		admin := dir == adminDir

		entries, err := os.ReadDir(dir)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s: %v", dir, err))

			continue
		}

		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "billet-") {
				continue
			}

			name := filepath.Join(dir, e.Name())

			if !e.IsDir() {
				consider(name, admin)

				continue
			}

			// A DROP-IN DIRECTORY (billet-node.service.d), whose files systemd reads too.
			if !strings.HasSuffix(e.Name(), ".d") {
				continue
			}

			dropins, err := os.ReadDir(name)
			if err != nil {
				unread = append(unread, fmt.Sprintf("%s: %v", name, err))

				continue
			}

			for _, d := range dropins {
				if !d.IsDir() && strings.HasSuffix(d.Name(), ".conf") {
					consider(filepath.Join(name, d.Name()), admin)
				}
			}
		}
	}

	sort.Slice(findings, func(i, j int) bool { return findings[i].name < findings[j].name })

	return findings, unread
}

// writableUnitFile is name's finding, found false when what systemd reads there is not a
// regular file every account can write: a link is judged by the file it resolves to, so
// a mask (a link to /dev/null, a device) is none, and a link that resolves to nothing is
// none either, since systemd loads nothing from it.
func writableUnitFile(name string, admin bool) (unitFileFinding, bool, error) {
	info, err := os.Stat(name)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return unitFileFinding{}, false, nil
	case err != nil:
		return unitFileFinding{}, false, err
	case !info.Mode().IsRegular() || info.Mode().Perm()&0o002 == 0:
		return unitFileFinding{}, false, nil
	}

	file := name
	if resolved, err := filepath.EvalSymlinks(name); err == nil {
		file = resolved
	}

	rootOwned := false
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		rootOwned = st.Uid == 0
	}

	return unitFileFinding{name: name, file: file, mode: info.Mode(), rootOwned: rootOwned, admin: admin}, true, nil
}
