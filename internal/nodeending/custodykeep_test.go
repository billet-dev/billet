package nodeending

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// startProcess begins the n'th node process on dir and records a new custody secret for it, answering its
// handle, its secret and the earlier secrets it was answered (at most MaxAnswered, as the node asks).
func startProcess(t *testing.T, dir string, n int) (*Handle, CustodySecret, []CustodySecret) {
	t.Helper()

	h, err := Begin(dir, nodeEntry(fmt.Sprintf("inv-%d", n), 1000+n), clock(epoch))
	if err != nil {
		t.Fatalf("Begin %d: %v", n, err)
	}

	secret, err := NewCustodySecret()
	if err != nil {
		t.Fatalf("NewCustodySecret: %v", err)
	}

	earlier, err := h.Custody(secret, MaxAnswered)
	if err != nil {
		t.Fatalf("Custody %d: %v", n, err)
	}

	return h, secret, earlier
}

func reveals(secrets []CustodySecret) map[string]bool {
	out := make(map[string]bool, len(secrets))
	for _, s := range secrets {
		out[s.Reveal()] = true
	}

	return out
}

// A PROVED HOLDER'S CUSTODY SECRET OUTLIVES A CRASH LOOP (#2391): a process kept as one is answered to every
// later process, first, however many starts came after it, past the newest 33 the file otherwise keeps; an
// unkept process of the same age is rotated out, and kept entries never shorten how many starts back an
// unkept one is answered.
func TestAProvedHoldersSecretOutlivesACrashLoop(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, unkept, _ := startProcess(t, dir, 0)

	holder, kept, _ := startProcess(t, dir, 1)
	if err := holder.KeepCustody(nil); err != nil {
		t.Fatalf("KeepCustody: %v", err)
	}

	if err := holder.KeepCustody(nil); err != nil {
		t.Fatalf("a second KeepCustody = %v, want it idempotent", err)
	}

	var earlier []CustodySecret

	for n := 2; n < 2+60; n++ {
		_, _, earlier = startProcess(t, dir, n)

		if len(earlier) == 0 || earlier[0].Reveal() != kept.Reveal() {
			t.Fatalf("process %d was not answered the proved holder's secret first", n)
		}
	}

	if len(earlier) != 34 {
		t.Errorf("the last process was answered %d secrets, want the kept one and the 33 newest", len(earlier))
	}

	if reveals(earlier)[unkept.Reveal()] {
		t.Error("an unkept process 60 starts back was still answered, want it rotated out")
	}

	if dropped, err := CustodyDropped(dir); err != nil || dropped.Count != 0 {
		t.Errorf("CustodyDropped = %+v (%v), want none", dropped, err)
	}

	// 16 KEPT SINCE IT, AND AN UNKEPT SECRET WITH 32 UNKEPT AFTER IT IS STILL ANSWERED: the kept never count
	// against the unkept.
	full := t.TempDir()

	_, old, _ := startProcess(t, full, 0)

	for n := 1; n <= maxKept; n++ {
		h, _, _ := startProcess(t, full, n)
		if err := h.KeepCustody(nil); err != nil {
			t.Fatalf("KeepCustody %d: %v", n, err)
		}
	}

	for n := maxKept + 1; n < maxKept+1+31; n++ {
		startProcess(t, full, n)
	}

	if _, _, answered := startProcess(t, full, maxKept+1+31); !reveals(answered)[old.Reveal()] {
		t.Error("with 16 kept since it, an unkept secret with 32 unkept after it was not answered")
	}
}

