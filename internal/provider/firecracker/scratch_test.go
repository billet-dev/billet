package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/loopdev"
)

// scratchHost is the commands a scratch is made with, answered and recorded: what each was
// asked, with its input, as losetup, dmsetup and mkfs.ext4 would see it, and the mapping's
// node under its device-mapper directory.
type scratchHost struct {
	mu     sync.Mutex
	runs   [][]string
	inputs []string
	// sysBlock is the kernel's table of block devices, where dmsetup create makes a
	// device-mapper device of the mapping's name and remove takes it away.
	sysBlock string
	// loop is what losetup --find answers, and backing the file it lists that loop device as
	// backing; other is a loop device of another file, always listed.
	loop, backing string
	other         string
	// mkfsErr fails the filesystem, removeErr dmsetup's remove (vanish takes the node away
	// with the failure, as a mapping gone meanwhile), and listing replaces losetup's listing.
	mkfsErr   error
	removeErr error
	vanish    bool
	listing   *string
	listErr   error
	// busy, when set, says the mapping is mounted somewhere, which refuses its removal as the
	// kernel's EBUSY does.
	busy func() bool
	// deleted lists the backing file as the kernel does once it is removed; detachErr fails a
	// detach, and detachKeeps answers one and keeps the device, as one something holds is.
	deleted     bool
	detachErr   error
	detachKeeps bool
	// swapped makes the scratch's loop device another file's by the time its detach reads it:
	// its number freed and taken by another attach since the listing (#1845).
	swapped bool
	// backingDev and backingIno are the attached file's identity, as the kernel holds it.
	backingDev, backingIno uint64
}

// keepScratch is a test's record of a scratch: it keeps what makeScratch hands it once the file
// is made, as a caller's jail does.
func keepScratch(s *scratchRecord) func(scratchRecord) error {
	return func(made scratchRecord) error {
		*s = made

		return nil
	}
}

func (s *scratchHost) run(_ context.Context, bin string, args []string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs = append(s.runs, append([]string{bin}, args...))

	switch {
	case bin == losetupBinary && slices.Equal(args[:2], []string{"--find", "--show"}):
		s.backing = args[len(args)-1]

		// THE KERNEL HOLDS THE FILE'S IDENTITY FROM THE ATTACH ON, whatever becomes of its name.
		if info, err := os.Stat(s.backing); err == nil {
			s.backingDev, s.backingIno, _ = loopdev.FileOf(info)
		}

		return []byte(s.loop + "\n"), nil
	case bin == losetupBinary && slices.Contains(args, "--list"):
		if s.listErr != nil {
			return nil, s.listErr
		}

		if s.listing != nil {
			return []byte(*s.listing), nil
		}

		devices := []string{fmt.Sprintf(`{"name":"/dev/loop3","back-file":%q}`, s.other)}
		if s.backing != "" {
			backing := s.backing
			if s.deleted {
				backing += " (deleted)"
			}

			devices = append(devices, fmt.Sprintf(`{"name":%q,"back-file":%q}`, s.loop, backing))
		}

		return []byte(`{"loopdevices":[` + strings.Join(devices, ",") + `]}`), nil
	// A DETACH BY NAME LETS GO OF WHATEVER HOLDS THE NUMBER NOW, as the kernel's does: nothing of
	// billet's asks one (#1845), so a test reading it would see the wrong loop let go.
	case bin == losetupBinary && slices.Contains(args, "--detach"):
		if args[len(args)-1] == s.loop {
			s.backing = ""
		}
	case bin == dmsetupBinary && args[0] == "remove":
		if s.vanish {
			_ = os.RemoveAll(filepath.Join(s.sysBlock, "dm-0"))
		}

		if s.removeErr != nil {
			return nil, s.removeErr
		}

		if s.busy != nil && s.busy() {
			return nil, errors.New("dmsetup: device or resource busy")
		}

		_ = os.RemoveAll(filepath.Join(s.sysBlock, "dm-0"))
	case bin == mkfsExt4Binary:
		return nil, s.mkfsErr
	}

	return nil, nil
}

