package firecracker

import (
	"encoding/json"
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

	// NO DIRECTORY SAYS NOTHING OF A RECORD: a suspension makes it before it begins, so its
	// absence is a state directory not there, never a record not written.
	if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension, theLease); err == nil {
		t.Fatalf("a generation with no directory = %t, nil; want could-not-tell", complete)
	}

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension, theLease); err != nil || complete {
		t.Fatalf("a generation with no record = %t, %v; want not complete", complete, err)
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

	// EVERY BAD RECORD IS REFUSED BY ITS WRITE TOO, never installed.
	for name, change := range map[string]func(r *generationRecord){
		"another deployment's":         func(r *generationRecord) { r.Deployment = "dep-b" },
		"no proof":                     func(r *generationRecord) { r.Unique = nil },
		"a fingerprint not its host's": func(r *generationRecord) { r.Host.VMM = "sha256:another-vmm" },
		// ITS FINGERPRINT GIVEN AGAIN, so only the record's completeness refuses it.
		"no guest kernel": func(r *generationRecord) {
			r.Host.GuestKernel = ""
			r.Host.Fingerprint = r.Host.fingerprint()
		},
		"a network billet cannot make": func(r *generationRecord) { r.Network.MAC = "not-a-mac" },
		"no state digest":              func(r *generationRecord) { r.Host.StateDigest = "" },
		"no memory digest":             func(r *generationRecord) { r.Host.MemoryDigest = "" },
		"no image":                     func(r *generationRecord) { r.Host.Image = "" },
		"no vCPUs":                     func(r *generationRecord) { r.Host.VCPUs = 0 },
		"no memory":                    func(r *generationRecord) { r.Host.Memory = 0 },
	} {
		bad := rec
		bad.Generation = "aaaabbbbccccddddaaaabbbbccccdddd"
		names := generationNames(bad.Source, bad.Workspace, bad.Generation)
		bad.RootSnap, bad.Suspended, bad.Volume, bad.VolumeSnap = names.rootSnap, names.suspended, names.volume,
			names.volumeSnap
		change(&bad)

		if _, err := h.p.prepareGenerationDir(theWorkspaceID, bad.Generation); err != nil {
			t.Fatal(err)
		}

		if _, err := h.p.writeGenerationRecord(bad); err == nil {
			t.Errorf("a record of %s was written", name)
		}

		if _, err := os.Lstat(filepath.Join(filepath.Dir(dir), bad.Generation, generationRecordFile)); !os.IsNotExist(err) {
			t.Errorf("a record of %s was installed: %v", name, err)
		}
	}

	// A RECORD OF ANOTHER SOURCE IS NO COMPLETION OF THIS ONE'S.
	if _, err := h.p.generationComplete(theWorkspaceID, theSuspension, "ffffffffffffffffffffffffffffffff"); err == nil {
		t.Error("a record of another source was answered this source's completion")
	}

	// A WHOLE RECORD OF ANOTHER DEPLOYMENT'S, WELL FORMED, IS COULD-NOT-TELL, as is one filed under
	// another generation's name, one with anything after it, and one that is a link.
	foreign := rec
	foreign.Deployment = "dep-b"

	for name, write := range map[string]func() error{
		"another deployment's": func() error {
			raw, err := json.Marshal(foreign)
			if err != nil {
				return err
			}

			return os.WriteFile(filepath.Join(dir, generationRecordFile), raw, 0o600)
		},
		"another generation's": func() error {
			other := rec
			other.Generation = "aaaabbbbccccddddaaaabbbbccccdddd"
			names := generationNames(other.Source, other.Workspace, other.Generation)
			other.RootSnap, other.Suspended, other.Volume, other.VolumeSnap = names.rootSnap, names.suspended,
				names.volume, names.volumeSnap

			raw, err := json.Marshal(other)
			if err != nil {
				return err
			}

			return os.WriteFile(filepath.Join(dir, generationRecordFile), raw, 0o600)
		},
		"one with a stray bracket after it": func() error {
			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}

			return os.WriteFile(filepath.Join(dir, generationRecordFile), append(raw, '}'), 0o600)
		},
		"a link": func() error {
			target := filepath.Join(t.TempDir(), "record.json")

			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}

			if err := os.WriteFile(target, raw, 0o600); err != nil {
				return err
			}

			return os.Symlink(target, filepath.Join(dir, generationRecordFile))
		},
	} {
		if err := os.Remove(filepath.Join(dir, generationRecordFile)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		if err := write(); err != nil {
			t.Fatal(err)
		}

		if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension, theLease); err == nil {
			t.Errorf("a record that is %s = %t, nil; want could-not-tell", name, complete)
		}
	}

	if err := os.Remove(filepath.Join(dir, generationRecordFile)); err != nil {
		t.Fatal(err)
	}

	// A WHOLE RECORD WITH ONE FIELD BILLET DOES NOT WRITE IS NOT READ AS ONE, by the strict reader a
	// resume's evidence comes from.
	whole, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}

	var extra map[string]any
	if err := json.Unmarshal(whole, &extra); err != nil {
		t.Fatal(err)
	}

	extra["extra"] = true

	withExtra, err := json.Marshal(extra)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationRecordFile), withExtra, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, found, err := h.p.readGenerationRecord(theWorkspaceID, theSuspension); err == nil || found {
		t.Errorf("a whole record with a field billet does not write was read: %t, %v", found, err)
	}

	// NOR ONE WITH ANYTHING AFTER IT.
	if err := os.WriteFile(filepath.Join(dir, generationRecordFile), append(whole, '}'), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, found, err := h.p.readGenerationRecord(theWorkspaceID, theSuspension); err == nil || found {
		t.Errorf("a whole record with a stray bracket after it was read: %t, %v", found, err)
	}

	if err := os.Remove(filepath.Join(dir, generationRecordFile)); err != nil {
		t.Fatal(err)
	}

	// A RECORD THAT IS NOT BILLET'S IS COULD-NOT-TELL, never absent.
	if err := os.WriteFile(filepath.Join(dir, generationRecordFile), []byte(`{"format":1,"extra":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if complete, err := h.p.generationComplete(theWorkspaceID, theSuspension, theLease); err == nil {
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

	// ANOTHER INSTANCE IS REFUSED EVEN AHEAD OF THE CLAIM'S PHASE, which no moving back explains.
	if err := claim("billet-ffffffffffffffffffffffffffffffff", claimWoken); err == nil ||
		!strings.Contains(err.Error(), "never by another") {
		t.Errorf("another instance claiming a claimed generation = %v", err)
	}

	if err := claim(theInstance, claimClaimed); err == nil {
		t.Error("a claim was moved back from loading to claimed")
	}

	// A PHASE THAT IS NOT ONE, ON A GENERATION NO CLAIM HOLDS, writes nothing.
	if _, err := h.p.prepareGenerationDir(theWorkspaceID, "fedcba9876543210fedcba9876543210"); err != nil {
		t.Fatal(err)
	}

	if err := h.p.writeGenerationClaim(theWorkspaceID, "fedcba9876543210fedcba9876543210",
		generationClaim{Instance: theInstance, Phase: "woke"}); err == nil {
		t.Error("a phase that is not one was written")
	}

	// ANOTHER WORKSPACE'S GENERATION OF THE SAME ID IS ITS OWN, its claim apart from this one's.
	const otherWorkspace = "abcdefabcdefabcdefabcdefabcdefab"

	if _, err := h.p.prepareGenerationDir(otherWorkspace, theSuspension); err != nil {
		t.Fatal(err)
	}

	if err := h.p.writeGenerationClaim(otherWorkspace, theSuspension,
		generationClaim{Instance: "billet-ffffffffffffffffffffffffffffffff", Phase: claimClaimed}); err != nil {
		t.Errorf("another workspace's generation of the same id could not be claimed: %v", err)
	}

	if got, found, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err != nil || !found ||
		got.Instance != theInstance {
		t.Errorf("another workspace's claim moved this one's: %+v, %t, %v", got, found, err)
	}

	// NOR AN INSTANCE THAT NAMES NO WORKSPACE'S COMPUTE, though it is billet's name.
	if err := h.p.writeGenerationClaim(theWorkspaceID, "fedcba9876543210fedcba9876543210",
		generationClaim{Instance: "billet-../elsewhere", Phase: claimClaimed}); err == nil {
		t.Error("a claim of an instance that names no compute was written")
	}

	if _, found, err := h.p.readGenerationClaim(theWorkspaceID, "fedcba9876543210fedcba9876543210"); found || err != nil {
		t.Errorf("a refused claim left %t, %v", found, err)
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

	// A CHECKOUT SNAPSHOT THE STORE WOULD NOT REMOVE KEEPS THE FILES AND THE VOLUME TOO, its
	// suspended disk gone or not.
	h.disk.mu.Lock()
	h.disk.suspensionErr = nil
	h.disk.suspensionFails = map[string]error{"unsnapshot-volume ": os.ErrDeadlineExceeded}
	h.disk.mu.Unlock()

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err == nil {
		t.Fatal("a discard whose checkout snapshot the store refused succeeded")
	}

	if _, err := os.Stat(filepath.Join(dir, generationStateFile)); err != nil {
		t.Errorf("a generation whose checkout snapshot was kept lost its files: %v", err)
	}

	for _, call := range h.disk.calledVolumes() {
		if strings.HasPrefix(call, "discard ") {
			t.Errorf("the volume was discarded past a checkout snapshot the store refused: %q", call)
		}
	}

	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err != nil {
		t.Fatalf("DiscardWorkspace asked again: %v", err)
	}

	if got := h.disk.calledSuspensions(); !strings.Contains(strings.Join(got, ","),
		"discard "+theSuspension+" "+h.p.owner+" "+theWorkspaceID+",unsnapshot-volume "+theCheckout+" "+h.p.owner+" "+theSuspension) {
		t.Errorf("the store was asked %q", got)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the generation's files are still there: %v", err)
	}

	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Errorf("the workspace's empty generations directory is still there: %v", err)
	}

	// ONE OF TWO GENERATIONS DISCARDED KEEPS THE OTHER'S FILES, and their workspace's directory.
	kept, err := h.p.prepareGenerationDir(theWorkspaceID, "aaaabbbbccccddddaaaabbbbccccdddd")
	if err != nil {
		t.Fatal(err)
	}

	gone, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	for _, d := range []string{kept, gone} {
		if err := os.WriteFile(filepath.Join(d, generationStateFile), []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := h.p.DiscardWorkspace(t.Context(), theWorkspaceID, theCheckout, []string{theSuspension}); err != nil {
		t.Fatalf("DiscardWorkspace of one of two generations: %v", err)
	}

	if _, err := os.Stat(filepath.Join(kept, generationStateFile)); err != nil {
		t.Errorf("the generation not discarded lost its files: %v", err)
	}

	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("the generation discarded kept its files: %v", err)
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

// THE STORE'S NAMES ARE SPELLED HERE AS THE STORE SPELLS THEM (ceph.SuspendedPrefix and its
// volume's suspend- snapshot), which a provider may not import: a test on each side pins the
// same literals, so a rename on one side fails it.
func TestGenerationNamesAreTheStoresSpelling(t *testing.T) {
	t.Parallel()

	if suspendedPrefix != "suspended-" || volumeSuspendPrefix != "suspend-" {
		t.Errorf("the store's names spelled %q and %q", suspendedPrefix, volumeSuspendPrefix)
	}

	names := generationNames(theLease, theWorkspaceID, theSuspension)
	if names.suspended != "suspended-"+theSuspension ||
		names.volumeSnap != workspaceVolumePrefix+theWorkspaceID+"@suspend-"+theSuspension ||
		names.rootSnap != "billet-"+theLease+"@"+theSuspension {
		t.Errorf("a generation's names = %+v", names)
	}
}

// A CLAIM IS READ STRICTLY: one with a field billet does not write, one with anything after it,
// and one that is a link to a claim billet would write are each could-not-tell, never a claim.
func TestAGenerationsClaimIsReadStrictly(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.generationsDir = t.TempDir()

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	valid, err := json.Marshal(generationClaim{Instance: theInstance, Phase: claimClaimed})
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, generationClaimFile)

	for name, write := range map[string]func() error{
		"one with a field billet does not write": func() error {
			return os.WriteFile(path, append(valid[:len(valid)-1:len(valid)-1], []byte(`,"extra":true}`)...), 0o600)
		},
		"one with a stray bracket after it": func() error {
			return os.WriteFile(path, append(append([]byte{}, valid...), '}'), 0o600)
		},
		"a link": func() error {
			target := filepath.Join(t.TempDir(), "claim.json")
			if err := os.WriteFile(target, valid, 0o600); err != nil {
				return err
			}

			return os.Symlink(target, path)
		},
	} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		if err := write(); err != nil {
			t.Fatal(err)
		}

		if got, found, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err == nil {
			t.Errorf("a claim that is %s = %+v, %t, nil; want could-not-tell", name, got, found)
		}
	}

	// AND THE VALID ONE IS READ, so each refusal above is its own.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, valid, 0o600); err != nil {
		t.Fatal(err)
	}

	if got, found, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err != nil || !found ||
		got != (generationClaim{Instance: theInstance, Phase: claimClaimed}) {
		t.Errorf("a valid claim read = %+v, %t, %v", got, found, err)
	}
}

// THE FIRST CLAIM IS EXCLUSIVE (#514): another instance's claim landing between this one's read
// of none and its install wins, and this one is refused by it, never written over it.
func TestTheFirstClaimOfAGenerationIsExclusive(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.generationsDir = t.TempDir()

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension)
	if err != nil {
		t.Fatal(err)
	}

	const rival = "billet-ffffffffffffffffffffffffffffffff"

	planted, err := json.Marshal(generationClaim{Instance: rival, Phase: claimClaimed})
	if err != nil {
		t.Fatal(err)
	}

	landed := 0
	h.p.beforeFirstClaim = func() {
		landed++

		if landed == 1 {
			if err := os.WriteFile(filepath.Join(dir, generationClaimFile), planted, 0o600); err != nil {
				t.Error(err)
			}
		}
	}

	err = h.p.writeGenerationClaim(theWorkspaceID, theSuspension, generationClaim{Instance: theInstance,
		Phase: claimClaimed})
	if err == nil || !strings.Contains(err.Error(), "never by another") {
		t.Fatalf("a first claim whose rival landed first = %v, want it refused by the rival's", err)
	}

	if landed != 1 {
		t.Fatalf("the first claim's install was reached %d times, want once", landed)
	}

	if got, found, err := h.p.readGenerationClaim(theWorkspaceID, theSuspension); err != nil || !found ||
		got.Instance != rival {
		t.Errorf("the rival's claim after the race = %+v, %t, %v", got, found, err)
	}
}
