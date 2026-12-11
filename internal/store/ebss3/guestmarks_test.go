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

	"github.com/billet-dev/billet/deploy"
	"github.com/billet-dev/billet/internal/config"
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
		t.Fatalf("a volume this process had udev read again was read again: %v", disks.retriggered)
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

	t.Run("a mark EC2 cannot answer for is kept, and said", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, attach, _ := localTestStore(t, &now)
		markAt(t, s, "vol-0unknown", old)
		attach.attachmentErr = errors.New("RequestLimitExceeded")

		if _, err := s.SweepAttachments(t.Context()); err == nil || !strings.Contains(err.Error(), "RequestLimitExceeded") {
			t.Fatalf("the sweep answered %v, want EC2's failure said", err)
		}
		if !markExists(t, s, "vol-0unknown") {
			t.Fatal("a mark was removed on an answer EC2 never gave")
		}
	})

	t.Run("a mark whose device is still here is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, _, disks := localTestStore(t, &now)
		markAt(t, s, "vol-0unplugging", old)
		disks.present["vol-0unplugging"] = true

		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !markExists(t, s, "vol-0unplugging") {
			t.Fatal("the mark of a volume the kernel still shows was removed on EC2's word alone")
		}
	})

	t.Run("a mark of a volume EC2 says is here is kept", func(t *testing.T) {
		t.Parallel()
		now := now
		s, _, attach, disks := localTestStore(t, &now)
		markAt(t, s, "vol-0lagging", old)
		// LISTED NOWHERE, AS A LISTING READ TOO SOON, but attached here by its own record,
		// and its device not here yet, so EC2's word alone keeps the mark.
		attach.on["vol-0lagging"] = volumeAttachment{Instance: testInstance, State: "attaching"}
		disks.hidden["vol-0lagging"] = true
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
	// ONE QUESTION A VOLUME THE LISTING NAMED UNMARKED, never one a volume of a host's
	// worth of attachments.
	if !slices.Equal(attach.describedOne, []string{"vol-0bare"}) {
		t.Fatalf("EC2 was asked about %v, want only the unmarked volume", attach.describedOne)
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

// THE RULE READS THE DIRECTORY THE STORE MARKS IN, beneath the state directory such a
// node must have, or a mark keeps nothing from the host's udev.
func TestTheRuleNamesTheMarkDirectory(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ path, want string }{
		{"../../../deploy/billet-guest-disks.rules", "test -e " + GuestVolumesDir + "/$$1"},
		{"../../../ansible_collections/junioryono/billet/roles/host/templates/guest-disks.rules.j2",
			"test -e " + GuestVolumesDir + "/$$1"},
	} {
		body, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), tc.want) {
			t.Errorf("%s does not say %q", tc.path, tc.want)
		}
	}
	if filepath.Dir(GuestVolumesDir) != config.FirecrackerEBSS3StateDir {
		t.Errorf("%s is not beneath the state directory such a node must have", GuestVolumesDir)
	}
}

// A FAILED ATTACH'S CLEANUP KEEPS THE MARK: its one read saying the volume is attached to
// nothing may lag an attach EC2 took but never answered, which would then land unmarked.
func TestAFailedAttachsCleanupKeepsTheMark(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)
	attach.attachErr = &awsAPIError{Code: "InternalError", Status: 500, message: "We encountered an internal error"}

	if _, err := s.Create(t.Context(), "sticky/a", 1<<30); err == nil {
		t.Fatal("an attach EC2 failed was handed over")
	}
	marked, err := s.marks.marked()
	if err != nil {
		t.Fatal(err)
	}
	if len(marked) != 1 {
		t.Fatalf("a failed attach's cleanup left marks %v, want the one it wrote kept for the sweep", marked)
	}
}

// A PROCESS HAS UDEV READ EVERY MARKED ATTACHED VOLUME AGAIN ONCE, since one marked while
// the host had no rule was probed then; a volume read again is not read again.
func TestAProcesssFirstSweepReplaysEveryMarkedVolume(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now, "vol-0held")
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}
	markAt(t, s, "vol-0held", now.Add(-time.Hour))

	for pass, want := range [][]string{{"/dev/nvme-vol-0held"}, nil} {
		disks.retriggered = nil
		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(disks.retriggered, want) {
			t.Fatalf("sweep %d had udev read %v again, want %v", pass+1, disks.retriggered, want)
		}
	}
}

// BILLET CHECK ASKS EC2 AGAIN BEFORE IT NAMES A VOLUME: one the listing named whose detach
// finished, its mark gone, between the listing and the marks' read is not attached here.
func TestAVolumeDetachedBetweenTheReadsIsNotUnmarked(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)
	attach.on["vol-0here"] = volumeAttachment{Instance: testInstance, State: "attached"}

	unmarked, err := unmarkedOn(t.Context(), listingAlso{attach, "vol-0leaving"}, s.marks, testInstance)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(unmarked, []string{"vol-0here"}) {
		t.Fatalf("unmarked attachments are %v, want only the one EC2 still says is here", unmarked)
	}

	attach.attachmentErr = errors.New("RequestLimitExceeded")
	if _, err := unmarkedOn(t.Context(), listingAlso{attach, "vol-0leaving"}, s.marks, testInstance); err == nil {
		t.Fatal("a volume EC2 could not be asked about again was answered for")
	}
}

