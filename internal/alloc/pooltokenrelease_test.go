package alloc

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// planeAt is a second control plane over a's ledger, of another release, as a controller
// a rollout moved (or rolled back, or a standby promoted mid-rollout) is.
func planeAt(t *testing.T, a *Allocator, release string, now *time.Time) *Allocator {
	t.Helper()

	other, err := New(a.db, Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB},
		[]config.Tier{archTier("intel", config.ArchX64)}, WithClock(func() time.Time { return *now }),
		WithRelease(release))
	if err != nil {
		t.Fatalf("New at %s: %v", release, err)
	}

	return other
}

// requireReleaseRefusal holds err to the refusal of a token minted under minted by a plane
// at plane.
func requireReleaseRefusal(t *testing.T, err error, minted, plane string) {
	t.Helper()

	var refusal *PoolTokenReleaseError
	if !errors.As(err, &refusal) || !errors.Is(err, ErrPoolTokenRelease) {
		t.Fatalf("enrollment = %v, want ErrPoolTokenRelease", err)
	}

	if refusal.Order != "pa" || refusal.Minted != minted || refusal.Plane != plane {
		t.Fatalf("refusal = %+v, want order pa minted %q at a plane of %q", refusal, minted, plane)
	}
}

// A POOL HOST ENROLLS ONLY UNDER A TOKEN ITS ENROLLING PLANE'S OWN RELEASE MINTED (#1591):
// its boot held it to the release that minted its token (#1558), so a token of another
// release is a plane that changed release while the host prepared. On both paths a pool
// host enrolls by (its request under the token, and its source's admission) the token is
// refused naming both releases, nothing is spent, and the release that minted it still
// enrolls the host.
func TestAPoolTokenIsSpentOnlyUnderTheReleaseThatMintedIt(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"request", "admission"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
			minted := poolAllocator(t, &now)
			tok := placedOrder(t, minted, "pa")
			rolledBack := planeAt(t, minted, "v0.0.0-older", &now)

			enroll := func(a *Allocator) error {
				if path == "request" {
					_, err := a.RequestEnrollmentWithToken(t.Context(), PoolNodeName("pa"), "SHA256:k", "csr", tok)

					return err
				}

				_, err := a.AdmitPoolEnrollment(t.Context(), admission(t, a, "pa", "SHA256:k", tok, "01"))

				return err
			}

			requireReleaseRefusal(t, enroll(rolledBack), testRelease, "v0.0.0-older")

			if left := usesLeft(t, minted, "pa"); !slices.Equal(left, []int{1}) {
				t.Fatalf("uses left after the refusal = %v, want the token unspent", left)
			}

			if err := enroll(minted); err != nil {
				t.Fatalf("the release that minted the token: %v", err)
			}
		})
	}
}

// A TOKEN FROM BEFORE TOKENS RECORDED THEIR RELEASE IS REFUSED (#1591): only a plane from
// before migration 148 minted one, so an older release than any plane that reads it.
func TestAPoolTokenMintedBeforeItsReleaseWasRecordedIsRefused(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	tok := placedOrder(t, a, "pa")

	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE join_tokens SET minted_release = '' WHERE pool_order = 'pa'`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, err := a.RequestEnrollmentWithToken(t.Context(), PoolNodeName("pa"), "SHA256:k", "csr", tok)
	requireReleaseRefusal(t, err, "", testRelease)
}

// AN ALLOCATOR NOT TOLD ITS RELEASE MINTS AND SPENDS NO POOL TOKEN (#1591): its zero value
// would otherwise mint tokens naming no release, and spend them as if that were one.
func TestAnAllocatorWithNoReleaseMintsAndSpendsNoPoolToken(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	tok := placedOrder(t, a, "pa")
	bare := planeAt(t, a, "", &now)

	if err := bare.RecordPoolOrder(t.Context(), poolOrder("pb")); err != nil {
		t.Fatal(err)
	}

	if _, err := bare.NewPoolJoinToken(t.Context(), "pb", time.Hour); !errors.Is(err, errNoRelease) {
		t.Fatalf("mint with no release = %v, want errNoRelease", err)
	}

	if _, err := bare.RequestEnrollmentWithToken(t.Context(), PoolNodeName("pa"), "SHA256:k", "csr", tok); !errors.Is(err, errNoRelease) {
		t.Fatalf("spend with no release = %v, want errNoRelease", err)
	}
}
