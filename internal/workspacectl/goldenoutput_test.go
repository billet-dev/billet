package workspacectl

import (
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A PERSON READS WHAT THEIR FAILED REQUEST'S BUILD SAID ONLY ONCE GITHUB PROVES AGAIN THEY MAY
// WRITE ITS REPOSITORY, by the ids the request recorded, never names: the output is their
// repository's commit's own. A request not theirs asks GitHub nothing and reads nothing; another
// person's ids, another repository's, or GitHub's refusal read nothing.
func TestAFailedBuildsOutputIsReadOnlyOnAFreshProof(t *testing.T) {
	t.Parallel()

	h := newNetworkHarness(t, ceiling)
	h.declares(appDeclaration)

	r, _, err := h.req.RequestGolden(t.Context(), asked(""))
	if err != nil {
		t.Fatal(err)
	}

	built, err := ApproveGoldenRequest(t.Context(), h.cfg, h.access, h.a, r.ID, alloc.GoldenBuildRequest{Image: netImage,
		VCPU: 2, Memory: 4 * config.GiB}, "ops")
	if err != nil || len(built) != 1 {
		t.Fatalf("ApproveGoldenRequest: %+v, %v; want one golden", built, err)
	}
	g := built[0]

	const said = "npm ERR! missing script: seed\n"

	if err := h.a.FailGoldenWithOutput(t.Context(), g.ID, workspace.GoldenBuilding, "its guest refused at its hold: build",
		said); err != nil {
		t.Fatal(err)
	}

	r = requestOf(t, h, r.ID)

	asked := func() []alloc.ProvedOwner {
		h.access.mu.Lock()
		defer h.access.mu.Unlock()

		return append([]alloc.ProvedOwner(nil), h.access.ownerAsked...)
	}

	output, err := h.req.GoldenBuildOutput(t.Context(), 583231, r)
	if err != nil || output != said {
		t.Fatalf("the requester's read = %q, %v, want what the build said", output, err)
	}

	want := alloc.ProvedOwner{User: 583231, Organisation: 9919, Repository: netRepoID}
	if got := asked(); len(got) != 1 || got[0] != want {
		t.Fatalf("GitHub was asked %+v, want the request's own ids once", got)
	}

	otherPerson := r
	otherPerson.RequestedByID = 1

	elsewhere := r
	elsewhere.RepositoryID = netRepoID + 1

	// IN ORDER, GitHub's refusal last, since it stays set.
	for _, c := range []struct {
		name   string
		asker  int64
		r      workspace.GoldenRequest
		asks   bool
		refuse error
	}{
		{name: "a request not theirs", asker: 1, r: r},
		{name: "another person's ids", asker: 1, r: otherPerson, asks: true},
		{name: "another repository's ids", asker: 583231, r: elsewhere, asks: true},
		{name: "GitHub's refusal", asker: 583231, r: r, asks: true, refuse: errors.New("404 Not Found")},
	} {
		if c.refuse != nil {
			h.access.mu.Lock()
			h.access.ownerErr = c.refuse
			h.access.mu.Unlock()
		}

		before := len(asked())

		if output, err := h.req.GoldenBuildOutput(t.Context(), c.asker, c.r); !errors.Is(err, ErrNotProved) ||
			output != "" {
			t.Errorf("%s: read %q, %v, want nothing, not proved", c.name, output, err)
		}

		if askedNow := len(asked()) - before; (askedNow == 1) != c.asks || askedNow > 1 {
			t.Errorf("%s: GitHub was asked %d times, want asked %t", c.name, askedNow, c.asks)
		}
	}
}
