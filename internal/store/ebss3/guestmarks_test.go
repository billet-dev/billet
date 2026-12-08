package ebss3

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func markExists(t *testing.T, s *Store, volume string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(s.marks.dir, serialOf(volume)))
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrNotExist):
		return false
	default:
		t.Fatal(err)

		return false
	}
}

// markAt writes volume's mark as one made at when.
func markAt(t *testing.T, s *Store, volume string, when time.Time) {
	t.Helper()
	if err := s.marks.mark(volume); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(s.marks.dir, serialOf(volume)), when, when); err != nil {
		t.Fatal(err)
	}
}

// A VOLUME IS MARKED BEFORE EC2 IS ASKED TO ATTACH IT, so the first event udev sends for
// its device finds the mark, and the mark goes once its detach is proved (#1719).
func TestAVolumeIsMarkedBeforeItIsAttachedAndUnmarkedOnceDetached(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)

	volume, err := s.Create(t.Context(), "sticky/a", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if len(attach.asked) == 0 || len(attach.unmarkedAttaches) != 0 {
		t.Fatalf("EC2 was asked %v, and attached %v without a mark", attach.asked, attach.unmarkedAttaches)
	}
	if !markExists(t, s, volume.Handle) {
		t.Fatal("an attached volume carries no mark")
	}

	if err := s.Discard(t.Context(), volume); err != nil {
		t.Fatal(err)
	}
	if markExists(t, s, volume.Handle) {
		t.Fatal("a volume whose detach was proved keeps its mark")
	}
}

// A VOLUME THAT CANNOT BE MARKED IS NEVER ATTACHED.
func TestAVolumeThatCannotBeMarkedIsNeverAttached(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)
	blocker := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.marks = guestMarks{dir: filepath.Join(blocker, "guest-volumes")}

	if _, err := s.Create(t.Context(), "sticky/a", 1<<30); err == nil {
		t.Fatal("a volume that could not be marked was handed over")
	}
	if len(attach.asked) != 0 {
		t.Fatalf("EC2 was asked to attach a volume that carries no mark, under %v", attach.asked)
	}
}

// A DETACH THAT IS NOT PROVED KEEPS THE MARK: the volume may still be on this host.
func TestADetachThatIsNotProvedKeepsTheMark(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now)

	volume, err := s.Create(t.Context(), "sticky/a", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	disks.held[volume.Device] = true

	if err := s.Discard(t.Context(), volume); err == nil {
		t.Fatal("a held volume was discarded")
	}
	if !markExists(t, s, volume.Handle) {
		t.Fatalf("a volume still attached (%v) lost its mark", attach.on[volume.Handle])
	}
}

// THE SWEEP MARKS A VOLUME OF THIS STORE'S ATTACHED HERE WITHOUT ONE, and has udev read
// it again under the mark: one attached before its node marked what it attached.
func TestTheSweepMarksAnAttachedVolumeWithoutAMark(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now, "vol-0held")
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}
	attach.on["vol-0elsewhere"] = volumeAttachment{Instance: "i-0fffffffffffffff0", State: "attached"}

	if _, err := s.SweepAttachments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !markExists(t, s, "vol-0held") {
		t.Fatal("the sweep left an attached volume without a mark")
	}
	if markExists(t, s, "vol-0elsewhere") {
		t.Fatal("the sweep marked a volume attached to another instance")
	}
	if !slices.Equal(disks.retriggered, []string{"/dev/nvme-vol-0held"}) {
		t.Fatalf("udev was asked to read %v again, want the newly marked volume's device", disks.retriggered)
	}

	disks.retriggered = nil
	if _, err := s.SweepAttachments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(disks.retriggered) != 0 {
		t.Fatalf("a volume already marked was read again: %v", disks.retriggered)
	}
}

// A MARK IS REMOVED ONLY ON EC2'S WORD THAT ITS VOLUME IS NOT HERE, once older than a
// volume takes to be listed attached, and never while it is being attached: a mark is
// written before its attach, so one whose attach never happened is the sweep's.
func TestTheSweepRemovesAMarkOnlyOnProof(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)

	t.Run("an old mark whose attach never happened is removed", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, attach, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0never", old)
		markAt(t, s, "vol-0gone", old)
		attach.gone["vol-0gone"] = true

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{"vol-0never", "vol-0gone"} {
			if markExists(t, s, v) {
				t.Errorf("the mark of %s, on no device here, was kept", v)
			}
		}
	})

	t.Run("a young mark is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, _, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0young", now.Add(-time.Minute))

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0young") {
			t.Fatal("a mark younger than an attach takes to be listed was removed")
		}
	})

	t.Run("a mark EC2 cannot answer for is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, attach, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0unknown", old)
		attach.attachmentErr = errors.New("RequestLimitExceeded")

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0unknown") {
			t.Fatal("a mark was removed on an answer EC2 never gave")
		}
	})

	t.Run("a mark of a volume EC2 says is here is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, attach, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0lagging", old)
		// LISTED NOWHERE, AS A LISTING READ TOO SOON, but attached here by its own record.
		attach.on["vol-0lagging"] = volumeAttachment{Instance: testInstance, State: "attaching"}
		s.attach = laggingListing{attach}

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0lagging") {
			t.Fatal("the mark of a volume EC2 says is attached here was removed for its absence from a listing")
		}
	})

	t.Run("a mark being attached is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, _, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0flight", old)
		done := s.queue.attachStarted("vol-0flight")
		defer done()

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0flight") {
			t.Fatal("the mark of a volume being attached was removed")
		}
	})

	t.Run("a mark written again since it was read is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, _, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0again", old)
		markAt(t, s, "vol-0again", old.Add(time.Second))

		if err := s.marks.unmarkStale("vol-0again", old); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0again") {
			t.Fatal("a mark an attach wrote again was removed on the time of the one it replaced")
		}
		if err := s.marks.unmarkStale("vol-0again", old.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if markExists(t, s, "vol-0again") {
			t.Fatal("the mark that was read was kept")
		}
	})
}