// A HOST KEEPS AT MOST 16 PROVED HOLDERS' SECRETS, DROPPING THE OLDEST AND SAYING SO (#2391): the seventeenth
// kept pushes out the first, KeepCustody answers ErrKeptDropped, the file counts it for `billet check`, and the
// first's secret is no longer answered; the other sixteen are.
func TestAHostKeepsAtMost16ProvedHolders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	secrets := make([]CustodySecret, 0, maxKept+1)

	for n := range maxKept + 1 {
		h, secret, _ := startProcess(t, dir, n)
		secrets = append(secrets, secret)

		err := h.KeepCustody(nil)

		switch {
		case n < maxKept && err != nil:
			t.Fatalf("KeepCustody of holder %d = %v, want it kept", n, err)
		case n == maxKept && !errors.Is(err, ErrKeptDropped):
			t.Fatalf("KeepCustody of holder %d = %v, want %v", n, err, ErrKeptDropped)
		}
	}

	if dropped, err := CustodyDropped(dir); err != nil || dropped.Count != 1 || dropped.Last.IsZero() {
		t.Errorf("CustodyDropped = %+v (%v), want 1, with when", dropped, err)
	}

	_, _, earlier := startProcess(t, dir, maxKept+1)
	answered := reveals(earlier)

	if answered[secrets[0].Reveal()] {
		t.Error("the oldest proved holder, dropped, is still answered")
	}

	for i, s := range secrets[1:] {
		if !answered[s.Reveal()] {
			t.Errorf("proved holder %d is not answered", i+1)
		}
	}
}

// A PROCESS WITH NO ENTRY IS NOT KEPT (#2391): one whose Custody was never recorded is refused, and nothing is
// written; and a missing file has dropped nothing.
func TestAProcessWithNoCustodyEntryIsNotKept(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if dropped, err := CustodyDropped(dir); err != nil || dropped.Count != 0 {
		t.Fatalf("CustodyDropped of a host with no custody file = %+v (%v), want none", dropped, err)
	}

	startProcess(t, dir, 0)

	before, err := os.ReadFile(filepath.Join(dir, CustodyFileName))
	if err != nil {
		t.Fatalf("read the custody file: %v", err)
	}

	h, err := Begin(dir, nodeEntry("inv-never", 2000), clock(epoch))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	if err := h.KeepCustody(nil); err == nil {
		t.Error("KeepCustody of a process that recorded no custody secret succeeded")
	}

	after, err := os.ReadFile(filepath.Join(dir, CustodyFileName))
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the refused KeepCustody changed the custody file (%v)", err)
	}
}

// A KEPT SECRET IS RELEASED ONCE A LATER PROCESS HOLDS EVERY LEASE ITS PROCESS CLAIMED, AND NOT BEFORE (#2391):
// no lease is fenced to it any more, so a crash loop's chain of claims does not fill the host's kept entries
// with stale ones; one that claimed a lease nobody holds yet stays kept, and one that claimed more than
// maxIntent is released only by the cap.
func TestAKeptSecretIsReleasedOnceItsLeasesAreHeld(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	moot, mootSecret, _ := startProcess(t, dir, 0)
	if err := moot.KeepCustody([]string{"l1"}); err != nil {
		t.Fatalf("KeepCustody: %v", err)
	}

	pending, pendingSecret, _ := startProcess(t, dir, 1)
	if err := pending.KeepCustody([]string{"l1", "l3"}); err != nil {
		t.Fatalf("KeepCustody: %v", err)
	}

	many := make([]string, maxIntent+1)
	for i := range many {
		many[i] = fmt.Sprintf("m%d", i)
	}

	open, openSecret, _ := startProcess(t, dir, 2)
	if err := open.KeepCustody(many); err != nil {
		t.Fatalf("KeepCustody: %v", err)
	}

	later, _, _ := startProcess(t, dir, 3)
	if err := later.ReleaseHeld(append([]string{"l1", "l2"}, many...)); err != nil {
		t.Fatalf("ReleaseHeld: %v", err)
	}

	var earlier []CustodySecret
	for n := 4; n < 4+40; n++ {
		_, _, earlier = startProcess(t, dir, n)
	}

	answered := reveals(earlier)

	if answered[mootSecret.Reveal()] {
		t.Error("a kept secret whose leases a later process holds was not released, and outlived the rotation")
	}

	if !answered[pendingSecret.Reveal()] {
		t.Error("a kept secret with a lease nobody holds yet was released")
	}

	if !answered[openSecret.Reveal()] {
		t.Error("a kept secret that claimed more than maxIntent leases was released")
	}
}
