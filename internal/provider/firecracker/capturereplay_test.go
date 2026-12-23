package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/provider"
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

	const diskBytes = int64(8) << 30

	h.p.deviceBytes = func(string) (int64, error) { return diskBytes, nil }

	first, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	if vmm.currentState() != statePaused || first.BarrierRevision != 7 || first.RootBytes != diskBytes {
		t.Fatalf("the first capture left its guest %s, revision %d, its root read at %d; want it paused at "+
			"revision 7 with its root at %d", vmm.currentState(), first.BarrierRevision, first.RootBytes, diskBytes)
	}

	quietOnceCaptured(h, vmm)

	asked, snapshots := asksSoFar(h), snapshotsAsked(vmm)
	published := len(h.disk.captureState().generations)

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	// A DEVICE THAT READS ANOTHER SIZE NOW, as one reused since would.
	h.p.deviceBytes = func(string) (int64, error) { return 2 * diskBytes, nil }

	// AND A GENERATION OF THE NAME THAT CARRIES OTHER THINGS NOW, as another image pool's would (#2412).
	h.disk.mu.Lock()
	h.disk.components = []string{"another"}
	h.disk.mu.Unlock()

	again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture asked again after it published: %v", err)
	}

	// ITS ROOT'S SIZE AMONG IT (#516), as its first capture recorded it, never read again from a device
	// that may since be another's.
	if again.RootBytes != diskBytes {
		t.Errorf("the capture asked again says its root is %d, want the %d its first capture read", again.RootBytes,
			diskBytes)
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

	asked := asksSoFar(h)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); !errors.Is(err,
		provider.ErrGoldenNotExpected) {
		t.Fatalf("a capture of a name another published answered %v, want it refused as not this capture's", err)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("a capture of a name another published asked its guest %v", got)
	}

	if n := snapshotsAsked(vmm); n != 0 {
		t.Errorf("a capture of a name another published snapshotted its guest %d times", n)
	}

	if vmm.currentState() == statePaused {
		t.Error("a capture of a name another published paused the guest")
	}

	if published, _, _ := h.disk.goldenCalls(); len(published) != 0 {
		t.Errorf("a capture of a name another published published its disk: %v", published)
	}
}

// A GUEST ITS CAPTURE PAUSED IS HELD, WHAT THE CAPTURE PUBLISHED OR NOT (#1434): the hold an
// application's build is polled through answers it held without asking the guest, so the capture
// asked again is reached, which answers what it published or that it can never be made.
func TestAPausedBuildIsHeldSoItsCaptureIsAskedAgain(t *testing.T) {
	t.Parallel()

	for name, lost := range map[string]bool{"published": false, "nothing published": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launchGolden(t)

			h.disk.mu.Lock()
			h.disk.snapshotLost = lost
			h.disk.mu.Unlock()

			if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); (err == nil) == lost {
				t.Fatalf("Capture = %v with the snapshot's answer lost %v", err, lost)
			}

			if vmm.currentState() != statePaused {
				t.Fatalf("the capture left its guest %s, want it paused", vmm.currentState())
			}

			quietOnceCaptured(h, vmm)

			asked := asksSoFar(h)

			if got, err := h.p.GoldenHold(t.Context(), theInstance); err != nil || got.State != provider.HoldHeld {
				t.Fatalf("GoldenHold over a paused build = %+v, %v, want held", got, err)
			}

			if got := heldAsks(h, asked); len(got) != 0 {
				t.Errorf("the hold of a paused build asked its guest %v", got)
			}
		})
	}
}

