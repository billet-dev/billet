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
