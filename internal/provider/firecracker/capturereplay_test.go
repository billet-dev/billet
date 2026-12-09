package firecracker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/agentauth"
	"github.com/junioryono/billet/internal/provider"
)

// replayWait bounds a capture or a hold asked again over a guest its capture paused: far below
// the hold's own bound, so a replay that asked the guest anything fails here rather than wait.
const replayWait = 10 * time.Second

// quietOnceCaptured makes h's guests real-shaped from now: one its VMM says is paused answers
// no connection, as a real paused guest's vsock does not.
func quietOnceCaptured(h *harness, vmm *fakeVMM) {
	h.hold.mu.Lock()
	defer h.hold.mu.Unlock()

	h.hold.quietWhilePaused = func(string) bool { return vmm.currentState() == statePaused }
}

// heldAsks is every exchange h's guests were asked, from first.
func heldAsks(h *harness, first int) []string {
	h.hold.mu.Lock()
	defer h.hold.mu.Unlock()

	return slices.Clone(h.hold.asked[first:])
}

func asksSoFar(h *harness) int {
	h.hold.mu.Lock()
	defer h.hold.mu.Unlock()

	return len(h.hold.asked)
}

// snapshotsAsked counts the snapshots vmm was asked to write.
func snapshotsAsked(vmm *fakeVMM) int {
	n := 0

	for _, c := range vmm.calls() {
		if c == "PUT /snapshot/create" {
			n++
		}
	}

	return n
}

// sameEvidence compares two captures' evidence whole, what the generation carries by value.
func sameEvidence(a, b provider.SnapshotEvidence) bool {
	ac, bc := a.Components, b.Components
	a.Components, b.Components = nil, nil

	return a == b && (ac == nil) == (bc == nil) && (ac == nil || slices.Equal(*ac, *bc))
}

// A CAPTURE ASKED AGAIN AFTER IT PUBLISHED ANSWERS WHAT IT PUBLISHED (#1434), asking its guest
// nothing: the guest its capture paused answers no hold, so a retry that waited for one waited
// out the hold's bound on every pass and its golden never published. Its evidence is the first
// answer's, field for field, the revision its guest said before it was paused among it, and
// nothing is snapshotted or published again.
func TestACaptureAskedAgainAfterItPublishedAnswersWhatItPublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	h.hold.mu.Lock()
	h.hold.says = 7
	h.hold.mu.Unlock()

	h.disk.mu.Lock()
	h.disk.components = []string{"claude-code", "codex"}
	h.disk.mu.Unlock()

	first, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if vmm.currentState() != statePaused || first.BarrierRevision != 7 {
		t.Fatalf("the first capture left its guest %s, revision %d; want it paused at revision 7",
			vmm.currentState(), first.BarrierRevision)
	}

	quietOnceCaptured(h, vmm)

	asked, snapshots := asksSoFar(h), snapshotsAsked(vmm)
	published := len(h.disk.captureState().generations)

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture asked again after it published: %v", err)
	}

	if !sameEvidence(first, again) {
		t.Errorf("the capture asked again answered %+v, want what it published, %+v", again, first)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("the capture asked again asked its paused guest %v", got)
	}

	if n := snapshotsAsked(vmm); n != snapshots {
		t.Errorf("the capture asked again snapshotted its guest again (%d snapshots, from %d)", n, snapshots)
	}

	if n := len(h.disk.captureState().generations); n != published {
		t.Errorf("the capture asked again asked the disk for %d generations, from %d", n, published)
	}
}

// A PUBLICATION UNDER THE NAME THAT IS NOT WHAT THE CAPTURE PUBLISHED IS REFUSED AT ONCE (#1434):
// a capture asked for another scope is answered neither the golden published nor a wait on the
// paused guest, and billet never captures over a published snapshot.
func TestACaptureAskedAgainForAnotherScopeIsRefusedAtOnce(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	quietOnceCaptured(h, vmm)

	asked := asksSoFar(h)

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	_, err := h.p.Capture(ctx, theInstance, "gold-1", "repository:acme/other")
	if !errors.Is(err, provider.ErrGoldenNotExpected) || !strings.Contains(err.Error(), "is not what this capture") {
		t.Fatalf("a capture asked again for another scope answered %v, want it refused as not this capture's", err)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("the refused capture asked its paused guest %v", got)
	}
}

