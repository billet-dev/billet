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
)

// unitFileDirs are where systemd loads billet's units and drop-ins from, the
// administrator's first: the persistent and runtime directories, set-property's control
// directories, and the vendor ones.
var unitFileDirs = []string{"/etc/systemd/system.control", "/run/systemd/system.control", "/etc/systemd/system",
	"/run/systemd/system", "/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"}

// adminUnitDir is the directory a rollback from before #2011 wrote a masked unit into as a
// file any account could write.
const adminUnitDir = "/etc/systemd/system"

// errWritableUnit is billet check's failure for a unit file any local account can write.
var errWritableUnit = errors.New("a billet unit file is writable by every account")

// unitFileFinding is one billet unit file, drop-in, or directory holding one, that every
// account can write: the name systemd reads, the file it is a link to when it is one, and
// the file it resolves to, by which a file reached twice is said once.
type unitFileFinding struct {
	name, file, resolved string
	mode                 fs.FileMode
	admin                bool
	dir                  bool
	empty                bool
}

// checkUnitFiles reports every billet unit file and drop-in, and every directory holding
// one, that any local account can write (#2023), and fails on one under
// /etc/systemd/system, whoever owns it and wherever a link there leads: what a rollback
// from before #2011 left of a masked unit is an empty file at 0666 systemd loads at the
// next daemon-reload, and one any account owns or reaches through a link is as open. A unit masked by a link to
// /dev/null is a device, never a finding. A directory or a file it could not read is said
// as could-not-tell, never as nothing found. In maintenance (an upgrade's probe, or a
// rollback's validation) nothing fails: their verdict is the candidate's, and a host
// carrying one would otherwise never finish an upgrade or a rollback.
func checkUnitFiles(out io.Writer, dirs []string, admin string, maintenance bool) error {
	findings, unread := writableUnitFiles(dirs, admin)

	return reportUnitFindings(out, findings, unread, maintenance)
}

// reportUnitFindings says each finding and each path that could not be read, and fails on
// a finding in the administrator's directory, outside maintenance.
func reportUnitFindings(out io.Writer, findings []unitFileFinding, unread []string, maintenance bool) error {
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

		level := "WARN"

		if f.admin {
			if maintenance {
				level = "FAIL (not fatal in maintenance)"
			} else {
				level = "FAIL"
				failed = append(failed, f.name)
			}
		}

		switch {
		case f.dir:
			fmt.Fprintf(out, "units    %s %s is a directory at %s, so every account can add a unit or drop-in "+
				"systemd loads: read what is in it, then `chmod o-w %s`\n", level, where, f.mode.Perm(), f.file)
		case f.empty && f.admin:
			fmt.Fprintf(out, "units    %s %s is an empty file at %s, writable by every account, which is what a "+
				"rollback from before #2011 left of a masked unit: remove it and run `systemctl mask` for it again\n",
				level, where, f.mode.Perm())
		default:
			fmt.Fprintf(out, "units    %s %s is %s, writable by every account, and systemd loads it: read it for "+
				"anything you did not write, then `chmod o-w %s`\n", level, where, f.mode.Perm(), f.file)
		}
	}

	if len(failed) == 0 {
		return nil
	}

	return fmt.Errorf("%w: %s", errWritableUnit, strings.Join(failed, ", "))
}

// writableUnitFiles finds the billet unit files, drop-ins and drop-in directories in dirs
// that every account can write, and each directory of dirs that holds a billet unit and
// that every account can write, with the paths it could not read; adminDir is the
// administrator's directory. A file reached twice (a vendor directory linked to another,
// as /lib is on a merged-usr host) is said once.
func writableUnitFiles(dirs []string, adminDir string) ([]unitFileFinding, []string) {
	var (
		findings []unitFileFinding
		unread   []string
		seen     = map[string]int{}
	)

	consider := func(name string, admin bool) {
		f, found, err := writableUnitFile(name, admin)

		switch {
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s: %v", name, err))
		case !found:
		case seen[f.resolved] > 0:
			// SAID ONCE, AND AS STRICTLY AS ITS STRICTEST NAME: one file reached through a
			// control directory and through /etc/systemd/system is the latter's.
			if admin {
				findings[seen[f.resolved]-1].admin = true
			}
		default:
			findings = append(findings, f)
			seen[f.resolved] = len(findings)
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

		holds := false

		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "billet-") {
				continue
			}

			holds = true
			name := filepath.Join(dir, e.Name())

			// WHAT SYSTEMD READS AT THE NAME, a link followed: a drop-in directory reached
			// through a link is a directory still.
			info, err := os.Stat(name)

			switch {
			case errors.Is(err, fs.ErrNotExist):
				continue
			case err != nil:
				unread = append(unread, fmt.Sprintf("%s: %v", name, err))

				continue
			case !info.IsDir():
				consider(name, admin)

				continue
			}

			// A BILLET DIRECTORY (billet-node.service.d, billet-x.target.wants): its own mode,
			// and a drop-in directory's files.
			consider(name, admin)

			if !strings.HasSuffix(e.Name(), ".d") {
				continue
			}

			dropins, err := os.ReadDir(name)
			if err != nil {
				unread = append(unread, fmt.Sprintf("%s: %v", name, err))

				continue
			}

			for _, d := range dropins {
				if strings.HasSuffix(d.Name(), ".conf") {
					consider(filepath.Join(name, d.Name()), admin)
				}
			}
		}

		// A DIRECTORY HOLDING A BILLET UNIT is judged too: every account could add one beside it.
		if holds {
			consider(dir, admin)
		}
	}

	sort.Slice(findings, func(i, j int) bool { return findings[i].name < findings[j].name })

	return findings, unread
}

// writableUnitFile is name's finding, found false when what systemd reads there is
// neither a regular file nor a directory every account can write: a link is judged by
// what it resolves to, so a mask (a link to /dev/null, a device) is none, and a link that
// resolves to nothing is none either, since systemd loads nothing from it. A sticky
// directory is a finding like any other: every account may still add a unit or a drop-in
// there, which systemd loads as root.
func writableUnitFile(name string, admin bool) (unitFileFinding, bool, error) {
	info, err := os.Stat(name)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return unitFileFinding{}, false, nil
	case err != nil:
		return unitFileFinding{}, false, err
	case info.Mode().Perm()&0o002 == 0:
		return unitFileFinding{}, false, nil
	case !info.Mode().IsRegular() && !info.IsDir():
		return unitFileFinding{}, false, nil
	}

	resolved := name
	if r, err := filepath.EvalSymlinks(name); err == nil {
		resolved = r
	}

	// LABELLED A LINK ONLY WHEN THE NAME IS ONE, never when a directory above it is.
	file := name
	if l, err := os.Lstat(name); err == nil && l.Mode()&fs.ModeSymlink != 0 {
		file = resolved
	}

	return unitFileFinding{
		name: name, file: file, resolved: resolved, mode: info.Mode(), admin: admin,
		dir: info.IsDir(), empty: info.Mode().IsRegular() && info.Size() == 0,
	}, true, nil
}
