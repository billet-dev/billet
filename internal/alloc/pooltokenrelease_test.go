package alloc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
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

// requireHeldForRelease holds order pa to a hold for a person naming both releases, which
// the pool does not count as a host on its way.
func requireHeldForRelease(t *testing.T, a *Allocator, minted, plane string) {
	t.Helper()

	o, err := a.ReadPoolOrder(t.Context(), "pa")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(o.JoinHold, minted) || !strings.Contains(o.JoinHold, plane) {
		t.Fatalf("order pa's hold = %q, want one naming %q and %q", o.JoinHold, minted, plane)
	}
}

// requireReleaseRefusal holds err to the refusal of a token minted under minted by a plane
// at plane.
func requireReleaseRefusal(t *testing.T, err error, minted, plane string) {
	t.Helper()

	refusal, ok := errors.AsType[*PoolTokenReleaseError](err)
	if !ok || !errors.Is(err, ErrPoolTokenRelease) {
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
// refused naming both releases, nothing is spent, and the order is held for a person at
// once, naming both, so the pool orders another rather than wait out the token; once a
// person releases the hold, the release that minted the token still enrolls the host.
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

			requireHeldForRelease(t, minted, testRelease, "v0.0.0-older")

			if err := minted.ReleasePoolJoin(t.Context(), "pa"); err != nil {
				t.Fatalf("a person releases the hold: %v", err)
			}

			if err := enroll(minted); err != nil {
				t.Fatalf("the release that minted the token: %v", err)
			}
		})
	}
}

// A TOKEN FROM BEFORE TOKENS RECORDED THEIR RELEASE IS REFUSED (#1591): only a plane from
// before migration 149 minted one, so an older release than any plane that reads it.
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
	requireHeldForRelease(t, a, "before tokens recorded", testRelease)
}

// A REQUEST RECORDED PENDING UNDER ONE RELEASE IS NOT APPROVED UNDER ANOTHER (#1591): a host
// whose first ask its source could not yet vouch for spent its token and waits pending, and
// a plane whose release changed meanwhile would otherwise approve it on the source's later
// word without spending anything, so without the spend's check.
func TestAPendingPoolRequestIsNotApprovedUnderAnotherRelease(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	minted := poolAllocator(t, &now)
	tok := placedOrder(t, minted, "pa")

	e, err := minted.RequestEnrollmentWithToken(t.Context(), PoolNodeName("pa"), "SHA256:k", "csr", tok)
	if err != nil || e.State != EnrollPending {
		t.Fatalf("the host's first ask = %+v, %v, want pending", e, err)
	}

	rolledBack := planeAt(t, minted, "v0.0.0-older", &now)

	_, err = rolledBack.AdmitPoolEnrollment(t.Context(), admission(t, rolledBack, "pa", "SHA256:k", tok, "01"))
	requireReleaseRefusal(t, err, testRelease, "v0.0.0-older")
	requireHeldForRelease(t, minted, testRelease, "v0.0.0-older")

	e, found, err := minted.LookupEnrollment(t.Context(), PoolNodeName("pa"))
	if err != nil || !found || e.State != EnrollPending {
		t.Fatalf("the request after the refusal = %+v, %t, %v, want still pending", e, found, err)
	}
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

// A HOLD THAT FAILED IS NOT ANSWERED AS THE REFUSAL (#1591): the host stops asking at a
// refusal, so an order left unheld would be counted as on its way for good. The hold's
// failure is answered instead, which the host asks again after.
func TestAFailedHoldIsNotAnsweredAsTheRefusal(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	a := poolAllocator(t, &now)
	placedOrder(t, a, "pa")

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	refusal := &PoolTokenReleaseError{Order: "pa", Minted: "v0.0.0-older", Plane: testRelease}

	err := a.heldForOtherRelease(cancelled, refusal)
	if err == nil || errors.Is(err, ErrPoolTokenRelease) {
		t.Fatalf("a hold that could not be written answered %v, want its failure and not the refusal", err)
	}

	if err := a.heldForOtherRelease(t.Context(), refusal); !errors.Is(err, ErrPoolTokenRelease) {
		t.Fatalf("a hold that was written answered %v, want the refusal", err)
	}

	requireHeldForRelease(t, a, "v0.0.0-older", testRelease)
}