// A CAPTURE OF A NAME ANOTHER PUBLISHED PAUSES NOTHING (#1434): a snapshot already published
// under the name, which this build's captures did not publish, is refused before the guest is
// asked or paused and before its disk is published, where a capture used to find it only at its
// last rename, with its guest paused and its disk to withdraw.
func TestACaptureOfANameAnotherPublishedPausesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	publish(t, h, "gold-1", 0o444)
	_, vmm := h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); !errors.Is(err,
		provider.ErrGoldenNotExpected) {
		t.Fatalf("a capture of a name another published answered %v, want it refused as not this capture's", err)
	}

	if vmm.currentState() == statePaused {
		t.Error("a capture of a name another published paused the guest")
	}

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 {
		t.Errorf("a capture of a name another published published its disk: %v", published)
	}
}

// A GUEST ITS CAPTURE PAUSED AFTER IT PUBLISHED IS HELD, AND ONE WITH NOTHING PUBLISHED IS NOT
// (#1434): the hold an application's build is polled through answers it held, so the capture
// asked again is reached, without asking the guest; a guest whose capture failed after its
// pause is never answered held, since nothing of it is published to answer.
func TestAPausedBuildIsHeldOnlyOnceItsCapturePublished(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	quietOnceCaptured(h, vmm)

	asked := asksSoFar(h)

	if got, err := h.p.GoldenHold(t.Context(), theInstance); err != nil || got.State != provider.HoldHeld {
		t.Fatalf("GoldenHold over a published, paused build = %+v, %v, want held", got, err)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("the hold of a published, paused build asked its guest %v", got)
	}

	// NOTHING PUBLISHED: the snapshot's answer lost, so the capture failed after its pause.
	lost := newHarness(t)
	_, lostVMM := lost.launchGolden(t)

	lost.disk.mu.Lock()
	lost.disk.snapshotLost = true
	lost.disk.mu.Unlock()

	if _, err := lost.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	if lostVMM.currentState() != statePaused {
		t.Fatalf("the failed capture left its guest %s, want it paused", lostVMM.currentState())
	}

	quietOnceCaptured(lost, lostVMM)

	if got, err := lost.p.GoldenHold(t.Context(), theInstance); err == nil && got.State == provider.HoldHeld {
		t.Fatalf("a paused build with nothing published was answered held: %+v", got)
	}
}

// AN APPLICATION'S BUILD ASKED AGAIN AFTER IT PUBLISHED IS HELD CLAIMING WHAT IT BUILT AND
// REPLAYED, STILL HELD TO WHAT IT CLEARS (#1434): its hold answers the commit and declaration its
// jail records and every token pushed to it, its capture asked again answers what it published,
// and one asked again clearing none of its tokens is refused as a first capture would be.
func TestAnApplicationsBuildAskedAgainAfterItPublishedIsReplayed(t *testing.T) {
	t.Parallel()

	h := appHarness(t)
	_, vmm := h.launchSpec(t, anApplicationBuild())
	h.hold.claim = appCommit + " " + appDigest
	h.p.secretsDialer = (&fakeReceiver{}).dial

	now := buildTokenExpiry.Add(-time.Hour)
	h.p.buildClock = func() time.Time { return now }

	if err := h.p.PushBuildToken(t.Context(), theInstance, appRepoID, aBuildToken("acme/widgets")); err != nil {
		t.Fatal(err)
	}

	fingerprint := agentauth.TokenFingerprint(buildTokenVal)
	revoked := []provider.ClearedToken{{Fingerprint: fingerprint, Revoked: true}}

	first, err := h.p.CaptureApplication(t.Context(), theInstance, "gold-1", theScope, theApplication(), revoked)
	if err != nil {
		t.Fatalf("CaptureApplication: %v", err)
	}

	quietOnceCaptured(h, vmm)

	asked := asksSoFar(h)

	hold, err := h.p.GoldenHold(t.Context(), theInstance)
	if err != nil || hold.State != provider.HoldHeld || hold.Commit != appCommit || hold.Digest != appDigest ||
		len(hold.Tokens) != 1 || hold.Tokens[0].Fingerprint != fingerprint {
		t.Fatalf("GoldenHold over a published, paused build = %+v, %v; want it held claiming %s %s with its token",
			hold, err, appCommit, appDigest)
	}

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	again, err := h.p.CaptureApplication(ctx, theInstance, "gold-1", theScope, theApplication(), revoked)
	if err != nil || !sameEvidence(first, again) {
		t.Fatalf("the capture asked again answered %+v, %v; want what it published, %+v", again, err, first)
	}

	if _, err := h.p.CaptureApplication(ctx, theInstance, "gold-1", theScope, theApplication(), nil); !errors.Is(err,
		errTokenUncleared) {
		t.Errorf("a capture asked again clearing none of the build's tokens answered %v, want it refused", err)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("the hold and the captures asked again asked the paused guest %v", got)
	}
}