// detach is the kernel's LOOP_CLR_FD on the descriptor a status was read from: it lets go of loop
// only while match accepts its status, the scratch's loop over the file it was attached to (by
// that file's device and inode) and the other loop over a file of its own; recorded as
// `losetup --detach <loop>`, which the tests read it as.
func (s *scratchHost) detach(loop string, match func(loopdev.Status) bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs = append(s.runs, []string{losetupBinary, "--detach", loop})

	if s.detachErr != nil {
		return false, s.detachErr
	}

	var status loopdev.Status

	switch {
	case loop == s.loop && s.backing != "":
		status = loopdev.Status{Device: s.backingDev, Inode: s.backingIno}
		if s.swapped {
			status.Inode++
		}
	case loop == "/dev/loop3":
		status = loopdev.Status{Device: 1, Inode: 1}
	default:
		return false, nil
	}

	if !match(status) {
		return false, nil
	}

	if loop == s.loop && !s.detachKeeps {
		s.backing = ""
	}

	return true, nil
}

func (s *scratchHost) runInput(_ context.Context, bin string, args []string, input []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runs = append(s.runs, append([]string{bin}, args...))
	s.inputs = append(s.inputs, string(input))

	if bin == dmsetupBinary && args[0] == "create" {
		dir := filepath.Join(s.sysBlock, "dm-0", "dm")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}

		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(args[1]+"\n"), 0o600); err != nil {
			return nil, err
		}
	}

	return nil, nil
}

func (s *scratchHost) asked() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.runs)
}

// index is where a run equal to want is in what was asked, -1 for none.
func (s *scratchHost) index(want ...string) int {
	return slices.IndexFunc(s.asked(), func(run []string) bool { return slices.Equal(run, want) })
}

// lastIndex is index's last.
func (s *scratchHost) lastIndex(want ...string) int {
	runs := s.asked()

	for i := len(runs) - 1; i >= 0; i-- {
		if slices.Equal(runs[i], want) {
			return i
		}
	}

	return -1
}

// scratchHarness is a harness whose scratch is made under t's directories by host.
func scratchHarness(t *testing.T) (*harness, *scratchHost, scratchRecord) {
	t.Helper()

	h := newHarness(t)
	h.p.scratchDir, h.p.mapperDir, h.p.sysBlock = t.TempDir(), t.TempDir(), t.TempDir()

	// ANOTHER DEVICE-MAPPER DEVICE IS ALWAYS THERE, which no scratch's look takes for its own.
	other := filepath.Join(h.p.sysBlock, "dm-9", "dm")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(other, "name"), []byte("billet-pool-thin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	host := &scratchHost{loop: "/dev/loop7", sysBlock: h.p.sysBlock, other: "/var/lib/other/disk.img"}
	h.p.run, h.p.runInput, h.p.detachLoop = host.run, host.runInput, host.detach

	s, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	return h, host, s
}

// scratchTable is the table a 64 MiB scratch on /dev/loop7 is mapped with: its 512-byte
// sectors, the cipher, a 512-bit key, and the loop device.
var scratchTable = regexp.MustCompile(`^0 131072 crypt aes-xts-plain64 ([0-9a-f]{128}) 0 /dev/loop7 0\n$`)

// A SCRATCH IS MADE UNDER ITS COMPUTE'S NAMES, ITS KEY ON dmsetup's STANDARD INPUT ALONE, DRAWN
// AFRESH EACH TIME: the file is sparse at its size, losetup gives it a loop device and shows it,
// the table maps that device by its sectors under a 512-bit key, the filesystem goes on the
// mapping and never the loop device, no argument of any command holds the key, and a failure
// removes what it made.
func TestAScratchIsMadeUnderItsNamesWithItsKeyOnStdinAlone(t *testing.T) {
	t.Parallel()

	h, host, s := scratchHarness(t)

	dir, err := filepath.EvalSymlinks(h.p.scratchDir)
	if err != nil {
		t.Fatal(err)
	}

	if s.Mapper != scratchMapperPrefix+theLease || s.File != filepath.Join(dir, theLease+".img") {
		t.Fatalf("the scratch's names = %+v", s)
	}

	const size = 64 << 20

	// A SIZE OF NO WHOLE SECTORS MAKES NOTHING, its table never asked for.
	if err := h.p.makeScratch(t.Context(), s, size+100, keepScratch(&s)); err == nil {
		t.Fatal("a scratch of a size in no whole sectors was made")
	}

	if _, err := os.Stat(s.File); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused size left the scratch file: %v", err)
	}

	mapper := filepath.Join(h.p.mapperDir, s.Mapper)
	mapped := filepath.Join(h.p.sysBlock, "dm-0")

	var keys []string

	for range 2 {
		if err := h.p.makeScratch(t.Context(), s, size, keepScratch(&s)); err != nil {
			t.Fatalf("makeScratch: %v", err)
		}

		info, err := os.Stat(s.File)
		if err != nil || info.Size() != size || info.Mode().Perm() != 0o600 {
			t.Fatalf("the scratch file = %v, %v", info, err)
		}

		host.mu.Lock()
		input := host.inputs[len(host.inputs)-1]
		host.mu.Unlock()

		m := scratchTable.FindStringSubmatch(input)
		if m == nil {
			t.Fatalf("dmsetup was given a table of %d bytes that is not the scratch's", len(input))
		}

		keys = append(keys, m[1])
	}

	if keys[0] == keys[1] {
		t.Error("two scratches were made under the same key")
	}

	for _, want := range [][]string{
		{losetupBinary, "--find", "--show", s.File},
		{dmsetupBinary, "create", s.Mapper},
		{mkfsExt4Binary, "-q", "-F", "-m", "0", "-N", "16", "-O", "^has_journal,^resize_inode", "-E",
			"lazy_itable_init=1,nodiscard", mapper},
	} {
		if host.index(want...) < 0 {
			t.Errorf("the scratch was never made with %v", want)
		}
	}

	for _, run := range host.asked() {
		for _, arg := range run {
			for _, key := range keys {
				if strings.Contains(arg, key) {
					t.Fatalf("the key is in an argument of %v", run[0])
				}
			}
		}
	}

	host.mu.Lock()
	host.mkfsErr = errors.New("mkfs.ext4: no space")
	host.mu.Unlock()

	if err := h.p.makeScratch(t.Context(), s, size, keepScratch(&s)); err == nil {
		t.Fatal("a scratch whose filesystem failed was made")
	}

	// UNDONE BY THE FAILURE ITSELF: the find in the failing call set its backing again.
	host.mu.Lock()
	backing := host.backing
	host.mu.Unlock()

	if backing != "" {
		t.Error("a failed scratch's loop device was not detached")
	}

	if _, err := os.Stat(s.File); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed scratch left its file: %v", err)
	}

	if _, err := os.Stat(mapped); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed scratch left its mapping: %v", err)
	}
}

