package deploy

import (
	"errors"
	"io/fs"
	"os"
	"strings"
)

// GuestDisksRuleSearch is where the guest-disks rule may be installed, in the order udev
// reads one file name: /etc's overrides /run's, which overrides the package's in /usr/lib.
var GuestDisksRuleSearch = []string{
	GuestDisksRulesRolePath,
	"/run/udev/rules.d/59-billet-guest-disks.rules",
	GuestDisksRulesPath,
}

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

// GuestDisksRuleInstalled judges the guest-disks rule the host's udev reads, the first of
// paths that exists, against the one this billet ships: the file it read (empty when none
// exists) and each shipped line it lacks whole, by its first clause. A rule masked by a
// link to /dev/null lacks every line. A file that could not be read is an error, never a
// rule that holds or one that lacks (#1719).
func GuestDisksRuleInstalled(paths []string) (string, []string, error) {
	shipped := GuestDisksRuleLines(GuestDisksRules)

	var missing []string

	for _, path := range paths {
		body, err := os.ReadFile(path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return path, nil, err
		}

		have := map[string]bool{}
		for _, line := range GuestDisksRuleLines(string(body)) {
			have[line] = true
		}

		for _, line := range shipped {
			if !have[line] {
				lead, _, _ := strings.Cut(line, ",")
				missing = append(missing, lead)
			}
		}

		return path, missing, nil
	}

	for _, line := range shipped {
		lead, _, _ := strings.Cut(line, ",")
		missing = append(missing, lead)
	}

	return "", missing, nil
}