// listingAlso lists one more volume attached than EC2 describes, as a listing read before
// its detach finished.
type listingAlso struct {
	*fakeAttach
	extra string
}

func (l listingAlso) AttachedTo(ctx context.Context, instance string) (map[string]time.Time, error) {
	out, err := l.fakeAttach.AttachedTo(ctx, instance)
	if err != nil {
		return nil, err
	}
	out[l.extra] = time.Time{}

	return out, nil
}

// A DETACH SEEN TO FINISH KEEPS THE MARK WHILE THE KERNEL STILL SHOWS THE DEVICE, whose
// hot-unplug may trail EC2's word; the sweep removes it once both say it is gone.
func TestADetachedVolumesMarkWaitsForItsDeviceToGo(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, _, disks := localTestStore(t, &now)

	volume, err := s.Create(t.Context(), "sticky/a", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	disks.present[volume.Handle] = true

	if err := s.Discard(t.Context(), volume); err != nil {
		t.Fatal(err)
	}
	if !markExists(t, s, volume.Handle) {
		t.Fatal("a volume whose device is still here lost its mark")
	}

	// ONCE THE DEVICE IS GONE, the sweep removes the mark EC2 and the kernel both say is stale.
	delete(disks.present, volume.Handle)
	if err := os.Chtimes(filepath.Join(s.marks.dir, serialOf(volume.Handle)), now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SweepAttachments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if markExists(t, s, volume.Handle) {
		t.Fatal("the mark of a volume EC2 and the kernel both say is gone was kept")
	}
}

// WITHOUT A RULE THAT READS THE MARKS, NOTHING IS READ AGAIN: a change event would have udev
// probe what the guest writes now. The volume is still marked, the sweep says why, and once
// the rule is there the volume is read again.
func TestNoVolumeIsReadAgainWithoutTheRule(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now, "vol-0held")
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}

	for name, rule := range map[string]func() (bool, error){
		"no rule":                    func() (bool, error) { return false, nil },
		"a rule that cannot be read": func() (bool, error) { return false, errors.New("permission denied") },
	} {
		s.rule = rule
		if _, err := s.SweepAttachments(t.Context()); err == nil || !strings.Contains(err.Error(), "none was read again") {
			t.Fatalf("%s: the sweep answered %v, want it to say no volume was read again", name, err)
		}
		if len(disks.retriggered) != 0 {
			t.Fatalf("%s: udev was made to read %v again with no rule reading the marks", name, disks.retriggered)
		}
		if !markExists(t, s, "vol-0held") {
			t.Fatalf("%s: an attached volume was left unmarked", name)
		}
	}

	s.rule = func() (bool, error) { return true, nil }
	if _, err := s.SweepAttachments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(disks.retriggered, []string{"/dev/nvme-vol-0held"}) {
		t.Fatalf("once the rule was there, udev read %v again, want the marked volume", disks.retriggered)
	}
}

// A REPLAY THAT FAILED IS ASKED AGAIN by the next sweep; one that was carried out is not.
func TestAFailedReplayIsAskedAgain(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now, "vol-0held")
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}
	disks.retriggerErr = errors.New("write uevent: permission denied")

	if _, err := s.SweepAttachments(t.Context()); err == nil {
		t.Fatal("a replay that failed was not said")
	}
	disks.retriggerErr, disks.retriggered = nil, nil
	for pass, want := range [][]string{{"/dev/nvme-vol-0held"}, nil} {
		if _, err := s.SweepAttachments(t.Context()); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(disks.retriggered, want) {
			t.Fatalf("sweep %d after the failure read %v again, want %v", pass+1, disks.retriggered, want)
		}
		disks.retriggered = nil
	}
}

// THE MARKS ARE RECONCILED WHATEVER THE SESSIONS' READ SAID, which they do not depend on.
func TestAFailedSessionsReadStillMarks(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now)
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}
	s.sessions = func() (func(string) bool, error) { return nil, errors.New("ledger closed") }

	if _, err := s.SweepAttachments(t.Context()); err == nil || !strings.Contains(err.Error(), "ledger closed") {
		t.Fatalf("the sweep answered %v, want the sessions' failure said", err)
	}
	if !markExists(t, s, "vol-0held") {
		t.Fatal("a sessions read that failed left an attached volume unmarked")
	}
}