// laggingListing lists nothing attached, as an AttachedTo read before EC2 lists an
// attachment it describes.
type laggingListing struct{ *fakeAttach }

func (laggingListing) AttachedTo(_ context.Context, _ string) (map[string]time.Time, error) {
	return map[string]time.Time{}, nil
}

// BILLET CHECK'S QUESTION IS ANSWERED FROM EC2'S LISTING: an attached volume without a
// mark is named, a mark of a volume not attached is not, and a listing that could not be
// read is an error, never none.
func TestUnmarkedAttachmentsAreEC2sAttachedVolumesWithoutAMark(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)
	attach.on["vol-0marked"] = volumeAttachment{Instance: testInstance, State: "attached"}
	attach.on["vol-0bare"] = volumeAttachment{Instance: testInstance, State: "attached"}
	attach.on["vol-0elsewhere"] = volumeAttachment{Instance: "i-0fffffffffffffff0", State: "attached"}
	markAt(t, s, "vol-0marked", now)
	markAt(t, s, "vol-0detached", now)

	unmarked, err := unmarkedOn(t.Context(), attach, s.marks, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(unmarked, []string{"vol-0bare"}) {
		t.Fatalf("unmarked attachments are %v, want only vol-0bare", unmarked)
	}

	attach.attachedToErr = errors.New("UnauthorizedOperation")
	if _, err := unmarkedOn(t.Context(), attach, s.marks, testInstance); err == nil {
		t.Fatal("a listing that could not be read answered none unmarked")
	}

	if _, err := unmarkedOn(t.Context(), newFakeAttach(&now), guestMarks{}, testInstance); !errors.Is(err, errNoMarksDir) {
		t.Fatalf("no mark directory answered %v", err)
	}
}

// A MARK IS NAMED BY THE SERIAL UDEV READS, and only a name that is a volume's serial
// is read back as one.
func TestAMarkIsNamedByTheVolumesSerial(t *testing.T) {
	t.Parallel()

	if got := serialOf("vol-0037520decafda6ab"); got != "vol0037520decafda6ab" {
		t.Fatalf("serialOf = %q", got)
	}
	if v, ok := volumeOf("vol0037520decafda6ab"); !ok || v != "vol-0037520decafda6ab" {
		t.Fatalf("volumeOf = %q, %v", v, ok)
	}
	for _, name := range []string{"vol", "nvme0n1", "vol0a-b", "vol../x", ".vol0abc"} {
		if v, ok := volumeOf(name); ok {
			t.Errorf("volumeOf(%q) = %q, want no volume", name, v)
		}
	}

	var zero guestMarks
	if err := zero.mark("vol-0abc"); !errors.Is(err, errNoMarksDir) {
		t.Fatalf("a store with no mark directory marked into its working directory: %v", err)
	}
}

// RETRIGGER WRITES A CHANGE EVENT to the disk's uevent and its partitions' alone.
func TestSysDisksRetriggerReachesTheDiskAndItsPartitions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	disk := filepath.Join(root, "nvme1n1")
	for _, dir := range []string{disk, filepath.Join(disk, "nvme1n1p1"), filepath.Join(disk, "queue")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(disk, "uevent"),
		filepath.Join(disk, "nvme1n1p1", "uevent"),
		filepath.Join(disk, "nvme1n1p1", "partition"),
		filepath.Join(disk, "queue", "uevent"),
	} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := (sysDisks{root: root}).Retrigger("/dev/nvme1n1"); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{
		filepath.Join(disk, "uevent"):              "change",
		filepath.Join(disk, "nvme1n1p1", "uevent"): "change",
		filepath.Join(disk, "queue", "uevent"):     "",
	} {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != want {
			t.Errorf("%s holds %q, want %q", f, body, want)
		}
	}

	if err := (sysDisks{root: root}).Retrigger("/dev/../etc"); err == nil {
		t.Fatal("a name outside the block devices was written to")
	}
}

// THE RULE READS THE DIRECTORY THE STORE MARKS IN, and the node's units make it, or a
// mark keeps nothing from the host's udev.
func TestTheRuleAndTheUnitsNameTheMarkDirectory(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ path, want string }{
		{"../../../deploy/billet-guest-disks.rules", "test -e " + GuestVolumesDir + "/$$1"},
		{"../../../ansible_collections/junioryono/billet/roles/host/templates/guest-disks.rules.j2",
			"test -e " + GuestVolumesDir + "/$$1"},
		{"../../../deploy/billet-node.service", "StateDirectory=billet/node " + filepath.Base(GuestVolumesDir) + "\n"},
		{"../../../ansible_collections/junioryono/billet/roles/host/templates/billet-node.service.j2",
			"\nStateDirectory=" + filepath.Base(GuestVolumesDir) + "\n"},
	} {
		body, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), tc.want) {
			t.Errorf("%s does not say %q", tc.path, tc.want)
		}
	}
	if filepath.Dir(GuestVolumesDir) != "/var/lib" {
		t.Errorf("%s is not a StateDirectory systemd makes", GuestVolumesDir)
	}
}
