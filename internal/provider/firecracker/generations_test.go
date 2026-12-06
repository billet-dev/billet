package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A GENERATION'S RECORD IS WRITTEN ONCE, READ STRICTLY, AND ANSWERS ITS OWN EVIDENCE (#514): the
// same bytes asked again are answered, other bytes never replace it, a record of another
// deployment or naming disks that are not its own is refused, and one that is not billet's is
// could-not-tell, never "absent".
func TestAGenerationsRecordIsWrittenOnceAndReadStrictly(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	h.p.generationsDir = t.TempDir()
	want := publishWorkspaceGolden(t, h)

	if _, err := launchWorkspace(t, h, aCheckoutSpec(t), want); err != nil {
		t.Fatalf("LaunchWorkspace: %v", err)
	}

	rec := aGenerationRecord(t, h)

	if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension); err != nil || complete {
		t.Fatalf("a generation with no record = %t, %v; want not complete", complete, err)
	}

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	digest, err := h.p.writeGenerationRecord(rec)
	if err != nil {
		t.Fatalf("writeGenerationRecord: %v", err)
	}

	raw, read, found, err := h.p.readGenerationRecord(theWorkspaceID, theSuspension)
	if err != nil || !found || recordDigestOf(raw) != digest {
		t.Fatalf("the record read back = %t, %v, digest %s; want %s", found, err, recordDigestOf(raw), digest)
	}

	if ev := read.evidence(digest); ev.Missing() != "" || ev.Record != digest || ev.Source != theLease ||
		ev.SystemSnap != theInstance+"@"+theSuspension ||
		ev.VolumeSnap != workspaceVolumePrefix+theWorkspaceID+"@"+volumeSuspendPrefix+theSuspension {
		t.Errorf("the record's evidence = %+v", ev)
	}

	if again, err := h.p.writeGenerationRecord(rec); err != nil || again != digest {
		t.Errorf("the same record asked again = %s, %v; want %s", again, err, digest)
	}

	other := rec
	other.Host.MemoryDigest = "sha256:another"

	if _, err := h.p.writeGenerationRecord(other); err == nil {
		t.Error("another record replaced the one written")
	}

	for name, change := range map[string]func(r *generationRecord){
		"another deployment's": func(r *generationRecord) { r.Deployment = "dep-b" },
		"disks not its own":    func(r *generationRecord) { r.Suspended = suspendedPrefix + "ffffffffffffffffffffffffffffffff" },
		"no proof":             func(r *generationRecord) { r.Unique = nil },
		"another network":      func(r *generationRecord) { r.Network.WorkspaceID = "ffffffffffffffffffffffffffffffff" },
		"another format":       func(r *generationRecord) { r.Format = generationRecordFormat + 1 },
	} {
		bad := rec
		change(&bad)

		if err := bad.check(h.p.owner); err == nil {
			t.Errorf("a record of %s passed its check", name)
		}
	}

	// A RECORD THAT IS NOT BILLET'S IS COULD-NOT-TELL, never absent.
	if err := os.WriteFile(filepath.Join(dir, generationRecordFile), []byte(`{"format":1,"extra":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension); err == nil {
		t.Errorf("a record that is not billet's = %t, nil; want could-not-tell", complete)
	}

	if _, err := h.p.generationDir("../escape", theSuspension); err == nil {
		t.Error("a workspace that is not an id was given a directory")
	}
}

// A CLAIM IS NEVER TAKEN BACK: another instance's is refused, a phase is never moved back, and
// one that is not billet's is could-not-tell.
func TestAGenerationsClaimIsNeverTakenBack(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.generationsDir = t.TempDir()

	if _, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension); err != nil {
		t.Fatal(err)
	}

	claim := func(instance string, phase claimPhase) error {
		return h.p.writeGenerationClaim(theWorkspaceID, theSuspension, generationClaim{Instance: instance, Phase: phase})
	}

	if err := claim(theInstance, claimClaimed); err != nil {
		t.Fatal(err)
	}

	if err := claim(theInstance, claimLoading); err != nil {
		t.Fatal(err)
	}

	if err := claim("billet-ffffffffffffffffffffffffffffffff", claimClaimed); err == nil {
		t.Error("another instance claimed a claimed generation")
	}

	if err := claim(theInstance, claimClaimed); err == nil {
		t.Error("a claim was moved back from loading to claimed")
	}

	if err := claim(theInstance, "woke"); err == nil {
		t.Error("a phase that is not one was written")
	}

	if got, found, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err != nil || !found ||
		got != (generationClaim{Instance: theInstance, Phase: claimLoading}) {
		t.Errorf("the claim read back = %+v, %t, %v", got, found, err)
	}

	dir, err := h.p.generationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationClaimFile), []byte(`{"instance":"x","phase":"claimed"}`),
		0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err == nil {
		t.Error("a claim that is not billet's was read")
	}
}

// A WORKSPACE'S DISCARD REMOVES EACH GENERATION'S DISKS AND THEN ITS FILES, BEFORE THE VOLUME, and a
// store that refuses one stops it there, the files and the volume kept for the discard asked again.
func TestADiscardRemovesEachGenerationBeforeItsVolume(t *testing.T) {
	t.Parallel()

	h, _ := checkoutHarness(t)
	h.p.generationsDir = t.TempDir()

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationStateFile), []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.disk.mu.Lock()
	h.disk.suspensionErr = os.ErrDeadlineExceeded
	h.disk.mu.Unlock()

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err == nil {
		t.Fatal("a discard whose generation the store refused succeeded")
	}

	if _, err := os.Stat(filepath.Join(dir, generationStateFile)); err != nil {
		t.Errorf("a generation the store refused lost its files: %v", err)
	}

	for _, call := range h.disk.calledVolumes() {
		if strings.HasPrefix(call, "discard ") {
			t.Errorf("the volume was discarded past a generation the store refused: %q", call)
		}
	}

	h.disk.mu.Lock()
	h.disk.suspensionErr = nil
	h.disk.mu.Unlock()

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err != nil {
		t.Fatalf("DiscardWorkspace asked again: %v", err)
	}

	if got := h.disk.calledSuspensions(); !strings.Contains(strings.Join(got, ","),
		"discard "+theSuspension+",unsnapshot-volume "+theCheckout+" "+theSuspension) {
		t.Errorf("the store was asked %q", got)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the generation's files are still there: %v", err)
	}

	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Errorf("the workspace's empty generations directory is still there: %v", err)
	}

	if got := h.disk.calledVolumes(); len(got) == 0 || got[len(got)-1] != "discard "+theCheckout+" "+h.p.owner {
		t.Errorf("the volume was not discarded last: %q", got)
	}
}

// A RESUMED GENERATION'S SEALED FILES GO ONCE ITS GUEST IS WOKEN, ITS RECORD AND CLAIM KEPT, which
// keep it spent; and two workspaces' generations are kept apart.
func TestAWokenGenerationKeepsItsRecordAndClaimAlone(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.generationsDir = t.TempDir()

	const other = "fedcba9876543210fedcba9876543210"

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	otherDir, err := h.p.prepareGenerationDir(other, theSuspension)
	if err != nil || otherDir == dir {
		t.Fatalf("another workspace's generation = %s, %v; want a directory of its own", otherDir, err)
	}

	for _, name := range []string{generationStateFile, generationMemoryFile, generationRecordFile} {
		for _, d := range []string{dir, otherDir} {
			if err := os.WriteFile(filepath.Join(d, name), []byte(name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := h.p.writeGenerationClaim(theWorkspaceID, theSuspension,
		generationClaim{Instance: theInstance, Phase: claimWoken}); err != nil {
		t.Fatal(err)
	}

	if err := h.p.removeSealedFiles(theWorkspaceID, theSuspension); err != nil {
		t.Fatalf("removeSealedFiles: %v", err)
	}

	for name, want := range map[string]bool{
		generationStateFile: false, generationMemoryFile: false, generationRecordFile: true, generationClaimFile: true,
	} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("%s after the sealed files went: %v, want there %t", name, err, want)
		}
	}

	if _, err := os.Stat(filepath.Join(otherDir, generationStateFile)); err != nil {
		t.Errorf("another workspace's sealed state went too: %v", err)
	}

	if err := h.p.removeSealedFiles(theWorkspaceID, theSuspension); err != nil {
		t.Errorf("removeSealedFiles asked again = %v", err)
	}
}