// THE RULE UDEV READS IS THE FIRST THAT EXISTS, and reads the marks only when it is the shipped
// rule whole: one with the EBS line commented, under another guard, or alone reads nothing; a
// mask reads nothing; one that cannot be read is an error, never no.
func TestRuleReadsMarksReadsTheRuleUdevReads(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	at := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		return path
	}
	shipped := deploy.GuestDisksRules
	if !strings.Contains(shipped, "test -e "+GuestVolumesDir+"/$$1") {
		t.Fatal("the shipped rule reads no marks")
	}
	reads, old := at("reads", shipped), at("old", strings.Replace(shipped, `KERNEL=="nvme*"`, `# KERNEL=="nvme*"`, 1))
	guarded := at("guarded", strings.Replace(shipped, `KERNEL=="nvme*"`, `KERNEL=="sd*"`, 1))
	alone := at("alone", "KERNEL==\"nvme*\", PROGRAM==\"/bin/sh -c 'test -e "+GuestVolumesDir+"/$$1' x\"\n")
	masked := filepath.Join(dir, "masked")
	if err := os.Symlink(os.DevNull, masked); err != nil {
		t.Fatal(err)
	}
	unreadable := at("unreadable", shipped)
	if err := os.Chmod(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")

	for name, tc := range map[string]struct {
		paths []string
		want  bool
		path  string
		err   bool
	}{
		"the first that exists reads":     {[]string{missing, reads, old}, true, reads, false},
		"an earlier old one overrides":    {[]string{old, reads}, false, old, false},
		"a line under another guard":      {[]string{guarded}, false, guarded, false},
		"the EBS line alone reads nought": {[]string{alone}, false, alone, false},
		"a mask reads nothing":            {[]string{masked, reads}, false, masked, false},
		"none at all":                     {[]string{missing}, false, "", false},
		"one that cannot be read":         {[]string{unreadable, reads}, false, unreadable, true},
		"the package's rule":              {[]string{"../../../deploy/billet-guest-disks.rules"}, true, "../../../deploy/billet-guest-disks.rules", false},
		"the role's rule": {[]string{"../../../ansible_collections/junioryono/billet/roles/host/templates/guest-disks.rules.j2"},
			true, "../../../ansible_collections/junioryono/billet/roles/host/templates/guest-disks.rules.j2", false},
	} {
		if name == "one that cannot be read" && os.Geteuid() == 0 {
			continue
		}
		got, path, err := RuleReadsMarks(tc.paths)
		if got != tc.want || path != tc.path || (err != nil) != tc.err {
			t.Errorf("%s: RuleReadsMarks = %v, %q, %v; want %v, %q, error %v", name, got, path, err, tc.want, tc.path, tc.err)
		}
	}
}

// A RULE THAT CHANGED A MOMENT AGO IS COULD-NOT-TELL: udevd may not have read it yet, and a
// change event sent under the rules it replaced has udev probe what the guest writes.
func TestARuleJustWrittenIsNotYetBelieved(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "rule")
	if err := os.WriteFile(path, []byte(deploy.GuestDisksRules), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if reads, err := ruleReadsMarksSettled([]string{path}, info.ModTime().Add(time.Second)); reads || err == nil {
		t.Fatalf("a rule written a second ago answered %v, %v", reads, err)
	}
	if reads, err := ruleReadsMarksSettled([]string{path}, info.ModTime().Add(guestDisksRuleSettle)); !reads || err != nil {
		t.Fatalf("a rule standing since answered %v, %v", reads, err)
	}
}

// A VOLUME ATTACHED UNDER A RULE THAT READS ITS MARK IS NOT READ AGAIN: its add event ran
// under the rule already.
func TestAVolumeAttachedUnderTheRuleIsNotReadAgain(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, disks := localTestStore(t, &now)

	volume, err := s.Create(t.Context(), "sticky/a", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	s.sessions = func() (func(string) bool, error) {
		return func(name string) bool { return name == volume.Handle }, nil
	}
	if _, err := s.SweepAttachments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(disks.retriggered) != 0 {
		t.Fatalf("a volume attached under the rule was read again: %v (%v)", disks.retriggered, attach.on)
	}
}

// A MARK LIST THAT CANNOT BE READ STILL MARKS every volume EC2 lists here, and says why.
func TestAMarkListThatCannotBeReadStillMarks(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s, _, attach, _ := localTestStore(t, &now, "vol-0held")
	attach.on["vol-0held"] = volumeAttachment{Instance: testInstance, State: "attached", Attached: now.Add(-time.Hour)}
	if err := os.MkdirAll(s.marks.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// WRITABLE AND SEARCHABLE, NOT READABLE: a mark can be made and stat'd, never listed.
	if err := os.Chmod(s.marks.dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(s.marks.dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	if _, err := s.SweepAttachments(t.Context()); err == nil {
		t.Fatal("a mark list that could not be read was not said")
	}
	if _, err := os.Stat(filepath.Join(s.marks.dir, serialOf("vol-0held"))); err != nil {
		t.Fatalf("a volume EC2 lists here was left unmarked: %v", err)
	}
}
