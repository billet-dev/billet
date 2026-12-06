package pool

import (
	"slices"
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
		{"not said yet, past the freshness", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2, false},
		{"holding another, past the freshness", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-arm64"}}, DefaultDemandFreshness, 2, false},
		{"not said yet, just inside its token's life", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion},
			DefaultTokenLife - time.Second, 2, false},
		{"not said yet, past its token's life", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion},
			DefaultTokenLife, 4, false},
		{"holding it, past the freshness", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion,
			ImagesKnown: true, Images: []string{"ubuntu-2404-x64"}}, DefaultDemandFreshness, 4, false},
		{"too old to say, past the freshness", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion - 1},
			DefaultDemandFreshness, 4, false},
		// A DRAINED NODE imports nothing the pool should wait for; one not live is could-not-tell,
		// as every node is from a control plane's start until it registers again, and still
		// importing.
		{"not said yet, its node drained", alloc.PoolIdleHost{Live: true, Drained: true,
			Wire: alloc.GuestImagesWireVersion}, DefaultDemandFreshness, 4, false},
		{"not said yet, its node not live", alloc.PoolIdleHost{Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2, false},
		// PAST THE RECONNECT GRACE of the pool's start, not live is its plane giving up on it, or
		// its withdrawing: no host the pool waits for.
		{"not said yet, its node not live past the reconnect grace", alloc.PoolIdleHost{
			Wire: alloc.GuestImagesWireVersion}, reconnectGrace + time.Minute, 4, false},
		{"not said yet, having run pinned work", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion},
			DefaultDemandFreshness, 2, true},
		{"holding it, having run pinned work", alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion,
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
	unsaid := alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion}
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

// A HOST IMPORTING ITS IMAGE IS NO READY HOST, AND IS NOT ITSELF RELEASED (#1544): it holds no
// floor, so above the floor the pool still releases a ready host idle past idle_after, and
// never the one importing.
func TestAnImportingHostHoldsBackOnlyTheFloor(t *testing.T) {
	t.Parallel()

	r := shrinkRig(t, Policy{Floor: 0, Max: 4}, map[string]time.Duration{"o-a": time.Hour, "o-b": 2 * time.Hour})
	r.pool.cfg.Tiers[0].Image = "ubuntu-2404-x64@verified"
	r.ledger.mu.Lock()
	// o-b, IDLE LONGEST, is importing: the pool would release it first were it not.
	r.ledger.joinedAt = map[string]time.Time{"o-b": r.now.Add(-time.Hour)}
	r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{
		"o-a": {Live: true, Wire: alloc.GuestImagesWireVersion, ImagesKnown: true, Images: []string{"ubuntu-2404-x64"}},
		"o-b": {Live: true, Wire: alloc.GuestImagesWireVersion},
	}
	r.ledger.mu.Unlock()

	step(t, r)

	r.ledger.mu.Lock()
	asked := slices.Clone(r.ledger.idleReleases)
	r.ledger.mu.Unlock()

	if len(asked) != 1 || asked[0].order != "o-a" || asked[0].floor != 0 {
		t.Fatalf("asked the release of %+v, want o-a's alone at the floor of 0, the importing o-b kept", asked)
	}
	// AND ITS TRANSACTION JUDGES READINESS AS THE POOL DOES: the images the architecture's work
	// boots, and the window of a join token's life.
	if got := asked[0].ready; !slices.Equal(got.Images[config.ArchX64], []string{"ubuntu-2404-x64"}) ||
		!got.ImportedBy.Equal(r.now.Add(-DefaultTokenLife)) {
		t.Fatalf("the release was asked judging readiness by %+v, want ubuntu-2404-x64 on x64 within %v of now",
			got, DefaultTokenLife)
	}
}

// A HOST LACKING ONLY AN IMAGE NO WAITING WORK BOOTS IS SERVING (#1544): a tier whose image
// never arrives, with nothing of its own waiting, holds back no growth for another tier's
// work, which the host holds the image of.
func TestAnImageNoWorkWaitsOnHoldsBackNoGrowth(t *testing.T) {
	t.Parallel()

	verified := shapedTier("t")
	verified.Image = "ubuntu-2404-x64@verified"
	never := shapedTier("never")
	never.Image = "never-imported@verified"

	r := newRig(t, Policy{Max: 20, Choices: []Choice{sizedChoice()}}, verified, never)
	r.reportShort("t", jobs(8))
	r.reportQuiet("never", 0)
	step(t, r)
	if got := len(r.first.requests()); got != 2 {
		t.Fatalf("eight jobs ordered %d hosts, want 2", got)
	}
	r.joinPlaced("o-1")
	r.joinPlaced("o-2")
	r.ledger.mu.Lock()
	holdsT := alloc.PoolIdleHost{Live: true, Wire: alloc.GuestImagesWireVersion, ImagesKnown: true,
		Images: []string{"ubuntu-2404-x64"}}
	r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{"o-1": holdsT, "o-2": holdsT}
	r.ledger.mu.Unlock()

	r.now = r.now.Add(DefaultDemandFreshness)
	r.reportShort("t", jobs(8))
	r.reportQuiet("never", 0)
	step(t, r)
	if got := len(r.first.requests()); got != 4 {
		t.Fatalf("t's work still waiting past the freshness, its hosts lacking only an image nothing waits on: "+
			"%d ordered in all, want 4", got)
	}
}

// A HOST LACKING ONLY THE IMAGES OF TIERS IT COULD NEVER RUN IS NOT IMPORTING (#1544): a tier
// pinned to another node, confined to another site, of another architecture, or pinning a
// generation holds no host back, so the floor counts it and the one idle longest goes.
func TestAHostLackingOnlyImagesItCouldNeverRunIsReleased(t *testing.T) {
	t.Parallel()

	r := shrinkRig(t, Policy{Floor: 1, Max: 4}, map[string]time.Duration{"o-a": time.Hour, "o-b": 2 * time.Hour})
	r.pool.cfg.Tiers[0].Image = "ubuntu-2404-x64@20261106"

	elsewhere := firecrackerTier("elsewhere")
	elsewhere.Image, elsewhere.Node = "pinned-elsewhere@verified", "a-host-of-its-own"
	away := firecrackerTier("away")
	away.Image, away.Site = "other-site@verified", "another-site"
	arm := firecrackerTier("arm")
	arm.Arch, arm.Image = config.ArchARM64, "ubuntu-2404-arm64@verified"
	r.pool.cfg.Tiers = append(r.pool.cfg.Tiers, elsewhere, away, arm)
	r.pool.cfg.Archs[config.ArchARM64] = r.pool.cfg.Archs[config.ArchX64]
	r.reportQuiet("arm", 0)

	r.ledger.mu.Lock()
	r.ledger.joinedAt = map[string]time.Time{"o-a": r.now.Add(-3 * time.Hour), "o-b": r.now.Add(-time.Hour)}
	r.ledger.imagesSaid = map[string]alloc.PoolIdleHost{
		"o-a": {Live: true, Wire: alloc.GuestImagesWireVersion, ImagesKnown: true},
		"o-b": {Live: true, Wire: alloc.GuestImagesWireVersion},
	}
	r.ledger.mu.Unlock()

	step(t, r)

	r.ledger.mu.Lock()
	asked := slices.Clone(r.ledger.idleReleases)
	r.ledger.mu.Unlock()

	if len(asked) != 1 || asked[0].order != "o-b" || asked[0].floor != 1 {
		t.Fatalf("asked the release of %+v, want o-b's, idle longest, at the floor of 1", asked)
	}
}
