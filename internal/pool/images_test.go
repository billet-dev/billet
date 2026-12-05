package pool

import (
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
)

// A JOINED HOST STILL IMPORTING THE IMAGE ITS WORK BOOTS IS COMING, NOT SERVING (#1544): a
// node at the wire that says which guest images it holds and has not said it holds the one
// its architecture's tier names is placed none of that work, so past the demand's freshness
// it is still a host the surge waits for, until the life of the token it joined with; a host
// that said it holds the image, or is too old to say, is serving as before (#1030).
func TestAJoinedHostImportingItsImageIsComingUntilItsTokenWouldHaveEnded(t *testing.T) {
	t.Parallel()

	verified := shapedTier("t")
	verified.Image = "ubuntu-2404-x64@verified"

	for _, tc := range []struct {
		name string
		said alloc.PoolIdleHost
		// after is how long after they joined the work is read again, and ordered how many
		// hosts were ordered by then in all.
		after   time.Duration
		ordered int
	}{
		{"not said yet, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2},
		{"holding another, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-arm64"}}, DefaultDemandFreshness, 2},
		{"not said yet, past its token's life", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultTokenLife, 4},
		{"holding it, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-x64"}}, DefaultDemandFreshness, 4},
		{"too old to say, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion - 1},
			DefaultDemandFreshness, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, verified)
			r.reportShort("t", jobs(8))
			step(t, r)
			if got := len(r.first.requests()); got != 2 {
				t.Fatalf("eight jobs ordered %d hosts, want 2", got)
			}
			r.joinPlaced("o-1")
			r.joinPlaced("o-2")
			r.ledger.mu.Lock()
			r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{"o-1": tc.said, "o-2": tc.said}
			r.ledger.mu.Unlock()

			r.now = r.now.Add(tc.after)
			r.reportShort("t", jobs(8))
			step(t, r)
			if got := len(r.first.requests()); got != tc.ordered {
				t.Fatalf("the work still waiting %s after they joined: %d ordered in all, want %d",
					tc.after, got, tc.ordered)
			}
		})
	}
}

// A TIER PINNING A GENERATION, or of another architecture, asks no image of a host (#1544):
// past the freshness, a host that has not said what it holds is serving as before.
func TestAJoinedHostIsAskedOnlyTheImagesItsArchitecturesVerifiedTiersName(t *testing.T) {
	t.Parallel()

	pinned := shapedTier("t")
	pinned.Image = "ubuntu-2404-x64@20261106"
	other := firecrackerTier("arm")
	other.Arch, other.Image = config.ArchARM64, "ubuntu-2404-arm64@verified"

	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, pinned, other)
	r.reportShort("t", jobs(8))
	step(t, r)
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	r.ledger.mu.Lock()
	unsaid := alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion}
	r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{"o-1": unsaid, "o-2": unsaid}
	r.ledger.mu.Unlock()

	r.now = r.now.Add(DefaultDemandFreshness)
	r.reportShort("t", jobs(8))
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("a pinned tier's work waiting past the freshness: %d ordered in all, want 4", got)
	}
}