// A SCRATCH IS REMOVED BY ITS NAMES AND ONLY THEM, ITS MAPPING BEFORE ITS LOOP DEVICE: another
// file's loop device is never detached, a mapping gone while its removal failed is gone, and a
// listing of the loop devices that cannot be read, or a mapping that will not go, keeps the rest.
func TestAScratchIsRemovedByItsNamesAlone(t *testing.T) {
	t.Parallel()

	h, host, s := scratchHarness(t)

	if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatal(err)
	}

	if err := h.p.removeScratch(t.Context(), s); err != nil {
		t.Fatalf("removeScratch: %v", err)
	}

	remove := host.lastIndex(dmsetupBinary, "remove", "--retry", s.Mapper)
	detach := host.lastIndex(losetupBinary, "--detach", "/dev/loop7")

	if remove < 0 || detach < 0 || remove > detach {
		t.Errorf("the mapping's removal is at %d and the loop device's detach at %d, want the mapping first", remove,
			detach)
	}

	if host.index(losetupBinary, "--detach", "/dev/loop3") >= 0 {
		t.Error("another file's loop device was detached")
	}

	if host.index(losetupBinary, "--list", "--json", "--output", "NAME,BACK-FILE") < 0 {
		t.Error("the loop devices were never listed with their backing files")
	}

	// A MAPPING THAT WOULD NOT GO KEEPS THE REST; ONE GONE WHILE ITS REMOVAL FAILED IS GONE.
	if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatal(err)
	}

	host.mu.Lock()
	host.removeErr = errors.New("dmsetup: device is busy")
	host.mu.Unlock()

	if err := h.p.removeScratch(t.Context(), s); err == nil {
		t.Error("a scratch whose mapping would not go was removed")
	}

	if _, err := os.Stat(s.File); err != nil {
		t.Errorf("a scratch whose mapping would not go lost its file: %v", err)
	}

	host.mu.Lock()
	host.vanish = true
	host.mu.Unlock()

	if err := h.p.removeScratch(t.Context(), s); err != nil {
		t.Errorf("a mapping gone while its removal failed = %v, want it gone", err)
	}

	for name, set := range map[string]func(){
		"a listing that failed": func() { host.listErr = errors.New("losetup: permission denied") },
		"a listing that is not": func() { listing := "not json"; host.listing = &listing },
		"a listing of nothing":  func() { listing := `{"loopdevices":null}`; host.listing = &listing },
		"a device that is not":  func() { listing := `{"loopdevices":[{"name":"/dev/sda","back-file":"x"}]}`; host.listing = &listing },
		"a device with a suffix": func() {
			listing := `{"loopdevices":[{"name":"/dev/loop7p1","back-file":"x"}]}`
			host.listing = &listing
		},
	} {
		host.mu.Lock()
		host.listErr, host.listing, host.removeErr, host.vanish = nil, nil, nil, false
		set()
		host.mu.Unlock()

		if err := os.WriteFile(s.File, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		if err := h.p.removeScratch(t.Context(), s); err == nil {
			t.Errorf("%s: the scratch was removed", name)
		}

		if _, err := os.Stat(s.File); err != nil {
			t.Errorf("%s: the scratch's file went: %v", name, err)
		}
	}
}

