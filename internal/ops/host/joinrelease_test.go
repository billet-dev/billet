package host

import (
	"slices"
	"strings"
	"testing"
)

// testJoinRelease is the release the join's fakes say this billet is.
const testJoinRelease = "v0.58.0"

// A POOL HOST JOINS ONLY ITS PLANE'S OWN RELEASE (#1558), refused before the authority is
// asked or the token used: a boot naming no release (an older plane's), another release, a
// version on either side naming no one build; and the flag is a pool host's alone.
func TestAPoolHostJoinsOnlyItsPlanesOwnRelease(t *testing.T) {
	onPlatform(t, "darwin", 501)
	pool := append(slices.Clone(joinArgs), "--pool-order", "p01")
	for _, c := range []struct {
		name, own string
		args      []string
		want      string
	}{
		{"no release named", testJoinRelease, pool, "names no release for its control plane"},
		{"a newer billet", "v0.59.0", append(slices.Clone(pool), "--plane-release", testJoinRelease),
			"this billet is v0.59.0 and its control plane runs v0.58.0"},
		{"an older billet", "v0.57.0", append(slices.Clone(pool), "--plane-release", testJoinRelease),
			"this billet is v0.57.0 and its control plane runs v0.58.0"},
		{"a devel billet", "(devel)", append(slices.Clone(pool), "--plane-release", testJoinRelease),
			`this billet says it is "(devel)"`},
		{"a dirty billet", "v0.0.0-20261205123456-abcdef123456+dirty",
			append(slices.Clone(pool), "--plane-release", "v0.0.0-20261205123456-abcdef123456+dirty"),
			"this billet says it is"},
		{"a devel plane", testJoinRelease, append(slices.Clone(pool), "--plane-release", "(devel)"),
			`the control plane says it runs "(devel)"`},
		{"a person's join", testJoinRelease, append(slices.Clone(joinArgs), "--plane-release", testJoinRelease),
			"--plane-release belongs to a pool host's join"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &joinFakes{generated: joinedNodeConfig}
			stageJoin(t, f)
			joinVersion = func() string { return c.own }
			err := Join(t.Context(), processEnv(), c.args)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("answered %v, want a refusal saying %q", err, c.want)
			}
			if len(f.trace) != 0 {
				t.Errorf("a refused join did %v", f.trace)
			}
		})
	}

	// THE SAME BUILD JOINS, a commit's pseudo-version as a release does.
	const commit = "v0.0.0-20261205123456-abcdef123456"
	f := &joinFakes{generated: joinedNodeConfig}
	stageJoin(t, f)
	joinVersion = func() string { return commit }
	if err := Join(t.Context(), processEnv(), append(slices.Clone(pool), "--plane-release", commit)); err != nil {
		t.Fatalf("the plane's own build: %v", err)
	}
	if !slices.Contains(f.trace, "enroll mac-1 https://cp.example:7717 SHA256:abc tok-1 pool-order=p01") {
		t.Fatalf("the plane's own build did %v, want its enrollment", f.trace)
	}
}
