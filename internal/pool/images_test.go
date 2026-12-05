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
		after         time.Duration
		ordered       int
		ranPinnedWork bool
	}{
		{"not said yet, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2, false},
		{"holding another, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-arm64"}}, DefaultDemandFreshness, 2, false},
		{"not said yet, just inside its token's life", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultTokenLife - time.Second, 2, false},
		{"not said yet, past its token's life", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultTokenLife, 4, false},
		{"holding it, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-x64"}}, DefaultDemandFreshness, 4, false},
		{"too old to say, past the freshness", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion - 1},
			DefaultDemandFreshness, 4, false},
		{"not said yet, having run pinned work", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2, true},
		{"holding it, having run pinned work", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-x64"}}, DefaultDemandFreshness, 4, true},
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
			if tc.ranPinnedWork {
				// IT RAN A PINNED GENERATION'S JOB SINCE IT JOINED, which no image holds back:
				// its idleness no longer starts at its admission.
				for _, id := range []string{"o-1", "o-2"} {
					r.ledger.idleSince[id] = r.now.Add(time.Minute)
				}
			}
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

// A TIER PINNING A GENERATION, or of another architecture, or pinned to another node, or
// confined to another site, asks no image of a pool host (#1544): past the freshness, a host
// that has not said what it holds is serving as before.
func TestAJoinedHostIsAskedOnlyTheImagesItsArchitecturesVerifiedTiersName(t *testing.T) {
	t.Parallel()

	pinned := shapedTier("t")
	pinned.Image = "ubuntu-2404-x64@20261106"
	other := firecrackerTier("arm")
	other.Arch, other.Image = config.ArchARM64, "ubuntu-2404-arm64@verified"

	elsewhere := shapedTier("elsewhere")
	elsewhere.Image, elsewhere.Node = "ubuntu-2404-x64@verified", "a-host-of-its-own"
	away := shapedTier("away")
	away.Image, away.Site = "ubuntu-2404-x64@verified", "another-site"

	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, pinned, other, elsewhere, away)
	// AN ARCHITECTURE THE POOL ALSO ORDERS, so the arm64 tier is the pool's, and only its
	// architecture keeps it from asking an x64 host.
	r.pool.cfg.Archs[config.ArchARM64] = r.pool.cfg.Archs[config.ArchX64]
	r.reportShort("t", jobs(8))
	r.reportQuiet("arm", 0)
	step(t, r)
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	r.ledger.mu.Lock()
	unsaid := alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion}
	r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{"o-1": unsaid, "o-2": unsaid}
	r.ledger.mu.Unlock()

	r.now = r.now.Add(DefaultDemandFreshness)
	r.reportShort("t", jobs(8))
	r.reportQuiet("arm", 0)
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("a pinned tier's work waiting past the freshness: %d ordered in all, want 4", got)
	}
}
