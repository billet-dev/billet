package workspacectl

import (
	"errors"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A PERSON READS WHAT THEIR FAILED REQUEST'S BUILD SAID ONLY ONCE GITHUB PROVES AGAIN THEY MAY
// WRITE ITS REPOSITORY, by ids, as their request was proved: the output is their repository's
// commit's own. A proof refused, another person proved, another repository proved, or a request
// not theirs reads nothing.
func TestAFailedBuildsOutputIsReadOnlyOnAFreshProof(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	g, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB}, "ops")
	if err != nil {
		t.Fatal(err)
	}

	const said = "npm ERR! missing script: seed\n"

	if err := h.a.FailGoldenWithOutput(t.Context(), g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build",
		said); err != nil {
		t.Fatal(err)
	}

	r = requestOf(t, h, r.ID)

	before := h.access.proved.Load()

	output, err := h.req.GoldenBuildOutput(t.Context(), "octocat", 583231, r)
	if err != nil || output != said || h.access.proved.Load() != before+1 {
		t.Fatalf("the requester's read = %q, %v (proved %d times), want what the build said, proved again",
			output, err, h.access.proved.Load()-before)
	}

	h.access.mu.Lock()
	proof := h.access.provedAsked
	h.access.mu.Unlock()

	if proof != [3]string{"octocat", "acme", netRepository} {
		t.Fatalf("GitHub was asked to prove %v", proof)
	}

	elsewhere := r
	elsewhere.RepositoryID = netRepoID + 1

	for name, read := range map[string]func() (string, error){
		"a request not theirs": func() (string, error) { return h.req.GoldenBuildOutput(t.Context(), "octocat", 1, r) },
		"another repository proved": func() (string, error) {
			return h.req.GoldenBuildOutput(t.Context(), "octocat", 583231, elsewhere)
		},
		"a proof refused": func() (string, error) {
			h.access.mu.Lock()
			h.access.proveErr = errors.New("404 Not Found")
			h.access.mu.Unlock()

			return h.req.GoldenBuildOutput(t.Context(), "octocat", 583231, r)
		},
	} {
		if output, err := read(); !errors.Is(err, ErrNotProved) || output != "" {
			t.Errorf("%s: read %q, %v, want nothing, not proved", name, output, err)
		}
	}
}
