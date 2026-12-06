package version

import (
	"strings"

	"golang.org/x/mod/module"
)

// Identifies reports whether v names one build: a release tag, or the pseudo-version Go
// records for a build of one git commit from a clean checkout (a time it can read and a
// twelve-digit lowercase revision). "(devel)", "(unknown)", a build from a modified tree
// (Go adds "+dirty") and anything else name no one build, so two binaries reporting one
// of them may be any two builds (#1558).
func Identifies(v string) bool {
	if IsRelease(v) {
		return true
	}
	if !module.IsPseudoVersion(v) || strings.Contains(v, "+") {
		return false
	}
	if _, err := module.PseudoVersionTime(v); err != nil {
		return false
	}
	rev, err := module.PseudoVersionRev(v)
	if err != nil || len(rev) != 12 {
		return false
	}

	return strings.Trim(rev, "0123456789abcdef") == ""
}

// Build is the version this binary names its own build by: Version, with "+dirty" added
// where the tree it was built from was modified and the version does not already say so,
// as a release tag stamped into a modified tree's build would not.
func Build() string {
	return build(Version(), Dirty())
}

func build(v string, dirty bool) string {
	if dirty && !strings.HasSuffix(v, "+dirty") {
		return v + "+dirty"
	}

	return v
}