// A CAPTURE ASKED AGAIN OF A GUEST ITS CAPTURE PAUSED, WITH NOTHING PUBLISHED, SAYS IT CAN NEVER BE
// MADE, AT ONCE (#1434): the capture failed after its pause, so the guest answers no hold and holds
// what the pause froze; asked again, it answers provider.ErrCaptureUnwound without asking the guest
// or snapshotting it, rather than wait out the hold's bound on every pass. A guest no capture
// paused is asked at its hold as before, and is never said unwound.
func TestACaptureOfAGuestItsCapturePausedUnpublishedIsUnwound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	h.disk.mu.Lock()
	h.disk.snapshotLost = true
	h.disk.mu.Unlock()

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err == nil {
		t.Fatal("Capture succeeded though its snapshot's answer was lost")
	}

	quietOnceCaptured(h, vmm)

	asked, snapshots := asksSoFar(h), snapshotsAsked(vmm)

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	if _, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); !errors.Is(err, provider.ErrCaptureUnwound) {
		t.Fatalf("a capture of a guest its capture paused with nothing published answered %v, want it unwound", err)
	}

	if got := heldAsks(h, asked); len(got) != 0 {
		t.Errorf("the unwound capture asked its paused guest %v", got)
	}

	if n := snapshotsAsked(vmm); n != snapshots {
		t.Errorf("the unwound capture snapshotted its guest again (%d, from %d)", n, snapshots)
	}

	// NO CAPTURE PAUSED IT: a running guest is captured as ever, and never said unwound.
	fresh := newHarness(t)
	fresh.launchGolden(t)

	if _, err := fresh.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Errorf("a first capture of a running guest answered %v", err)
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

// rewritePublished rewrites the compatibility record h's capture published as gold-1, changed by
// edit, as bytes the capture's own encoding would have written; its fingerprint worked out again
// after the edit unless keep says the edit set it.
func rewritePublished(t *testing.T, h *harness, edit func(*compatibility), keep bool) {
	t.Helper()

	path := filepath.Join(h.p.snapshotsDir(), "gold-1", compatibilityFile)

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var record compatibility
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}

	edit(&record)

	if !keep {
		record.Fingerprint = record.fingerprint()
	}

	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
}

// forgetPublished takes out of h's build's jail what its capture published, as a capture whose
// answer was lost before it could record it leaves it.
func forgetPublished(t *testing.T, h *harness) {
	t.Helper()

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil || res.Capture == nil || res.Capture.Record == "" {
		t.Fatalf("the jail records %+v (%v), want what its capture published", res.Capture, err)
	}

	res.Capture.Disk, res.Capture.Record = "", ""

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}
}

// A PUBLICATION IS REPLAYED ONLY BY WHAT BINDS IT TO THE BUILD, EACH ON ITS OWN (#1434): with what
// the capture published recorded, the record is held to exactly those bytes, so a change to
// anything in it refuses the replay; where the capture ended before it could record them, each of
// the deployment, the build, the scope, a disk at a generation the build's captures named, the
// guest's shape and image and a fingerprint its host fields give refuses it alone, never the record
// held to itself, and a change to what none of them names is replayed.
func TestACaptureIsReplayedOnlyByWhatBindsItToItsBuild(t *testing.T) {
	t.Parallel()

	other := func(c *compatibility) { c.StateDigest = "sha256:" + strings.Repeat("e", 64) }

	for name, c := range map[string]struct {
		edit      func(*compatibility)
		keep      bool
		recorded  bool
		refusedAs string
	}{
		"recorded, any byte": {edit: other, recorded: true,
			refusedAs: "not the record this build's capture published"},
		"recorded, its disk": {edit: func(c *compatibility) { c.Disk += "x" }, recorded: true,
			refusedAs: "not the record this build's capture published"},
		"another deployment": {edit: func(c *compatibility) { c.Deployment = "another" },
			refusedAs: "published by deployment"},
		"another build": {edit: func(c *compatibility) { c.Builder = strings.Repeat("f", 32) },
			refusedAs: "published from the build"},
		"another scope": {edit: func(c *compatibility) { c.Scope = "repository:acme/other" },
			refusedAs: "published for scope"},
		"another golden's disk": {edit: func(c *compatibility) {
			_, generation, _ := strings.Cut(c.Disk, "@")
			c.Disk = goldenDiskPrefix + strings.Repeat("f", 32) + "@" + generation
		}, refusedAs: "is not one this build's captures named"},
		"a generation it never named": {edit: func(c *compatibility) {
			golden, _, _ := strings.Cut(c.Disk, "@")
			c.Disk = golden + "@g19990101000000"
		}, refusedAs: "is not one this build's captures named"},
		"another image": {edit: func(c *compatibility) { c.Image = "another@g1" },
			refusedAs: "another guest than the build booted"},
		"more vCPUs":  {edit: func(c *compatibility) { c.VCPUs++ }, refusedAs: "another guest than the build booted"},
		"more memory": {edit: func(c *compatibility) { c.Memory *= 2 }, refusedAs: "another guest than the build booted"},
		"more drives": {edit: func(c *compatibility) { c.DriveSlots++ }, refusedAs: "another guest than the build booted"},
		"a lying fingerprint": {edit: func(c *compatibility) { c.Fingerprint = "sha256:" + strings.Repeat("0", 64) },
			keep: true, refusedAs: "its fingerprint is not what its host fields give"},
		"unrecorded, what nothing binds": {edit: other},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launchGolden(t)

			if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
				t.Fatalf("Capture: %v", err)
			}

			if !c.recorded {
				forgetPublished(t, h)
			}

			rewritePublished(t, h, c.edit, c.keep)
			quietOnceCaptured(h, vmm)

			asked := asksSoFar(h)

			ctx, cancel := context.WithTimeout(t.Context(), replayWait)
			defer cancel()

			_, err := h.p.Capture(ctx, theInstance, "gold-1", theScope)

			switch {
			case c.refusedAs == "" && err != nil:
				t.Fatalf("a change nothing binds refused the replay: %v", err)
			case c.refusedAs != "" && (!errors.Is(err, provider.ErrGoldenNotExpected) ||
				!strings.Contains(err.Error(), c.refusedAs)):
				t.Fatalf("the replay answered %v, want it refused saying %q", err, c.refusedAs)
			}

			if got := heldAsks(h, asked); len(got) != 0 {
				t.Errorf("the capture asked again asked its paused guest %v", got)
			}
		})
	}
}

