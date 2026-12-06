package version

import (
	"strings"

	"golang.org/x/mod/module"
)

// Identifies reports whether v names one build: a release tag, or the pseudo-version Go
// records for a build of one commit from a clean checkout. "(devel)", "(unknown)", a
// build from a modified tree (Go adds "+dirty") and anything else name no one build, so
// two binaries reporting one of them may be any two builds (#1558).
func Identifies(v string) bool {
	if IsRelease(v) {
		return true
	}

	return module.IsPseudoVersion(v) && !strings.Contains(v, "+")
}