// A HOST MAKES A SCRATCH ONLY WITH EVERYTHING IT NEEDS, AND SAYS WHAT IS MISSING.
func TestAScratchIsReadyOnlyWithEverythingItNeeds(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	if err := h.p.ScratchReady(); err == nil {
		t.Error("a node with no scratch directory was ready")
	}

	h.p.scratchDir = t.TempDir()
	h.p.dmCrypt = t.TempDir()
	h.p.lookPath = func(bin string) (string, error) { return "/usr/sbin/" + bin, nil }

	if err := h.p.ScratchReady(); err != nil {
		t.Errorf("a node with everything = %v", err)
	}

	for _, missing := range []string{dmsetupBinary, losetupBinary, mkfsExt4Binary} {
		h.p.lookPath = func(bin string) (string, error) {
			if bin == missing {
				return "", &exec.Error{Name: bin, Err: exec.ErrNotFound}
			}

			return "/usr/sbin/" + bin, nil
		}

		if err := h.p.ScratchReady(); err == nil || !strings.Contains(err.Error(), "without "+missing) {
			t.Errorf("a node without %s = %v, want it named", missing, err)
		}

		// A LOOK THAT FAILED OTHERWISE IS COULD-NOT-TELL, never "without".
		h.p.lookPath = func(bin string) (string, error) {
			if bin == missing {
				return "", &exec.Error{Name: bin, Err: os.ErrPermission}
			}

			return "/usr/sbin/" + bin, nil
		}

		if err := h.p.ScratchReady(); err == nil || strings.Contains(err.Error(), "without") ||
			!strings.Contains(err.Error(), "could not be told") {
			t.Errorf("a node whose look for %s failed = %v, want could-not-tell", missing, err)
		}
	}

	h.p.lookPath = func(bin string) (string, error) { return "/usr/sbin/" + bin, nil }
	h.p.dmCrypt, h.p.modulesDir = "/nonexistent/dm_crypt", t.TempDir()

	// NEITHER MODULE LIST THERE SAYS NOTHING OF THE KERNEL, as under a unit that hides them.
	if err := h.p.ScratchReady(); !errors.Is(err, ErrScratchUntold) || errors.Is(err, ErrScratchMissing) {
		t.Errorf("a node whose module lists are not there = %v, want could-not-tell", err)
	}

	if err := os.WriteFile(filepath.Join(h.p.modulesDir, "modules.dep"), []byte("kernel/fs/ext4.ko:\n"),
		0o600); err != nil {
		t.Fatal(err)
	}

	if err := h.p.ScratchReady(); !errors.Is(err, ErrScratchMissing) || !strings.Contains(err.Error(), "dm_crypt") {
		t.Errorf("a node without dm-crypt = %v, want it named", err)
	}

	// NOT LOADED, AND THERE ALL THE SAME: built in, or loadable, which device-mapper loads on the
	// crypt target's first use.
	for list, line := range map[string]string{
		"modules.builtin": "kernel/drivers/md/dm-crypt.ko\n",
		"modules.dep":     "kernel/drivers/md/dm-crypt.ko.zst: kernel/lib/crypto/libaes.ko.zst\n",
	} {
		h.p.modulesDir = t.TempDir()

		if err := os.WriteFile(filepath.Join(h.p.modulesDir, list), []byte("kernel/fs/ext4.ko\n"+line), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := h.p.ScratchReady(); err != nil {
			t.Errorf("a kernel whose %s lists dm-crypt = %v", list, err)
		}
	}
}

// A SCRATCH HOLDS THE GUEST'S MEMORY, ITS STATE AT ITS BOUND AND THE FILESYSTEM'S OWN, IN WHOLE MiB.
func TestAScratchHoldsTheMemoryAndTheStateAtItsBound(t *testing.T) {
	t.Parallel()

	for _, memory := range []int64{1 << 30, 3<<30 + 1} {
		size := scratchSize(memory)
		if size < memory+maxCapturedState+192<<20 || size%(1<<20) != 0 {
			t.Errorf("the scratch of a %d-byte guest is %d bytes", memory, size)
		}
	}
}

// A SECRET'S COMMAND IS GIVEN IT ON ITS STANDARD INPUT, WHOLE.
func TestAnInputRunnerWritesItsInputOnStandardInput(t *testing.T) {
	t.Parallel()

	out, err := execRunnerInput(t.Context(), "/bin/cat", nil, []byte("0 131072 crypt\n"))
	if err != nil || string(out) != "0 131072 crypt\n" {
		t.Errorf("cat given the input = %q, %v", out, err)
	}

	// A CHILD THAT ECHOES WHAT IT WAS GIVEN AND FAILS HAS NOTHING IT WROTE QUOTED: its input is a
	// secret, and its error says only how it exited.
	const secret = "0 131072 crypt aes-xts-plain64 00112233445566778899aabbccddeeff 0 /dev/loop7 0\n"

	_, err = execRunnerInput(t.Context(), "/bin/sh", []string{"-c", "cat >&2; exit 3"}, []byte(secret))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("a child that failed = %v, want its exit status", err)
	}

	if strings.Contains(err.Error(), "00112233") || strings.Contains(err.Error(), "crypt") {
		t.Errorf("the child's error quotes its input: %v", err)
	}
}

