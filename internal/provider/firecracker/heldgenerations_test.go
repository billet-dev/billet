package firecracker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/provider"
)

// writeHeld writes a generation's record, and its claim when claim is not nil, as a suspension leaves
// them under dir.
func writeHeld(t *testing.T, dir, workspace, generation string, host compatibility, claim *generationClaim) {
	t.Helper()

	gen := filepath.Join(dir, workspace, generation)
	if err := os.MkdirAll(gen, 0o700); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(generationRecord{Format: generationRecordFormat, Workspace: workspace,
		Generation: generation, Host: host})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(gen, generationRecordFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if claim == nil {
		return
	}

	raw, err = json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(gen, generationClaimFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	otherWorkspace  = "abcdefabcdefabcdefabcdefabcdef01"
	otherSuspension = "fedcba9876543210fedcba9876543210"
	thirdSuspension = "00112233445566778899aabbccddeeff"
)

// A NODE HOLDS A SUSPENSION FROM ITS DURABLE RECORD UNTIL ITS RESUME WOKE ITS GUEST, AND COULD-NOT-TELL
// IS NEVER NONE (#514 (e)): a record with no claim, or a claim short of woken, holds; a woken claim or
// a directory with no record holds nothing; anything the reader cannot read whole is an error.
func TestANodeHoldsASuspensionUntilItsResumeWokeItsGuest(t *testing.T) {
	t.Parallel()

	if held, err := HeldGenerations(filepath.Join(t.TempDir(), "absent")); err != nil || len(held) != 0 {
		t.Fatalf("no generations directory = %v, %v, want none held", held, err)
	}

	dir := t.TempDir()
	host := compatibility{VMM: "sha256:vmm", HostKernel: "6.8.0 #1", GuestKernel: "sha256:guest"}
	resumer := provider.InstanceName(thirdSuspension)

	writeHeld(t, dir, theWorkspaceID, theSuspension, host, nil)
	writeHeld(t, dir, theWorkspaceID, otherSuspension, host, &generationClaim{Instance: resumer, Phase: claimLoading})
	writeHeld(t, dir, otherWorkspace, theSuspension, host, &generationClaim{Instance: resumer, Phase: claimWoken})

	if err := os.MkdirAll(filepath.Join(dir, otherWorkspace, thirdSuspension), 0o700); err != nil {
		t.Fatal(err)
	}

	held, err := HeldGenerations(dir)
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]bool{}
	for _, g := range held {
		got[g.Workspace+"/"+g.Generation] = true

		if g.VMM != host.VMM || g.HostKernel != host.HostKernel || g.GuestKernel != host.GuestKernel {
			t.Errorf("held %+v, want its record's host fields", g)
		}
	}

	want := map[string]bool{theWorkspaceID + "/" + theSuspension: true, theWorkspaceID + "/" + otherSuspension: true}
	if len(got) != len(want) || !got[theWorkspaceID+"/"+theSuspension] || !got[theWorkspaceID+"/"+otherSuspension] {
		t.Errorf("held %v, want %v", got, want)
	}

	for name, spoil := range map[string]func(t *testing.T, dir string){
		"a record not billet's": func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(dir, theWorkspaceID, theSuspension, generationRecordFile), `{"format":1,"x":1}`)
		},
		"a record naming another": func(t *testing.T, dir string) {
			t.Helper()
			writeHeld(t, dir, theWorkspaceID, theSuspension, host, nil)
			raw, err := os.ReadFile(filepath.Join(dir, theWorkspaceID, theSuspension, generationRecordFile))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, theWorkspaceID, otherSuspension, generationRecordFile), string(raw))
		},
		"a claim not billet's": func(t *testing.T, dir string) {
			t.Helper()
			writeHeld(t, dir, theWorkspaceID, theSuspension, host, nil)
			writeFile(t, filepath.Join(dir, theWorkspaceID, theSuspension, generationClaimFile),
				`{"instance":"x","phase":"woken"}`)
		},
		"a stray file": func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(dir, "notes.txt"), "x")
		},
		"a record that is a link": func(t *testing.T, dir string) {
			t.Helper()
			writeHeld(t, dir, otherWorkspace, theSuspension, host, nil)
			gen := filepath.Join(dir, theWorkspaceID, theSuspension)
			if err := os.MkdirAll(gen, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, otherWorkspace, theSuspension, generationRecordFile),
				filepath.Join(gen, generationRecordFile)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			spoil(t, dir)

			if held, err := HeldGenerations(dir); err == nil {
				t.Errorf("held %v and no error, want could-not-tell", held)
			}
		})
	}
}

