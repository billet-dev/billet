package deploy

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
)

// guestDisksRuleDirs are the directories udev reads rules from, in the order one file name
// overrides another: /etc's over /run's over /usr/local/lib's over the package's in
// /usr/lib. Compiled into udevadm and systemd-udevd 255 (Ubuntu 24.04) and 259 (Ubuntu 26.04)
// alike, read from the binaries on 2026-12-08; /lib is a link to /usr/lib on both.
var guestDisksRuleDirs = []string{
	"/etc/udev/rules.d", "/run/udev/rules.d", "/usr/local/lib/udev/rules.d", "/usr/lib/udev/rules.d",
}

// GuestDisksRuleFile is one of the files that keep guests' disks from the host's udev
// (#1719): its name, the bytes this billet ships, and where udev may read it from.
type GuestDisksRuleFile struct {
	Name    string
	Shipped string
	Search  []string
}

// GuestDisksRuleFiles are the guest-disks rules this billet ships: the one at 59, after
// lvm2's 55-dm.rules names a device and before 60-persistent-storage probes it, and the one
// at 12, for a layout whose device-mapper rules probe before 59 (lvm2's own 13-dm-disk). A
// fresh value each call.
func GuestDisksRuleFiles() []GuestDisksRuleFile {
	file := func(installed, shipped string) GuestDisksRuleFile {
		name := path.Base(installed)
		search := make([]string, 0, len(guestDisksRuleDirs))
		for _, dir := range guestDisksRuleDirs {
			search = append(search, dir+"/"+name)
		}

		return GuestDisksRuleFile{Name: name, Shipped: shipped, Search: search}
	}

	return []GuestDisksRuleFile{
		file(GuestDisksRulesPath, GuestDisksRules),
		file(GuestDisksDMRulesPath, GuestDisksDMRules),
	}
}

// GuestDisksRuleSearch is where udev may read the 59 rule from, in its order: a fresh slice.
func GuestDisksRuleSearch() []string { return GuestDisksRuleFiles()[0].Search }

// GuestDisksRuleLines are the lines of a guest-disks rule that decide something: every one
// that is neither blank nor a comment, trimmed.
func GuestDisksRuleLines(rule string) []string {
	var out []string
	for line := range strings.Lines(rule) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}

	return out
}

// ruleLead is a rule line's first clause, which names it in a verdict.
func ruleLead(line string) string {
	lead, _, _ := strings.Cut(line, ",")

	return lead
}

// JudgeGuestDisksRule judges the rule udev reads for f: the first of f.Search that exists as
// a name (a dangling link shadows the rest, as udev's own listing does), whose deciding lines
// must be exactly the shipped ones, in their order, since a line added before another, or
// one moved past a GOTO or a LABEL, changes what the rule decides. It answers the file it
// read ("" when none exists) and each difference: a shipped line missing, a line it adds, or
// the shipped lines out of order. A name present whose bytes could not be read is an error,
// never a verdict (#1719).
func JudgeGuestDisksRule(f GuestDisksRuleFile) (string, []string, error) {
	shipped := GuestDisksRuleLines(f.Shipped)

	for _, candidate := range f.Search {
		if _, err := os.Lstat(candidate); err != nil {
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			}

			return candidate, nil, err
		}

		body, err := os.ReadFile(candidate)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ELOOP) {
			// A DANGLING LINK, A DIRECTORY OR A LINK LOOP, which udev's listing takes for the
			// file and its parse then skips: the rule is not in force, never could-not-tell.
			body, err = nil, nil
		}
		if err != nil {
			return candidate, nil, err
		}

		return candidate, ruleDifferences(shipped, GuestDisksRuleLines(string(body))), nil
	}

	var missing []string
	for _, line := range shipped {
		missing = append(missing, "missing "+ruleLead(line))
	}

	return "", missing, nil
}

func ruleDifferences(shipped, installed []string) []string {
	var out []string

	for _, line := range shipped {
		if !slices.Contains(installed, line) {
			out = append(out, "missing "+ruleLead(line))
		}
	}
	for _, line := range installed {
		if !slices.Contains(shipped, line) {
			out = append(out, "adds "+ruleLead(line))
		}
	}
	if len(out) == 0 && !slices.Equal(shipped, installed) {
		out = append(out, fmt.Sprintf("its %d lines out of the shipped order", len(installed)))
	}

	return out
}

// GuestDisksRemedy is what puts a guest-disks rule right where the file udev read is file: the role's copy in
// /etc a converge rewrites; one in /run or /usr/local/lib nothing of billet's writes, and
// overrides the package's until it is removed; the package's in /usr/lib the package or a
// converge (whose /etc copy overrides it).
func GuestDisksRemedy(file string) string {
	switch {
	case file == "":
		return "install this release's package or converge the host role, which a rollout alone does not do"
	case strings.Contains(file, "/etc/udev/rules.d/"):
		return "converge the host role, which rewrites it, or remove it so the package's applies; a rollout " +
			"alone does neither"
	case strings.Contains(file, "/usr/lib/udev/rules.d/") && !strings.Contains(file, "/usr/local/"):
		return "install this release's package or converge the host role, which a rollout alone does not do"
	default:
		return "remove it: nothing of billet's writes it, and it overrides the package's and the role's"
	}
}
