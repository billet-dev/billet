package nodeending

import (
	"errors"
	"fmt"
	"testing"
)

// startProcess begins the n'th node process on dir and records a new custody secret for it, answering its
// handle, its secret and the earlier secrets it was answered (at most 32, as a claim names them).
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

	earlier, err := h.Custody(secret, 32)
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
// unkept process of the same age is rotated out.
func TestAProvedHoldersSecretOutlivesACrashLoop(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	_, unkept, _ := startProcess(t, dir, 0)

	holder, kept, _ := startProcess(t, dir, 1)
	if err := holder.KeepCustody(); err != nil {
		t.Fatalf("KeepCustody: %v", err)
	}

	if err := holder.KeepCustody(); err != nil {
		t.Fatalf("a second KeepCustody = %v, want it idempotent", err)
	}

	var earlier []CustodySecret

	for n := 2; n < 2+60; n++ {
		_, _, earlier = startProcess(t, dir, n)

		if len(earlier) == 0 || earlier[0].Reveal() != kept.Reveal() {
			t.Fatalf("process %d was not answered the proved holder's secret first", n)
		}
	}

	if len(earlier) != 32 {
		t.Errorf("the last process was answered %d secrets, want 32", len(earlier))
	}

	if reveals(earlier)[unkept.Reveal()] {
		t.Error("an unkept process 60 starts back was still answered, want it rotated out")
	}

	if dropped, err := CustodyDropped(dir); err != nil || dropped != 0 {
		t.Errorf("CustodyDropped = %d (%v), want none", dropped, err)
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

		err := h.KeepCustody()

		switch {
		case n < maxKept && err != nil:
			t.Fatalf("KeepCustody of holder %d = %v, want it kept", n, err)
		case n == maxKept && !errors.Is(err, ErrKeptDropped):
			t.Fatalf("KeepCustody of holder %d = %v, want %v", n, err, ErrKeptDropped)
		}
	}

	if dropped, err := CustodyDropped(dir); err != nil || dropped != 1 {
		t.Errorf("CustodyDropped = %d (%v), want 1", dropped, err)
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

	if dropped, err := CustodyDropped(dir); err != nil || dropped != 0 {
		t.Fatalf("CustodyDropped of a host with no custody file = %d (%v), want none", dropped, err)
	}

	startProcess(t, dir, 0)

	h, err := Begin(dir, nodeEntry("inv-never", 2000), clock(epoch))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}

	if err := h.KeepCustody(); err == nil {
		t.Error("KeepCustody of a process that recorded no custody secret succeeded")
	}
}