// writeFile writes body at path, its directory made first.
func writeFile(t *testing.T, path, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A FIRECRACKER ABOUT TO BE A NODE'S STRANDS EVERY SUSPENSION CAPTURED UNDER ANOTHER BUILD, AND ONLY
// THOSE (#514 (e)): judged by the digest of the binary's bytes, as a suspension records its own.
func TestAnotherFirecrackerStrandsTheSuspensionsCapturedUnderAnother(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	vmm := filepath.Join(t.TempDir(), "firecracker-v1.16.2")
	writeFile(t, vmm, "the new build")

	sum := sha256.Sum256([]byte("the new build"))
	digest := "sha256:" + hex.EncodeToString(sum[:])

	if drift, err := StrandedByVMM(dir, vmm); err != nil || len(drift.Held) != 0 || len(drift.Stranded) != 0 {
		t.Fatalf("nothing held = %+v, %v, want none", drift, err)
	}

	writeHeld(t, dir, theWorkspaceID, theSuspension, compatibility{VMM: digest}, nil)

	if drift, err := StrandedByVMM(dir, vmm); err != nil || len(drift.Held) != 1 || len(drift.Stranded) != 0 {
		t.Fatalf("one captured under this build = %+v, %v, want held and none stranded", drift, err)
	}

	writeHeld(t, dir, otherWorkspace, theSuspension, compatibility{VMM: "sha256:old"}, nil)

	drift, err := StrandedByVMM(dir, vmm)
	if err != nil || len(drift.Held) != 2 || len(drift.Stranded) != 1 || drift.Stranded[0].Workspace != otherWorkspace {
		t.Fatalf("one under another build = %+v, %v, want it alone stranded", drift, err)
	}

	if why := drift.Why[0]; !strings.Contains(why, "sha256:old") || !strings.Contains(why, digest) {
		t.Errorf("why = %q, want both builds named", why)
	}

	if _, err := StrandedByVMM(dir, filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Error("a binary that cannot be read judged, want could-not-tell")
	}
}

// A HOST'S HELD SUSPENSIONS ARE JUDGED AS A RESUME'S ADMISSION JUDGES ONE (#514 (e)): one captured on
// this host as it is now is not stranded; one whose host kernel this host no longer boots is, named by
// the field.
func TestAHeldSuspensionIsStrandedByTheHostARestoreWouldRefuse(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.generationsDir = t.TempDir()

	here, err := h.p.hostCompatibility("sha256:guest")
	if err != nil {
		t.Fatal(err)
	}

	writeHeld(t, h.p.generationsDir, theWorkspaceID, theSuspension, here, nil)

	if drift, err := h.p.HeldDrift(); err != nil || len(drift.Held) != 1 || len(drift.Stranded) != 0 {
		t.Fatalf("one captured here = %+v, %v, want held and none stranded", drift, err)
	}

	before := here
	before.HostKernel = "6.1.0 #1"
	writeHeld(t, h.p.generationsDir, otherWorkspace, theSuspension, before, nil)

	drift, err := h.p.HeldDrift()
	if err != nil || len(drift.Stranded) != 1 || drift.Stranded[0].Workspace != otherWorkspace ||
		!strings.Contains(drift.Why[0], "the host kernel") {
		t.Fatalf("one captured under another kernel = %+v, %v, want it stranded by the host kernel", drift, err)
	}
}