// A SCRATCH DIRECTORY REACHED THROUGH A LINK IS NAMED BY ITS RESOLVED PATH (#514): the kernel
// names a loop device's backing file so, and a scratch's loop device is found again only by it.
func TestAScratchIsNamedByItsDirectorysResolvedPath(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "state")

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	h.p.scratchDir = filepath.Join(link, "scratch")

	s, err := h.p.scratchFor(theInstance)
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}

	if want := filepath.Join(resolved, "scratch", theLease+".img"); s.File != want {
		t.Errorf("the scratch through a link = %s, want %s", s.File, want)
	}
}

// A SCRATCH'S LOOP DEVICE IS FOUND BY ITS FILE IN EITHER FORM THE KERNEL LISTS IT, AND PROVED
// DETACHED (#514): listed plainly while the file is there, or marked deleted once it is gone;
// a detach that failed, or one answered while the kernel keeps the device, keeps the file.
func TestAScratchsLoopDeviceIsFoundAndProvedDetached(t *testing.T) {
	t.Parallel()

	for _, deleted := range []bool{false, true} {
		h, host, s := scratchHarness(t)
		host.deleted = deleted

		if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
			t.Fatal(err)
		}

		if err := h.p.removeScratch(t.Context(), s); err != nil {
			t.Fatalf("removeScratch with its file listed deleted %t: %v", deleted, err)
		}

		if host.index(losetupBinary, "--detach", "/dev/loop7") < 0 {
			t.Errorf("the loop device listed with its file deleted %t was never detached", deleted)
		}
	}

	for name, set := range map[string]func(host *scratchHost){
		"a detach that failed":           func(host *scratchHost) { host.detachErr = errors.New("losetup: busy") },
		"a detach the kernel did not do": func(host *scratchHost) { host.detachKeeps = true },
	} {
		h, host, s := scratchHarness(t)

		if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
			t.Fatal(err)
		}

		host.mu.Lock()
		set(host)
		host.mu.Unlock()

		if err := h.p.removeScratch(t.Context(), s); err == nil {
			t.Errorf("%s: the scratch was removed", name)
		}

		if _, err := os.Stat(s.File); err != nil {
			t.Errorf("%s: the scratch's file went under its loop device: %v", name, err)
		}
	}
}

