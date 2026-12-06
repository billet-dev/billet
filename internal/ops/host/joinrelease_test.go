package host

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/joinconsole"
)

// testJoinRelease is the release the join's fakes say this billet is.
const testJoinRelease = "v0.58.0"

// poolJoinEnv is the process's environment as a pool's boot leaves it for the join: the
// plane's release exported, or none when release is empty.
func poolJoinEnv(release string) cli.Env {
	env := processEnv()
	env.Getenv = func(key string) string {
		if key == joinconsole.ReleaseEnv {
			return release
		}

		return ""
	}

	return env
}

// A POOL HOST JOINS ONLY ITS PLANE'S OWN RELEASE (#1558), refused before the authority is
// asked or the token used: a boot exporting no release (an older plane's), another
// release, a version on either side naming no one build. A person's join is held to
// nothing, whatever its environment holds.
func TestAPoolHostJoinsOnlyItsPlanesOwnRelease(t *testing.T) {
	onPlatform(t, "darwin", 501)
	pool := append(slices.Clone(joinArgs), "--pool-order", "p01")
	for _, c := range []struct {
		name, own, plane string
		want             string
	}{
		{"no release exported", testJoinRelease, "", "exports no BILLET_POOL_RELEASE"},
		{"a newer billet", "v0.59.0", testJoinRelease, "this billet is v0.59.0 and its control plane runs v0.58.0"},
		{"an older billet", "v0.57.0", testJoinRelease, "this billet is v0.57.0 and its control plane runs v0.58.0"},
		{"a devel billet", "(devel)", testJoinRelease, `this billet says it is "(devel)"`},
		{"a dirty billet", "v0.0.0-20261205123456-abcdef123456+dirty", "v0.0.0-20261205123456-abcdef123456+dirty",
			"this billet says it is"},
		{"a devel plane", testJoinRelease, "(devel)", `the control plane says it runs "(devel)"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &joinFakes{generated: joinedNodeConfig}
			stageJoin(t, f)
			joinVersion = func() string { return c.own }
			err := Join(t.Context(), poolJoinEnv(c.plane), pool)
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
	if err := Join(t.Context(), poolJoinEnv(commit), pool); err != nil {
		t.Fatalf("the plane's own build: %v", err)
	}
	if !slices.Contains(f.trace, "enroll mac-1 https://cp.example:7717 SHA256:abc tok-1 pool-order=p01") {
		t.Fatalf("the plane's own build did %v, want its enrollment", f.trace)
	}

	// A PERSON'S JOIN IS NOT A POOL HOST'S: another release in its environment holds it to
	// nothing.
	f = &joinFakes{generated: joinedNodeConfig}
	stageJoin(t, f)
	joinVersion = func() string { return "v0.59.0" }
	if err := Join(t.Context(), poolJoinEnv(testJoinRelease), joinArgs); err != nil {
		t.Fatalf("a person's join: %v", err)
	}
}