// A REPLAY THAT CANNOT SAY WHAT IT PUBLISHED SAYS SO (#1434): a store it cannot sync answers the
// evidence as published and not yet durable, what the generation carries and the revision with
// it, as a first capture does; a generation whose components cannot be read answers no evidence,
// to be asked again, rather than a golden recorded as carrying nothing.
func TestAReplayThatCannotSayWhatItPublishedSaysSo(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	h.hold.mu.Lock()
	h.hold.says = 7
	h.hold.mu.Unlock()

	h.disk.mu.Lock()
	h.disk.components = []string{"claude-code"}
	h.disk.mu.Unlock()

	first, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope)
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}

	quietOnceCaptured(h, vmm)

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	h.p.syncDir = func(string) error { return errors.New("input/output error") }

	again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope)
	if !errors.Is(err, provider.ErrGoldenNotDurable) || !sameEvidence(first, again) {
		t.Errorf("a replay whose store would not sync answered %+v, %v; want %+v as not yet durable", again, err,
			first)
	}

	h.p.syncDir = func(string) error { return nil }

	h.disk.mu.Lock()
	h.disk.componentsErr = errors.New("ceph: rbd timed out")
	h.disk.mu.Unlock()

	// ONLY A RECORD FROM BEFORE IT KEPT WHAT ITS CAPTURE READ asks the store (#2412), and one whose capture read that
	// its generation records none is not one of those.
	if again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); err != nil || !sameEvidence(first, again) {
		t.Errorf("a replay of a record holding its components answered %+v, %v; want %+v", again, err, first)
	}

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.Capture.Components, res.Capture.ComponentsRead = nil, true

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); err != nil || again.Components != nil {
		t.Errorf("a replay of a record of a generation that records none answered %+v, %v; want none", again, err)
	}

	res.Capture.Components, res.Capture.ComponentsRead = nil, false

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if again, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); err == nil ||
		!strings.Contains(err.Error(), "read what its generation carries") || again != (provider.SnapshotEvidence{}) {
		t.Errorf("a replay whose components could not be read answered %+v, %v; want no evidence", again, err)
	}
}