// LOSETUP'S ANSWER IS A LOOP DEVICE, OR NOTHING IS MAPPED ON IT (#514): an answer naming another
// device makes no mapping, and its removal keeps the file whose backing it cannot tell.
func TestAScratchIsMappedOnlyOnALoopDevice(t *testing.T) {
	t.Parallel()

	h, host, s := scratchHarness(t)
	host.loop = "/dev/sda"

	if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err == nil {
		t.Fatal("a scratch was made on a device that is not a loop device")
	}

	for _, run := range host.asked() {
		if run[0] == dmsetupBinary && run[1] == "create" {
			t.Errorf("a mapping was made on a device that is not a loop device: %q", run)
		}
	}

	// AND ITS FILE IS KEPT: the kernel's listing then names a device that is no loop device,
	// which says nothing of what backs the file, so its removal is could-not-tell.
	if _, err := os.Stat(s.File); err != nil {
		t.Errorf("the refused scratch's file went with its backing untold: %v", err)
	}
}

// A KERNEL TABLE THAT CANNOT BE READ IS COULD-NOT-TELL, NEVER "NONE" (#514): a scratch whose
// device-mapper devices cannot be listed keeps its file, and a module list that cannot be read
// says so apart from a kernel without dm-crypt.
func TestAnUnreadableKernelTableIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, _, s := scratchHarness(t)

	if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatal(err)
	}

	h.p.sysBlock = filepath.Join(t.TempDir(), "not-there")

	if err := h.p.removeScratch(t.Context(), s); err == nil {
		t.Error("a scratch whose mapping could not be looked for was removed")
	}

	if _, err := os.Stat(s.File); err != nil {
		t.Errorf("a scratch whose mapping could not be looked for lost its file: %v", err)
	}

	ready := newHarness(t)
	ready.p.scratchDir, ready.p.dmCrypt, ready.p.modulesDir = t.TempDir(), "/nonexistent/dm_crypt", t.TempDir()
	ready.p.lookPath = func(bin string) (string, error) { return "/usr/sbin/" + bin, nil }

	if err := os.Mkdir(filepath.Join(ready.p.modulesDir, "modules.dep"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := ready.p.ScratchReady(); err == nil || !strings.Contains(err.Error(), "could not be told") ||
		strings.Contains(err.Error(), "without") {
		t.Errorf("a module list that cannot be read = %v, want could-not-tell", err)
	}

	// AND A NODE WITH EVERYTHING BUT A SCRATCH DIRECTORY SAYS THAT, BY ITS SENTINEL.
	ready.p.dmCrypt, ready.p.scratchDir = t.TempDir(), ""

	if err := ready.p.ScratchReady(); !errors.Is(err, errNoScratch) {
		t.Errorf("a node with no scratch directory = %v, want errNoScratch", err)
	}
}

// A SCRATCH'S LOOP DEVICE IS LET GO ONLY WHILE THE KERNEL SAYS IT IS OVER THE SCRATCH'S FILE, ON
// ITS OWN DESCRIPTOR (#1845): one whose number was taken by another attach since the listing is
// left as it is, never `losetup --detach` by its name; and a file that cannot be read while a loop
// device is listed over it is could-not-tell, nothing let go.
func TestAScratchsLoopIsLetGoOnlyWhileOverItsFile(t *testing.T) {
	t.Parallel()

	h, host, s := scratchHarness(t)

	if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
		t.Fatal(err)
	}

	host.mu.Lock()
	host.swapped = true
	host.mu.Unlock()

	// WHETHER IT ANSWERS IS THE FAKE'S LISTING'S, which still names the file by its path; what it
	// let go of is the test.
	if err := h.p.removeScratch(t.Context(), s); err != nil {
		t.Logf("removeScratch: %v", err)
	}

	host.mu.Lock()
	backing := host.backing
	host.mu.Unlock()

	if backing == "" {
		t.Error("a loop device another file's since the listing was let go of")
	}

	if host.index(losetupBinary, "--detach", "/dev/loop7") < 0 {
		t.Error("the listed loop device was not asked through its own descriptor")
	}

	// A FILE REMOVED UNDER ITS LOOP IS STILL TOLD BY THE IDENTITY ITS RECORD KEPT, and its loop let
	// go; a record without one, an earlier billet's, has nothing to tell it by, and is could-not-tell.
	for _, recorded := range []bool{true, false} {
		h, host, s := scratchHarness(t)

		if err := h.p.makeScratch(t.Context(), s, 64<<20, keepScratch(&s)); err != nil {
			t.Fatal(err)
		}

		if s.FileIno == 0 {
			t.Fatal("the scratch's record kept no identity of its file")
		}

		if !recorded {
			s.FileDev, s.FileIno = 0, 0
		}

		host.mu.Lock()
		host.deleted = true
		host.mu.Unlock()

		if err := os.Remove(s.File); err != nil {
			t.Fatal(err)
		}

		err := h.p.removeScratch(t.Context(), s)
		detached := host.index(losetupBinary, "--detach", "/dev/loop7") >= 0

		switch {
		case recorded && (err != nil || !detached):
			t.Errorf("a loop over a removed file its record names: %v, detached %t; want it let go", err, detached)
		case !recorded && (err == nil || detached):
			t.Errorf("a loop over a removed file no record names: %v, detached %t; want could-not-tell", err, detached)
		}
	}
}

