package nodeplane_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
)

// A KEPT CLAIM IS STAMPED FOR ITS REGISTRATION ALONE (#2256): none before a report; the plane's
// clock when one is kept, and again when a repeat is answered from the cache; none once the node
// registers again, a superseded process's report stamping nothing, until the new process reports.
func TestAKeptClaimIsStampedForItsRegistration(t *testing.T) {
	t.Parallel()

	var (
		mu  sync.Mutex
		now = time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	)

	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		return now
	}

	advance := func() time.Time {
		mu.Lock()
		defer mu.Unlock()

		now = now.Add(time.Minute)

		return now
	}

	reg := &fakeRegistrar{}
	p, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg), nodeplane.WithClock(clock))
	first := dial(t, base)

	claimAt := func() time.Time {
		t.Helper()

		c, held := p.ContactOf("n1")
		if !held {
			t.Fatal("the plane does not hold n1")
		}

		return c.ClaimAt
	}

	if at := claimAt(); !at.IsZero() {
		t.Fatalf("a node that reported no claim has its claim kept at %s", at)
	}

	kept := advance()
	if err := first.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	if at := claimAt(); !at.Equal(kept) {
		t.Fatalf("a kept claim reads kept at %s, want %s", at, kept)
	}

	repeated := advance()
	if err := first.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim again: %v", err)
	}

	if at := claimAt(); !at.Equal(repeated) {
		t.Fatalf("a repeated claim answered from the cache reads kept at %s, want %s", at, repeated)
	}

	if n := len(reg.keptClaims()); n != 1 {
		t.Fatalf("the ledger was handed %d claims, want the repeat answered from the cache", n)
	}

	second := dial(t, base)

	if at := claimAt(); !at.IsZero() {
		t.Fatalf("a node registered again reads its last registration's claim, kept at %s", at)
	}

	advance()

	if err := first.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err == nil {
		t.Fatal("a superseded process's claim was taken")
	}

	if at := claimAt(); !at.IsZero() {
		t.Fatalf("a superseded process's report stamped the new registration's claim at %s", at)
	}

	fresh := advance()
	if err := second.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim from the new process: %v", err)
	}

	if at := claimAt(); !at.Equal(fresh) {
		t.Fatalf("the new process's claim reads kept at %s, want %s", at, fresh)
	}
}

// A NEWER REPORT WHOSE WRITE FAILS LEAVES NO CLAIM STAMPED (#2256): the ledger may still hold the
// earlier report's none, which the newer one says is no longer the host's, so nothing reads as
// kept until a report is.
func TestANewerReportWhoseWriteFailsLeavesNoClaimStamped(t *testing.T) {
	t.Parallel()

	reg := &fakeRegistrar{}
	p, base := serve(t, &fakeStore{}, nodeplane.WithRegistrar(reg))
	c := dial(t, base)

	claimAt := func() time.Time {
		t.Helper()

		contact, held := p.ContactOf("n1")
		if !held {
			t.Fatal("the plane does not hold n1")
		}

		return contact.ClaimAt
	}

	if err := c.ReportUpgradeClaim(t.Context(), nodeapi.UpgradeClaimRequest{State: "none"}); err != nil {
		t.Fatalf("ReportUpgradeClaim: %v", err)
	}

	if claimAt().IsZero() {
		t.Fatal("a kept claim was not stamped")
	}

	reg.failClaims(errors.New("the commit's answer was lost"))

	if err := c.ReportUpgradeClaim(t.Context(), heldReport); err == nil {
		t.Fatal("a report the ledger did not take answered nil")
	}

	if at := claimAt(); !at.IsZero() {
		t.Fatalf("after a newer report's failed write the earlier claim reads kept at %s", at)
	}
}