// A CAPTURE IS SAID NEVER TO BE MADE ONLY ON PROOF (#1434): a VMM that does not answer, or one
// answering as another microVM, is not a guest its capture paused, and a publication the jail
// records its capture made, now gone from the store, is could-not-tell, never nothing published.
// None of them is ever answered unwound.
func TestACaptureIsSaidNeverToBeMadeOnlyOnProof(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		// published makes the first capture publish; otherwise its snapshot's answer is lost.
		published bool
		set       func(t *testing.T, h *harness, vmm *fakeVMM)
		says      string
		// asksGuest says the capture falls through to asking its guest at its hold, as one whose
		// VMM cannot say it is paused does.
		asksGuest bool
	}{
		"a VMM that does not answer": {set: func(_ *testing.T, h *harness, _ *fakeVMM) {
			h.p.apiAs = func(string, int) *vmmAPI { return newVMMAPI("/nonexistent/billet-vmm.sock") }
		}, asksGuest: true},
		"a VMM answering as another": {set: func(_ *testing.T, _ *harness, vmm *fakeVMM) {
			vmm.mu.Lock()
			vmm.id = "billet-" + strings.Repeat("e", 32)
			vmm.mu.Unlock()
		}, says: "calls itself"},
		"a recorded publication gone": {published: true, set: func(t *testing.T, h *harness, _ *fakeVMM) {
			t.Helper()

			dir := filepath.Join(h.p.snapshotsDir(), "gold-1")
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}, says: "no longer in the store"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			_, vmm := h.launchGolden(t)

			h.disk.mu.Lock()
			h.disk.snapshotLost = !c.published
			h.disk.mu.Unlock()

			if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); (err == nil) != c.published {
				t.Fatalf("the first capture answered %v", err)
			}

			quietOnceCaptured(h, vmm)
			c.set(t, h, vmm)

			asked := asksSoFar(h)

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			_, err := h.p.Capture(ctx, theInstance, "gold-1", theScope)
			if err == nil || errors.Is(err, provider.ErrCaptureUnwound) {
				t.Fatalf("the capture asked again answered %v, want an error that is not unwound", err)
			}

			if c.says != "" && !strings.Contains(err.Error(), c.says) {
				t.Errorf("the capture asked again answered %v, want it saying %q", err, c.says)
			}

			if got := heldAsks(h, asked); c.asksGuest != slices.Contains(got, "unanswered while paused "+theInstance) {
				t.Errorf("the capture asked again asked %v of its guest; want it asked at its hold %v", got, c.asksGuest)
			}
		})
	}
}

// A CAPTURE ASKED AGAIN OF A RECORD NAMING NO STORE READS WHAT ITS GENERATION CARRIES BOUND (#2397), once, and reads
// nothing where the store cannot be bound.
func TestALegacyCaptureAskedAgainReadsItsComponentsBound(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	_, vmm := h.launchGolden(t)

	if _, err := h.p.Capture(t.Context(), theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture: %v", err)
	}

	quietOnceCaptured(h, vmm)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	res.RootStore = ""
	res.Capture.Components, res.Capture.ComponentsRead = nil, false

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	before := len(h.disk.componentsBound)
	h.disk.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), replayWait)
	defer cancel()

	if _, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); err != nil {
		t.Fatalf("Capture asked again: %v", err)
	}

	h.disk.mu.Lock()
	bound := slices.Clone(h.disk.componentsBound[before:])
	h.disk.rootStoreErr = errors.New("ceph: read the monitor map: timed out")
	h.disk.mu.Unlock()

	if !slices.Equal(bound, []string{"ceph:fake/billet-cache"}) {
		t.Errorf("the capture asked again read its components bound to %q, want once, bound", bound)
	}

	if _, err := h.p.Capture(ctx, theInstance, "gold-1", theScope); err == nil {
		t.Error("a capture asked again whose store cannot be bound was answered")
	}

	h.disk.mu.Lock()
	after := len(h.disk.componentsBound)
	h.disk.mu.Unlock()

	if after != before+1 {
		t.Errorf("a capture whose store cannot be bound read its components %d times more, want none", after-before-1)
	}
}