// A SCRATCH'S RECORD IS READ WITH ITS FILE'S IDENTITY AND WITHOUT IT (#1845): an earlier billet's
// record names none, and its file is then read for it; the identity is written into the jail
// before any loop device is attached to the file.
func TestAScratchsRecordIsReadWithItsIdentityOrWithout(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		`{"file":"/var/lib/billet/node/scratch/a.img","mapper":"billet-scratch-a"}`,
		`{"file":"/var/lib/billet/node/scratch/a.img","mapper":"billet-scratch-a","file_dev":66305,"file_ino":15508419}`,
	} {
		var s scratchRecord
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}

		back, err := json.Marshal(s)
		if err != nil || string(back) != raw {
			t.Errorf("%s read back as %s, %v", raw, back, err)
		}
	}

	h, host, s := scratchHarness(t)

	var attachedAt int
	if err := h.p.makeScratch(t.Context(), s, 64<<20, func(made scratchRecord) error {
		attachedAt = host.index(losetupBinary, "--find", "--show", made.File)
		s = made

		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if attachedAt >= 0 {
		t.Error("a loop device was attached to the scratch's file before its identity was recorded")
	}

	info, err := os.Stat(s.File)
	if err != nil {
		t.Fatal(err)
	}

	if dev, ino, _ := loopdev.FileOf(info); s.FileDev != dev || s.FileIno != ino {
		t.Errorf("the record names %d:%d, the file is %d:%d", s.FileDev, s.FileIno, dev, ino)
	}
}

// AN EARLIER ATTEMPT'S RECORD LENDS ITS FILE'S IDENTITY TO THE NEXT (#1845): a retry's record of
// the same file keeps what the earlier one recorded, so a loop over a file removed under it is
// still told by it; a record of another file, or one without, lends nothing.
func TestAScratchsRecordKeepsAnEarlierAttemptsIdentity(t *testing.T) {
	t.Parallel()

	fresh := scratchRecord{File: "/var/lib/billet/node/scratch/a.img", Mapper: "billet-scratch-a"}
	prior := fresh
	prior.FileDev, prior.FileIno = 66305, 15508419

	if got := fresh.withIdentityOf(&prior); got.FileDev != 66305 || got.FileIno != 15508419 {
		t.Errorf("a retry of the same file kept %d:%d, want the earlier record's", got.FileDev, got.FileIno)
	}

	other := prior
	other.File = "/var/lib/billet/node/scratch/b.img"

	for name, p := range map[string]*scratchRecord{"none": nil, "another file's": &other, "one without": &fresh} {
		if got := fresh.withIdentityOf(p); got.FileIno != 0 {
			t.Errorf("a record lent by %s gave %d:%d", name, got.FileDev, got.FileIno)
		}
	}
}
