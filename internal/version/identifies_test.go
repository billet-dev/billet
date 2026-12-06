package version

import "testing"

// ONLY A RELEASE OR A CLEAN COMMIT'S PSEUDO-VERSION NAMES ONE BUILD (#1558): a pool host is
// held to its plane's version by equality, so a version two different builds can both
// report would hold it to nothing.
func TestOnlyAReleaseOrACleanCommitIdentifiesABuild(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		v    string
		want bool
	}{
		{"v0.58.0", true},
		{"v0.0.0-20261205123456-abcdef123456", true},
		{"v0.58.1-0.20261205123456-abcdef123456", true},
		{"v0.0.0-20261205123456-abcdef123456+dirty", false},
		{"v0.58.1-0.20261205123456-abcdef123456+dirty", false},
		// A REVISION THAT IS NOT A GIT COMMIT'S, OR A TIME NO CLOCK READ.
		{"v0.0.0-20261205123456-dirty", false},
		{"v0.0.0-20261205123456-a", false},
		{"v0.0.0-20261205123456-ABCDEF123456", false},
		{"v0.0.0-20261399123456-abcdef123456", false},
		{"0.58.0", false},
		{"(devel)", false},
		{"(unknown)", false},
		{"", false},
		{"v0.58.0-rc.1", false},
	} {
		if got := Identifies(c.v); got != c.want {
			t.Errorf("Identifies(%q) = %v, want %v", c.v, got, c.want)
		}
	}
}

// A MODIFIED TREE'S BUILD SAYS SO, even under a release's name a build stamped into it.
func TestAModifiedTreesBuildSaysSo(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		v     string
		dirty bool
		want  string
	}{
		{"v0.58.0", false, "v0.58.0"},
		{"v0.58.0", true, "v0.58.0+dirty"},
		{"v0.0.0-20261205123456-abcdef123456+dirty", true, "v0.0.0-20261205123456-abcdef123456+dirty"},
		// A PRERELEASE NAMED FOR DIRT IS NOT A DIRTY BUILD'S SUFFIX.
		{"v0.58.0-dirty.0.20261205123456-abcdef123456", true, "v0.58.0-dirty.0.20261205123456-abcdef123456+dirty"},
	} {
		if got := build(c.v, c.dirty); got != c.want || (c.dirty && Identifies(got)) {
			t.Errorf("build(%q, %v) = %q, want %q, naming no one build", c.v, c.dirty, got, c.want)
		}
	}
}
