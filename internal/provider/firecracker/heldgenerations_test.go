package firecracker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/provider"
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
// an empty directory with no record holds nothing; anything the reader cannot read whole, and a capture
// in flight, is an error.
func TestANodeHoldsASuspensionUntilItsResumeWokeItsGuest(t *testing.T) {
	t.Parallel()

	if held, err := HeldGenerations(filepath.Join(t.TempDir(), "absent"), nil); err != nil || len(held) != 0 {
		t.Fatalf("no generations directory = %v, %v, want none held", held, err)
	}

	notADir := filepath.Join(t.TempDir(), "generations")
	writeFile(t, notADir, "x")

	if held, err := HeldGenerations(notADir, nil); err == nil {
		t.Fatalf("a generations path that cannot be listed = %v and no error, want could-not-tell", held)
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

	held, err := HeldGenerations(dir, nil)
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

	// EACH SPOIL BREAKS EXACTLY ONE THING beside a whole record of the same names, so each guard is
	// the only one that refuses it, named by its words.
	whole := func(t *testing.T, dir string) string {
		t.Helper()
		writeHeld(t, dir, theWorkspaceID, theSuspension, host, nil)

		return filepath.Join(dir, theWorkspaceID, theSuspension)
	}

	record := func(workspace, generation, tail string) string {
		return `{"format":1,"workspace":"` + workspace + `","generation":"` + generation + `","host":{}` + tail
	}

	for name, tc := range map[string]struct {
		spoil func(t *testing.T, dir string)
		says  string
	}{
		"a record with a field billet does not write": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationRecordFile), record(theWorkspaceID, theSuspension,
				`,"extra":1}`))
		}, "record is not one billet writes"},
		"a record of another format": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationRecordFile), strings.Replace(
				record(theWorkspaceID, theSuspension, `}`), `"format":1`, `"format":2`, 1))
		}, "record is not one billet writes"},
		"a record naming another workspace": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationRecordFile), record(otherWorkspace, theSuspension, `}`))
		}, "record is not one billet writes"},
		"a record naming another generation": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationRecordFile), record(theWorkspaceID, otherSuspension, `}`))
		}, "record is not one billet writes"},
		"a record with something after it": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationRecordFile), record(theWorkspaceID, theSuspension,
				`}]`))
		}, "record is not one billet writes"},
		"a claim with a field billet does not write": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationClaimFile), `{"instance":"`+
				provider.InstanceName(thirdSuspension)+`","phase":"woken","extra":1}`)
		}, "claim is not one billet writes"},
		"a claim with something after it": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationClaimFile), `{"instance":"`+
				provider.InstanceName(thirdSuspension)+`","phase":"woken"}]`)
		}, "claim is not one billet writes"},
		"a claim of a phase billet does not write": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(whole(t, dir), generationClaimFile), `{"instance":"`+
				provider.InstanceName(thirdSuspension)+`","phase":"done"}`)
		}, "claim is not one billet writes"},
		"a stray file": {func(t *testing.T, dir string) {
			t.Helper()
			whole(t, dir)
			writeFile(t, filepath.Join(dir, theSuspension), "x")
		}, "which billet does not write"},
		"a directory not named as a workspace": {func(t *testing.T, dir string) {
			t.Helper()
			whole(t, dir)
			if err := os.MkdirAll(filepath.Join(dir, "lost+found"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, "which billet does not write"},
		"a stray file among a workspace's generations": {func(t *testing.T, dir string) {
			t.Helper()
			writeFile(t, filepath.Join(filepath.Dir(whole(t, dir)), otherSuspension), "x")
		}, "which billet does not write"},
		"a directory among a workspace's generations not named as one": {func(t *testing.T, dir string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Join(filepath.Dir(whole(t, dir)), "tmp"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, "which billet does not write"},
		"a record that is a link": {func(t *testing.T, dir string) {
			t.Helper()
			// THE LINK'S TARGET IS A WHOLE RECORD OF THESE VERY NAMES, outside the directory, so only
			// the refusal to follow a link refuses it.
			elsewhere := t.TempDir()
			writeHeld(t, elsewhere, theWorkspaceID, theSuspension, host, nil)
			gen := filepath.Join(dir, theWorkspaceID, theSuspension)
			if err := os.MkdirAll(gen, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(elsewhere, theWorkspaceID, theSuspension, generationRecordFile),
				filepath.Join(gen, generationRecordFile)); err != nil {
				t.Fatal(err)
			}
		}, "read generation " + theSuspension + "'s record"},
		"a claim that is a link": {func(t *testing.T, dir string) {
			t.Helper()
			elsewhere := filepath.Join(t.TempDir(), generationClaimFile)
			writeFile(t, elsewhere, `{"instance":"`+provider.InstanceName(thirdSuspension)+`","phase":"woken"}`)
			if err := os.Symlink(elsewhere, filepath.Join(whole(t, dir), generationClaimFile)); err != nil {
				t.Fatal(err)
			}
		}, "read generation " + theSuspension + "'s claim"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			tc.spoil(t, dir)

			held, err := HeldGenerations(dir, nil)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("held %v, error %v, want could-not-tell saying %q", held, err, tc.says)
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

	if drift, err := StrandedByVMM(dir, "", vmm); err != nil || len(drift.Held) != 0 || len(drift.Stranded) != 0 {
		t.Fatalf("nothing held = %+v, %v, want none", drift, err)
	}

	writeHeld(t, dir, theWorkspaceID, theSuspension, compatibility{VMM: digest}, nil)

	if drift, err := StrandedByVMM(dir, "", vmm); err != nil || len(drift.Held) != 1 || len(drift.Stranded) != 0 {
		t.Fatalf("one captured under this build = %+v, %v, want held and none stranded", drift, err)
	}

	writeHeld(t, dir, otherWorkspace, theSuspension, compatibility{VMM: "sha256:old"}, nil)

	drift, err := StrandedByVMM(dir, "", vmm)
	if err != nil || len(drift.Held) != 2 || len(drift.Stranded) != 1 || drift.Stranded[0].Workspace != otherWorkspace {
		t.Fatalf("one under another build = %+v, %v, want it alone stranded", drift, err)
	}

	if why := drift.Why[0]; !strings.Contains(why, "sha256:old") || !strings.Contains(why, digest) {
		t.Errorf("why = %q, want both builds named", why)
	}

	if _, err := StrandedByVMM(dir, "", filepath.Join(t.TempDir(), "absent")); err == nil {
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
	if err != nil || len(drift.Held) != 2 || len(drift.Stranded) != 1 || drift.Stranded[0].Workspace != otherWorkspace ||
		!strings.Contains(drift.Why[0], "the host kernel") {
		t.Fatalf("one captured under another kernel = %+v, %v, want it stranded by the host kernel", drift, err)
	}

	// EVERY FIELD A RESUME'S ADMISSION READS, NOT THE KERNEL ALONE: one differing only in its Firecracker
	// build, and one only in its CPU.
	for name, differ := range map[string]func(c *compatibility){
		"the Firecracker build": func(c *compatibility) { c.VMM = "sha256:another" },
		"the CPU":               func(c *compatibility) { c.CPU = "AuthenticAMD 25/1/1 0x1" },
	} {
		dir := t.TempDir()
		h.p.generationsDir = dir

		other := here
		differ(&other)
		writeHeld(t, dir, theWorkspaceID, theSuspension, here, nil)
		writeHeld(t, dir, otherWorkspace, theSuspension, other, nil)

		drift, err := h.p.HeldDrift()
		if err != nil || len(drift.Held) != 2 || len(drift.Stranded) != 1 || drift.Stranded[0].Workspace != otherWorkspace ||
			!strings.Contains(drift.Why[0], name) {
			t.Errorf("one differing in %s = %+v, %v, want it alone stranded by it", name, drift, err)
		}
	}
}

// writeJail writes a jail's resource record under base, as a launch and a suspension leave it.
func writeJail(t *testing.T, base, execName, id string, res resources) {
	t.Helper()

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}

	writeFile(t, jail{base: base, execName: execName, id: id}.resourceFile(), string(raw))
}

// A SUSPENSION IS IN FLIGHT WHILE A JAIL RECORDS IT, AND ONLY THEN (#514 (e)): one still being captured
// holds its host whatever its directory holds yet, an empty one included, and is could-not-tell; what an
// undone or torn-down suspension left with no jail behind it holds nothing, so it never holds a host for
// ever; a jail record that cannot be read is an error; a directory the jailer did not make, and a name
// that is not billet's, are not read.
func TestASuspensionIsInFlightOnlyWhileAJailRecordsIt(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dir := t.TempDir()
	host := compatibility{VMM: "sha256:vmm"}

	if inFlight, err := SuspensionsInFlight(""); err != nil || len(inFlight) != 0 {
		t.Fatalf("no chroot base = %v, %v, want none", inFlight, err)
	}

	if inFlight, err := SuspensionsInFlight(filepath.Join(base, "absent")); err != nil || len(inFlight) != 0 {
		t.Fatalf("a base that is not there = %v, %v, want none", inFlight, err)
	}

	writeJail(t, base, "firecracker-v1.16.1", provider.InstanceName(thirdSuspension), resources{
		Suspend: &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendBegun}})
	writeJail(t, base, "firecracker-v1.16.2", provider.InstanceName(otherSuspension), resources{})
	writeFile(t, filepath.Join(base, "firecracker-v1.16.1", "not-billets", "billet-resources"), "not json")
	writeFile(t, filepath.Join(base, "other", provider.InstanceName(otherSuspension), "billet-resources"), "not json")

	// A JAIL MID-LAUNCH, its directory made and no record yet, is not suspending.
	if err := os.MkdirAll(filepath.Join(base, "firecracker-v1.16.2", provider.InstanceName(otherWorkspace)), 0o700); err != nil {
		t.Fatal(err)
	}

	inFlight, err := SuspensionsInFlight(base)
	if err != nil || len(inFlight) != 1 || inFlight[theWorkspaceID+"/"+theSuspension] != provider.InstanceName(thirdSuspension) {
		t.Fatalf("in flight = %v, %v, want the one suspension a jail records", inFlight, err)
	}

	// IN FLIGHT AND EMPTY: the capture has written nothing yet, and still holds.
	if err := os.MkdirAll(filepath.Join(dir, theWorkspaceID, theSuspension), 0o700); err != nil {
		t.Fatal(err)
	}

	// LEFT BEHIND: a torn-down suspension's files, with no jail recording it.
	writeFile(t, filepath.Join(dir, otherWorkspace, otherSuspension, ".state.sealed.partial"), "x")
	writeFile(t, filepath.Join(dir, otherWorkspace, otherSuspension, "ended.json"), "{}")

	if held, err := HeldGenerations(dir, inFlight); err == nil || !strings.Contains(err.Error(), "is being captured") ||
		!strings.Contains(err.Error(), theWorkspaceID) || !strings.Contains(err.Error(), provider.InstanceName(thirdSuspension)) {
		t.Errorf("a suspension a jail records with no record yet = %v, %v, want could-not-tell", held, err)
	}

	if err := os.Remove(filepath.Join(dir, theWorkspaceID, theSuspension)); err != nil {
		t.Fatal(err)
	}

	if held, err := HeldGenerations(dir, inFlight); err != nil || len(held) != 0 {
		t.Errorf("what a torn-down suspension left = %v, %v, want none held", held, err)
	}

	// A COMPLETE ONE A JAIL STILL RECORDS IS JUDGED BY ITS RECORD.
	writeHeld(t, dir, theWorkspaceID, theSuspension, host, nil)

	if held, err := HeldGenerations(dir, inFlight); err != nil || len(held) != 1 {
		t.Errorf("a complete suspension a jail still records = %v, %v, want it held by its record", held, err)
	}

	for name, record := range map[string]string{
		"a record that is not JSON":                    "not json",
		"a field this billet does not write":           `{"a_later_field":1}`,
		"a suspension billet would not write":          `{"suspend":{}}`,
		"a suspension of a phase billet does not know": `{"suspend":{"workspace":"` + theWorkspaceID + `","generation":"` + theSuspension + `","phase":"later"}}`,
	} {
		bad := t.TempDir()
		writeFile(t, filepath.Join(bad, "firecracker-v1.16.2", provider.InstanceName(otherSuspension), "billet-resources"),
			record)

		if inFlight, err := SuspensionsInFlight(bad); err == nil {
			t.Errorf("%s = %v and no error, want could-not-tell", name, inFlight)
		}
	}

	// A FILE WHERE THE JAILER MAKES DIRECTORIES is not read: no exec dir and no jail is a file.
	files := t.TempDir()
	writeFile(t, filepath.Join(files, "firecracker-v1.16.2"), "not json")
	writeFile(t, filepath.Join(files, "firecracker-v1.16.1", provider.InstanceName(otherSuspension)), "not json")

	if inFlight, err := SuspensionsInFlight(files); err != nil || len(inFlight) != 0 {
		t.Errorf("files where the jailer makes directories = %v, %v, want none", inFlight, err)
	}

	// STRANDEDBYVMM READS THE JAILS IT IS GIVEN: an empty generation a jail records is could-not-tell,
	// not a node with nothing held.
	vmm := filepath.Join(t.TempDir(), "firecracker")
	writeFile(t, vmm, "a build")

	if err := os.MkdirAll(filepath.Join(dir, theWorkspaceID, theNextGeneration), 0o700); err != nil {
		t.Fatal(err)
	}

	writeJail(t, base, "firecracker-v1.16.1", provider.InstanceName(thirdSuspension), resources{
		Suspend: &suspendRecord{Workspace: theWorkspaceID, Generation: theNextGeneration, Phase: suspendBegun}})

	if drift, err := StrandedByVMM(dir, base, vmm); err == nil || !strings.Contains(err.Error(), "is being captured") {
		t.Errorf("StrandedByVMM over a capture its jail records = %+v, %v, want could-not-tell", drift, err)
	}

	// AND SO DOES HELDDRIFT, from its own chroot base.
	h := newHarness(t)
	h.p.generationsDir = dir
	h.p.cfg.ChrootBase = base

	if drift, err := h.p.HeldDrift(); err == nil || !strings.Contains(err.Error(), "is being captured") {
		t.Errorf("HeldDrift over a capture its jail records = %+v, %v, want could-not-tell", drift, err)
	}
}
