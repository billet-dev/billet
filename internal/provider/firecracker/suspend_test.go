package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/billet-dev/billet/internal/guestcheckout"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// barrierGuest is a guest's checkout service that answers a suspension's barrier as a test
// scripts it: suspend with suspendAnswer, unsuspend with woken, recording every request. A
// guest whose VMM is paused answers nothing, as a real one does.
type barrierGuest struct {
	mu            sync.Mutex
	suspendAnswer guestcheckout.Report
	onSuspend     func()
	wakeAnswer    *guestcheckout.Report
	onWake        func()
	requests      []string
	dials         int
	paused        func() bool
	wg            sync.WaitGroup
}

func (g *barrierGuest) dial(context.Context, string) (io.ReadWriteCloser, error) {
	g.mu.Lock()
	g.dials++
	g.mu.Unlock()

	if g.paused != nil && g.paused() {
		return nil, fmt.Errorf("a paused guest: %w", provider.ErrNoGuestListener)
	}

	node, guest := net.Pipe()

	g.wg.Add(1)

	go func() {
		defer g.wg.Done()
		defer guest.Close()

		line, err := bufio.NewReader(guest).ReadString('\n')
		if err != nil {
			return
		}

		request := strings.TrimSpace(line)

		g.mu.Lock()
		g.requests = append(g.requests, request)
		answer := guestcheckout.Report{State: guestcheckout.Unread, Why: guestcheckout.WhyBarrier}

		switch {
		case strings.HasPrefix(request, guestcheckout.RequestSuspend+" "):
			answer = g.suspendAnswer

			if g.onSuspend != nil {
				g.onSuspend()
			}
		case strings.HasPrefix(request, guestcheckout.RequestUnsuspend+" "):
			answer = guestcheckout.Report{State: guestcheckout.Woken}
		case strings.HasPrefix(request, guestcheckout.RequestWake+" "):
			answer = guestcheckout.Report{State: guestcheckout.Woken}
			if g.wakeAnswer != nil {
				answer = *g.wakeAnswer
			}

			if g.onWake != nil {
				g.onWake()
			}
		}
		g.mu.Unlock()

		encoded, err := guestcheckout.Encode(answer)
		if err != nil {
			panic(err)
		}

		if _, err := guest.Write(encoded); err != nil {
			return
		}
	}()

	return node, nil
}

func (g *barrierGuest) asked() []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	return slices.Clone(g.requests)
}

// hexSealer seals by framing what is written with the generation and the field and hex-encoding
// it, so a test can tell a sealed file from the plaintext it was given, and which went where.
type hexSealer struct{}

func (hexSealer) Seal(generation, field string, dst io.Writer) (io.WriteCloser, error) {
	if _, err := fmt.Fprintf(dst, "sealed %s %s\n", generation, field); err != nil {
		return nil, err
	}

	return &hexStream{dst: dst}, nil
}

// Open reads only what Seal wrote for generation's field, whole, and answers its plain bytes.
func (hexSealer) Open(generation, field string, src io.Reader) (io.Reader, error) {
	raw, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}

	header := "sealed " + generation + " " + field + "\n"

	body, ok := strings.CutPrefix(string(raw), header)
	if !ok {
		return nil, fmt.Errorf("not sealed as generation %s's %s", generation, field)
	}

	body, ok = strings.CutSuffix(body, "\nend\n")
	if !ok {
		return nil, errors.New("the sealed stream is not whole")
	}

	plain, err := hex.DecodeString(body)
	if err != nil {
		return nil, err
	}

	return bytes.NewReader(plain), nil
}

type hexStream struct{ dst io.Writer }

func (s *hexStream) Write(b []byte) (int, error) {
	if _, err := io.WriteString(s.dst, hex.EncodeToString(b)); err != nil {
		return 0, err
	}

	return len(b), nil
}

func (s *hexStream) Close() error {
	_, err := io.WriteString(s.dst, "\nend\n")

	return err
}

// sealedAs is what hexSealer writes for plain sealed as generation's field.
func sealedAs(generation, field, plain string) string {
	return "sealed " + generation + " " + field + "\n" + hex.EncodeToString([]byte(plain)) + "\nend\n"
}

// theVMMPID is the fake VMM's process: no process, a number the fakes check they are given.
const theVMMPID = 4242

// mountsInVMM records each mount and unmount asked inside a VMM's namespace, and whether the
// scratch is mounted there now. What was written at dir while it was mounted was on the scratch,
// so it is gone from there once the scratch is.
type mountsInVMM struct {
	mu      sync.Mutex
	calls   []string
	mounted bool
	dir     string
	before  []string
	// unproved names each call whose proof of the VMM's identity accepted a process that is not
	// the jail's VMM: this test process, whose command line names no jail (#1687).
	unproved []string
}

// proves records, for call, whether is refuses this test process, which no jail's VMM is.
func (m *mountsInVMM) proves(call string, is vmmIdentity) {
	if is == nil || is(os.Getpid()) == nil {
		m.unproved = append(m.unproved, call)
	}
}

// entries names what dir holds.
func (m *mountsInVMM) entries() []string {
	entries, err := os.ReadDir(m.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		panic(err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// leave is the scratch gone from dir: what was written there since it was mounted was on it, and
// is no longer seen; what was there before is seen again.
func (m *mountsInVMM) leave() {
	if m.mounted && m.dir != "" {
		for _, name := range m.entries() {
			if !slices.Contains(m.before, name) {
				if err := os.RemoveAll(filepath.Join(m.dir, name)); err != nil {
					panic(err)
				}
			}
		}
	}

	m.mounted = false
}

func (m *mountsInVMM) mount(pid int, is vmmIdentity, device, target string, uid, gid int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.proves("mount", is)

	m.calls = append(m.calls, fmt.Sprintf("mount %d %s %s %d:%d", pid, device, target, uid, gid))

	if pid == theVMMPID {
		if m.dir != "" {
			m.before = m.entries()
		}

		m.mounted = true
	}

	return nil
}

func (m *mountsInVMM) unmount(pid int, is vmmIdentity, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.proves("unmount", is)

	m.calls = append(m.calls, fmt.Sprintf("unmount %d %s", pid, target))

	if pid == theVMMPID {
		m.leave()
	}

	return nil
}

// calledFrom says whether fn, a method's name as the runtime spells it after its package's, is
// on the calling goroutine's stack.
func calledFrom(fn string) bool {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])

	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, "."+fn) {
			return true
		}

		if !more {
			return false
		}
	}
}

// vmmEnded is the VMM's namespace gone with it, and the mount with that.
func (m *mountsInVMM) vmmEnded() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.leave()
}

func (m *mountsInVMM) isMounted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.mounted
}

func (m *mountsInVMM) asked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.calls)
}

// theNextGeneration is the generation a test's suspension captures.
const theNextGeneration = "aa11bb22cc33dd44ee55ff6600778899"

// room is the room each directory a test's suspension writes to has, and the filesystem it is
// on; a directory not named has none.
type room map[string][2]uint64

func (r room) free(path string) (uint64, uint64, error) {
	got, ok := r[path]
	if !ok {
		return 0, 0, fmt.Errorf("no room is known of %s", path)
	}

	return got[0], got[1], nil
}

// suspendTestHarness is a workspace launched, released and holding its checkout, on a node
// that keeps generations and makes scratch through scripted commands, whose guest answers its
// barrier as guest does. The VMM is the process theVMMPID; its view of its chroot is the jail's
// only while the scratch is mounted inside it, and what it captures with the scratch unmounted
// lands on the host's directory and is never seen through that view.
func suspendTestHarness(t *testing.T) (*harness, *barrierGuest, *vmmStates, *scratchHost, *mountsInVMM) {
	t.Helper()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	guest := &barrierGuest{suspendAnswer: guestcheckout.Report{State: guestcheckout.Suspended}}
	guest.paused = func() bool { return vmm.v.currentState() == "Paused" }
	h.p.checkoutDialer = guest.dial
	t.Cleanup(guest.wg.Wait)

	h.p.generationsDir, h.p.scratchDir, h.p.mapperDir, h.p.sysBlock = t.TempDir(), t.TempDir(), t.TempDir(),
		t.TempDir()
	h.p.dmCrypt = t.TempDir()

	mounts := &mountsInVMM{dir: filepath.Join(h.p.jailFor(theInstance).root(), scratchMount)}
	h.p.mountInVMM, h.p.unmountInVMM = mounts.mount, mounts.unmount

	// A VMM STOPPED TAKES ITS NAMESPACE'S MOUNTS WITH IT. The harness's VMM is no process, so its
	// stop proves it gone from the first read of its cgroup's state, and that read, the stop's
	// alone, is where it ends: an undo's read of whether its VMM ended (#1800) ends nothing.
	state := h.p.cgroupStateFn
	h.p.cgroupStateFn = func(j jail) (cgroupState, error) {
		if calledFrom("(*Provider).stopVMM") {
			mounts.vmmEnded()
		}

		return state(j)
	}

	// A MAPPING STILL MOUNTED IS BUSY, as the kernel's is.
	host := &scratchHost{loop: "/dev/loop7", sysBlock: h.p.sysBlock, other: "/var/lib/other/disk.img",
		busy: mounts.isMounted}

	// A VMM A SUSPENSION MAY RUN ON (minSuspendVersion), as its binary answers, until a test says other.
	admitted := "Firecracker v1.16.2\n"
	h.vmmVersion.Store(&admitted)

	ran := h.p.run
	h.p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if bin == losetupBinary || bin == dmsetupBinary || bin == mkfsExt4Binary {
			return host.run(ctx, bin, args)
		}

		if bin == h.p.execPath && len(args) == 1 && args[0] == "--version" {
			return []byte(*h.vmmVersion.Load()), nil
		}

		return ran(ctx, bin, args)
	}
	h.p.runInput, h.p.detachLoop = host.runInput, host.detach

	looked := h.p.lookPath
	h.p.lookPath = func(bin string) (string, error) {
		if bin == losetupBinary || bin == dmsetupBinary || bin == mkfsExt4Binary {
			return "/usr/sbin/" + bin, nil
		}

		return looked(bin)
	}

	root := h.p.jailFor(theInstance).root()
	nowhere := filepath.Join(t.TempDir(), "not-the-vmm")
	h.p.vmmProcess = func(jail) (int, error) { return theVMMPID, nil }
	h.p.vmmRoot = func(pid int, is vmmIdentity) (string, func(), error) {
		mounts.mu.Lock()
		mounts.proves("view", is)
		mounts.mu.Unlock()

		if pid == theVMMPID && mounts.isMounted() {
			return root, func() {}, nil
		}

		return nowhere, func() {}, nil
	}

	// WHAT THE VMM WRITES WITH ITS SCRATCH UNMOUNTED IS NOT ON THE SCRATCH: it is taken away, as
	// the host's directory under the mount point is never what a mount shows.
	vmm.v.mu.Lock()
	vmm.v.onCreate = func(root string) {
		if !mounts.isMounted() {
			for _, file := range []string{suspendStateFile, suspendMemoryFile} {
				_ = os.Remove(filepath.Join(root, scratchMount, file))
			}
		}
	}
	vmm.v.mu.Unlock()

	h.p.freeBytes = room{h.p.scratchDir: {1 << 50, 1}, h.p.generationsDir: {1 << 50, 1}}.free

	// THE SCRATCH IS PROVED MOUNTED, as the VMM sees it, only while it is.
	h.p.scratchMounted = func(root, target, device string) error {
		if !mounts.isMounted() || root != h.p.jailFor(theInstance).root() || target != "/"+scratchMount ||
			device != filepath.Join(h.p.mapperDir, scratchMapperPrefix+theLease) {
			return fmt.Errorf("the VMM's %s is not the scratch %s", target, device)
		}

		return nil
	}

	return h, guest, vmm, host, mounts
}

// fileDigest is the sha256 of path's bytes, as evidence names one.
func fileDigest(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(raw)

	return "sha256:" + hex.EncodeToString(sum[:])
}

// A SUSPENSION ASKS ITS GUEST FIRST, PAUSES IT, SNAPSHOTS BOTH ITS DISKS, CAPTURES IT ONTO A
// SCRATCH MOUNTED IN THE VMM'S OWN NAMESPACE, SEALS WHAT IT CAPTURED, RECORDS IT AND ONLY THEN
// RENAMES ITS ROOT AND STOPS IT (#514): the answer is the record's evidence, the VMM was never
// resumed, the sealed files hold no plaintext, the scratch is gone, and the root's stamp moved
// to its suspended name.
func TestASuspensionCapturesSealsAndRecordsBeforeItStops(t *testing.T) {
	t.Parallel()

	h, guest, vmm, host, mounts := suspendTestHarness(t)

	const mountedHome = "efs:fs-0123456789abcdef0/fsap-0123456789abcdef0"

	j := h.p.jailFor(theInstance)

	before, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	before.MountedHome = mountedHome

	if err := h.p.writeResources(j, before); err != nil {
		t.Fatal(err)
	}

	ev, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("SuspendWorkspace = %v, %v", teardown, err)
	}

	if ev.Missing() != "" || ev.Generation != theNextGeneration || ev.Source != theLease ||
		ev.Workspace != theWorkspaceID {
		t.Errorf("the suspension's evidence = %+v", ev)
	}

	if asked := guest.asked(); !slices.Equal(asked, []string{guestcheckout.RequestSuspend + " " + theNextGeneration}) {
		t.Errorf("the guest was asked %q, want its suspend alone", asked)
	}

	if ev.Ended != nil {
		t.Errorf("a suspension that ended nothing answers it ended %+v", *ev.Ended)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Errorf("the VMM was moved to %q, want paused and never resumed", states)
	}

	body, ok := vmm.v.bodyPut("/snapshot/create")
	if !ok || body["snapshot_path"] != "/"+scratchMount+"/"+suspendStateFile ||
		body["mem_file_path"] != "/"+scratchMount+"/"+suspendMemoryFile {
		t.Errorf("the VMM was asked to capture into %v, want the scratch's mount", body)
	}

	// THE JAILED ACCOUNT, the harness's first jail uid and its group.
	const jailed = 900000

	if calls := mounts.asked(); len(calls) != 1 || calls[0] != fmt.Sprintf("mount %d %s /%s %d:%d", theVMMPID,
		filepath.Join(h.p.mapperDir, scratchMapperPrefix+theLease), scratchMount, jailed, jailed) {
		t.Errorf("inside the VMM's namespace billet asked %q, want the scratch mounted once, as the VMM's account",
			calls)
	}

	want := []string{
		"snapshot " + theInstance + " " + h.p.owner + " " + theNextGeneration,
		"snapshot-volume " + theCheckout + " " + h.p.owner + " " + theNextGeneration,
		"rename " + theInstance + " " + h.p.owner + " " + theNextGeneration,
	}
	if got := h.disk.calledSuspensions(); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Errorf("the store was asked %q, want %q first", got, want)
	}

	if h.disk.stampOf(suspendedPrefix+theNextGeneration) != theNextGeneration || h.disk.stampOf(theInstance) != "" {
		t.Error("the root's suspension did not move to its suspended name")
	}

	_, rec, found, err := h.p.readGenerationRecord(theWorkspaceID, theNextGeneration)
	if err != nil || !found || rec.evidence(ev.Record) != ev {
		t.Fatalf("the generation's record = %t, %v, evidence %+v; want the answer's", found, err, rec.evidence(ev.Record))
	}

	// WRITTEN ONCE, SO WHOLE: the golden it was restored from and the home it may hold.
	if rec.RestoredFrom == nil || rec.RestoredFrom.Snapshot == "" || rec.MountedHome != mountedHome {
		t.Errorf("the record keeps restored from %+v and home %q, want the jail's (home %q)", rec.RestoredFrom,
			rec.MountedHome, mountedHome)
	}

	// AND THE DRIVES ITS STATE NAMES, which a resume's jail gives back by the same paths.
	if rec.Host.DriveSlots != provider.MaxVolumes {
		t.Errorf("the record's host declares %d drive slots, want %d", rec.Host.DriveSlots, provider.MaxVolumes)
	}

	dir, err := h.p.generationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	// EACH FILE SEALED WHOLE, AS ITS OWN FIELD, AND NONE OF IT IN THE CLEAR.
	for _, f := range []struct{ file, field, plain string }{
		{generationStateFile, provider.GenerationState, "written by the VMM at /" + scratchMount + "/" + suspendStateFile},
		{generationMemoryFile, provider.GenerationMemory, "written by the VMM at /" + scratchMount + "/" +
			suspendMemoryFile},
	} {
		raw, err := os.ReadFile(filepath.Join(dir, f.file))
		if err != nil || string(raw) != sealedAs(theNextGeneration, f.field, f.plain) ||
			bytes.Contains(raw, []byte(f.plain)) {
			t.Errorf("%s = %q, %v; want %s sealed as %s", f.file, raw, err, f.plain, f.field)
		}
	}

	// THE EVIDENCE IS OF THE FILES AS WRITTEN.
	for name, pair := range map[string][2]string{
		"record": {ev.Record, fileDigest(t, filepath.Join(dir, generationRecordFile))},
		"state":  {ev.State, fileDigest(t, filepath.Join(dir, generationStateFile))},
		"memory": {ev.Memory, fileDigest(t, filepath.Join(dir, generationMemoryFile))},
	} {
		if pair[0] != pair[1] {
			t.Errorf("the evidence's %s digest is %s, and the file's is %s", name, pair[0], pair[1])
		}
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("the suspended workspace's VMM is still there: %t, %v", found, err)
	}

	if host.index(dmsetupBinary, "remove", "--retry", scratchMapperPrefix+theLease) < 0 {
		t.Error("the scratch's mapping was never removed")
	}

	// ASKED AGAIN, ITS JAIL GONE: answered from its record, never captured twice.
	again, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped || again != ev {
		t.Errorf("the suspension asked again = %+v, %v, %v; want %+v", again, teardown, err, ev)
	}

	if asked := guest.asked(); len(asked) != 1 {
		t.Errorf("the suspension asked again asked its guest again: %q", asked)
	}
}

// A GUEST THAT DOES NOT SUSPEND IS LET GO OF, AND THE WORKSPACE RUNS ON (#514): nothing of its
// disks is kept, its VMM is never left paused, it is asked to let go of its barrier, and its
// jail records no suspension and its generation no directory.
func TestASuspensionTheGuestRefusesIsUndone(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders,
		Holders: []guestcheckout.Holder{
			{PID: 41, User: "runner", Command: "vim", Path: "/home/runner"},
			{PID: 42, User: "runner", Command: "bash", Path: "/home/runner"},
		}}

	_, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || teardown != provider.TeardownRequested {
		t.Fatalf("a refused suspension = %v, %v; want ErrSuspendAborted", teardown, err)
	}

	if errors.Is(err, provider.ErrSuspendAgentBusy) {
		t.Errorf("a suspension refused for its holders says its agent did not end: %v", err)
	}

	if !strings.Contains(err.Error(), "2 processes holding") || strings.Contains(err.Error(), "vim") ||
		strings.Contains(err.Error(), "/home/runner") {
		t.Errorf("a refused suspension says %q, want how many hold the home and nothing the guest named", err)
	}

	// THE HOLDERS IT NAMED ARE CARRIED APART (#514 (d)), as the guest named them.
	refused, ok := errors.AsType[*provider.HoldersRefused](err)
	if !ok || len(refused.Holders.Named) != 2 || refused.Holders.Named[0].PID != 41 ||
		refused.Holders.Named[1].Command != "bash" {
		t.Errorf("a refused suspension carries %+v, want the two holders its guest named", refused)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want its suspend then its release", asked)
	}

	if states := vmm.since(); len(states) != 0 {
		t.Errorf("a guest that refused had its running VMM moved: %q", states)
	}

	assertUndone(t, h)
}

// A SUSPENSION ITS GUEST REFUSED BECAUSE THE CODING AGENT DID NOT END IN TIME SAYS SO (#1682), from the
// guest's closed set, and is undone as any other refusal.
func TestASuspensionRefusedForItsAgentSaysSo(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyAgent}

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !errors.Is(err, provider.ErrSuspendAgentBusy) {
		t.Fatalf("a suspension refused for its agent = %v; want ErrSuspendAborted and ErrSuspendAgentBusy", err)
	}

	assertUndone(t, h)
}

// A CAPTURE THAT FAILS IS UNDONE IN ITS ORDER (#514): the scratch unmounted inside the VMM and
// removed, both disks' snapshots removed, the VMM resumed and only then its guest let go.
func TestASuspensionWhoseCaptureFailsIsUndone(t *testing.T) {
	t.Parallel()

	h, guest, vmm, host, mounts := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.refuse = map[string]string{"/snapshot/create": "no room on the scratch"}
	vmm.v.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose capture failed = %v, want ErrSuspendAborted", err)
	}

	if calls := mounts.asked(); len(calls) != 2 || calls[1] != fmt.Sprintf("unmount %d /%s", theVMMPID, scratchMount) {
		t.Errorf("inside the VMM's namespace billet asked %q, want the scratch mounted then unmounted", calls)
	}

	if host.index(dmsetupBinary, "remove", "--retry", scratchMapperPrefix+theLease) < 0 {
		t.Error("the scratch's mapping was never removed")
	}

	if states := vmm.since(); len(states) < 2 || states[len(states)-1] != "Resumed" {
		t.Errorf("the VMM was moved to %q, want it resumed last", states)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want its suspend then its release", asked)
	}

	calls := h.disk.calledSuspensions()
	for _, want := range []string{
		"unsnapshot " + theInstance + " " + h.p.owner + " " + theNextGeneration,
		"unsnapshot-volume " + theCheckout + " " + h.p.owner + " " + theNextGeneration,
	} {
		if !slices.Contains(calls, want) {
			t.Errorf("the store was asked %q, without %q", calls, want)
		}
	}

	assertUndone(t, h)
}

// A WORKSPACE NO SUSPENSION OF BILLET'S MAY CAPTURE IS NEVER TOUCHED (#514): one whose guest's
// barrier cannot suspend, one not yet released, and one without its checkout are each refused
// before their guest is asked anything, their jail recording nothing.
func TestASuspensionOfAWorkspaceNotReadyIsRefusedBeforeItIsTouched(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(res *resources)
		says   string
	}{
		"a barrier too old":  {func(res *resources) { res.Unique.Barrier = 10 }, "barrier revision 10"},
		"not yet released":   {func(res *resources) { res.Released = false }, "not yet released"},
		"without a checkout": {func(res *resources) { res.CheckoutMarked = false }, "no checkout to keep"},
		"with another's checkout": {func(res *resources) { res.Checkout = workspaceVolumePrefix + "ffffffffffffffffffffffffffffffff" },
			"no checkout to keep"},
		"still recording its resume": {func(res *resources) {
			res.ResumedFrom = &resumedRecord{Workspace: theWorkspaceID, Generation: theSuspension}
		}, "records the resume"},
		"being removed, paused":  {func(*resources) {}, "is being removed"},
		"being removed, stopped": {func(*resources) {}, "is being removed"},
		"holding its view": {func(res *resources) {
			res.ForkView, res.ForkViewDevice = "workspace-view", "/dev/rbd9"
		}, "holds the view"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, vmm, _, _ := suspendTestHarness(t)

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			tc.change(&res)

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			// A REMOVAL'S MARK, as a removal without discard writes it before its pause, and its stop.
			for mark, file := range map[string]string{"paused": savedPauseFile, "stopped": savedStopFile} {
				if name == "being removed, "+mark {
					if err := os.WriteFile(filepath.Join(j.dir(), file), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
			})
			if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("a suspension of a workspace with %s = %v, want refused saying %q", name, err, tc.says)
			}

			if asked := guest.asked(); len(asked) != 0 || len(vmm.since()) != 0 {
				t.Errorf("a refused suspension touched its guest: asked %q, moved %q", asked, vmm.since())
			}

			assertUndone(t, h)
		})
	}
}

// A SUSPENSION WHOSE RENAME WAS REFUSED IS FINISHED WHEN ASKED AGAIN, NEVER CAPTURED TWICE (#514):
// its record is durable, so it is complete, and the same evidence is answered.
func TestASuspensionAskedAgainAfterItsRecordIsFinished(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	h.disk.mu.Lock()
	h.disk.suspensionFails = map[string]error{"rename ": errors.New("ceph: timed out")}
	h.disk.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "finish") {
		t.Fatalf("a suspension whose rename was refused = %v, want could-not-tell of its finish", err)
	}

	// ITS JAIL SAYS COMPLETE, written before the rename was asked.
	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Suspend == nil ||
		res.Suspend.Phase != suspendComplete {
		t.Fatalf("the jail of a suspension past its record = %+v, %v; want it complete", res.Suspend, err)
	}

	_, rec, found, err := h.p.readGenerationRecord(theWorkspaceID, theNextGeneration)
	if err != nil || !found {
		t.Fatalf("the record of a suspension past its point of no return = %t, %v", found, err)
	}

	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	// ON A HOST ITS GATE NOW REFUSES, a suspension past its record is finished all the same: the gate
	// keeps a suspension from beginning, never one from ending.
	refused := "Firecracker v1.16.1\n"
	h.vmmVersion.Store(&refused)

	ev, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped || ev.State != rec.Host.StateDigest {
		t.Fatalf("the suspension asked again = %+v, %v, %v", ev, teardown, err)
	}

	if asked := guest.asked(); len(asked) != 1 {
		t.Errorf("the suspension asked again asked its guest again: %q", asked)
	}
}

// assertUndone fails the test unless theInstance's jail is there, records no suspension and no
// scratch, and its generation has no directory and its root no suspension's stamp.
func assertUndone(t *testing.T, h *harness) {
	t.Helper()

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatalf("the workspace's jail after an undone suspension: %v", err)
	}

	if res.Suspend != nil || res.Scratch != nil {
		t.Errorf("an undone suspension left its records: %+v, %+v", res.Suspend, res.Scratch)
	}

	dir, err := h.p.generationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an undone suspension left its generation's directory: %v", err)
	}

	if h.disk.stampOf(theInstance) != "" {
		t.Error("an undone suspension left its root stamped")
	}

	if _, err := os.Lstat(filepath.Join(h.p.jailFor(theInstance).root(), scratchMount)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an undone suspension left its scratch's mount point: %v", err)
	}
}

// snapshottedDisk is a device written back, which records whether the store had been asked to
// snapshot anything when it was.
type snapshottedDisk struct {
	h       *harness
	device  string
	written *[]string
	mu      *sync.Mutex
	state   func() string
}

func (d snapshottedDisk) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	snapshotted := slices.ContainsFunc(d.h.disk.calledSuspensions(), func(c string) bool {
		return strings.HasPrefix(c, "snapshot")
	})

	*d.written = append(*d.written, fmt.Sprintf("%s snapshotted=%t %s", d.device, snapshotted, d.state()))

	return nil
}

func (snapshottedDisk) Close() error { return nil }

// BOTH DISKS ARE WRITTEN BACK BEFORE EITHER IS SNAPSHOTTED (#514): an unflushed write leaves a
// snapshot's diff clean (measured on Ceph 20.2.0), so a snapshot asked first would keep a root and
// a checkout without what the guest's memory remembers writing.
func TestASuspensionWritesBackBothDisksBeforeItsSnapshots(t *testing.T) {
	t.Parallel()

	h, _, vmm, _, _ := suspendTestHarness(t)

	var (
		mu      sync.Mutex
		written []string
	)

	h.p.openDisk = func(device string) (diskHandle, error) {
		return snapshottedDisk{h: h, device: device, written: &written, mu: &mu, state: vmm.v.currentState}, nil
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	shape, err := shapeOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err != nil {
		t.Fatalf("SuspendWorkspace: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	for _, device := range []string{shape.Device, res.CheckoutDevice} {
		// PAUSED, so nothing the guest writes after is missing from what is written back.
		if !slices.Contains(written, device+" snapshotted=false Paused") {
			t.Errorf("%s was not written back, its VMM paused, before the snapshots: %q", device, written)
		}
	}
}

// A HOST THAT CANNOT HOLD THE SUSPENSION, OR MAKE ITS SCRATCH, REFUSES IT BEFORE ITS GUEST IS
// TOUCHED (#514): too little room for the scratch and the sealed files together, or no dmsetup.
func TestASuspensionAHostCannotHoldIsRefusedBeforeItsGuestIsTouched(t *testing.T) {
	t.Parallel()

	// THE HARNESS'S GUEST HAS 2 GiB: its scratch needs about 2.3 GiB and its sealed files about
	// 2.3 GiB more, so 3 GiB on one filesystem holds the scratch alone and not both.
	for name, tc := range map[string]struct {
		set  func(h *harness)
		says string
	}{
		"too little room for both on one filesystem": {func(h *harness) {
			h.p.freeBytes = room{h.p.scratchDir: {3 << 30, 1}, h.p.generationsDir: {3 << 30, 1}}.free
		}, "for its scratch and its sealed files"},
		"too little room for the sealed files on their own": {func(h *harness) {
			h.p.freeBytes = room{h.p.scratchDir: {1 << 50, 1}, h.p.generationsDir: {1 << 30, 2}}.free
		}, "free in"},
		"no dmsetup": {func(h *harness) {
			looked := h.p.lookPath
			h.p.lookPath = func(bin string) (string, error) {
				if bin == dmsetupBinary {
					return "", &exec.Error{Name: bin, Err: exec.ErrNotFound}
				}

				return looked(bin)
			}
		}, "without dmsetup"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, vmm, _, _ := suspendTestHarness(t)
			tc.set(h)

			_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
			})
			if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("a suspension on a host with %s = %v, want refused saying %q", name, err, tc.says)
			}

			if asked := guest.asked(); len(asked) != 0 || len(vmm.since()) != 0 {
				t.Errorf("a refused suspension touched its guest: asked %q, moved %q", asked, vmm.since())
			}

			assertUndone(t, h)
		})
	}
}

// A CAPTURED FILE LARGER THAN ITS GUEST COULD WRITE, OR EMPTY, IS NEVER SEALED (#514): the
// suspension is undone, its guest let go.
func TestASuspensionWhoseCaptureIsTooLargeIsUndone(t *testing.T) {
	t.Parallel()

	for name, size := range map[string]int64{"too large": maxCapturedState + 1, "empty": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, vmm, _, _ := suspendTestHarness(t)

			vmm.v.mu.Lock()
			vmm.v.onCreate = func(root string) {
				if err := os.Truncate(filepath.Join(root, scratchMount, suspendStateFile), size); err != nil {
					panic(err)
				}
			}
			vmm.v.mu.Unlock()

			_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
			})
			if !errors.Is(err, provider.ErrSuspendAborted) ||
				!strings.Contains(err.Error(), fmt.Sprintf("of 1 to %d bytes", maxCapturedState)) {
				t.Fatalf("a suspension whose capture is %s = %v, want undone for it", name, err)
			}

			if asked := guest.asked(); len(asked) != 2 {
				t.Errorf("the guest was asked %q, want its suspend then its release", asked)
			}

			assertUndone(t, h)
		})
	}
}

// AN UNDO THAT CANNOT BE PROVED IS COULD-NOT-TELL, NEVER ErrSuspendAborted (#514): the jail keeps
// its record of the suspension, so the undo asked again begins where this one stopped, and the
// guest is let go of once its VMM runs, a snapshot of its disk left for the next ask.
func TestASuspensionWhoseUndoFailsIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner"}}}

	h.disk.mu.Lock()
	h.disk.suspensionFails = map[string]error{"unsnapshot ": errors.New("ceph: timed out")}
	h.disk.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "its undo could not be proved") {
		t.Fatalf("a suspension whose undo failed = %v, want could-not-tell", err)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want it let go of once its VMM runs, whatever its store answered", asked)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Suspend == nil {
		t.Fatalf("an undo not proved left the jail recording %+v, %v; want the suspension kept", res.Suspend, err)
	}

	// ASKED AGAIN, THE UNDO IS FINISHED.
	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("the suspension asked again after its undo failed = %v, want ErrSuspendAborted", err)
	}

	assertUndone(t, h)
}

// A SUSPENSION ASKED AGAIN WITH ANOTHER GENERATION IS NEVER BEGUN BESIDE THE ONE ITS JAIL RECORDS
// (#514), and one asked with no jail is answered only from a record whose source is its compute.
func TestASuspensionIsAnsweredOnlyForItsOwnGenerationAndCompute(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.prepareGenerationDir(theWorkspaceID, theSuspension); err != nil {
		t.Fatal(err)
	}

	res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theSuspension, Phase: suspendBegun,
		Generations: h.p.generationsDir}

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "not begun beside") {
		t.Errorf("a suspension as another generation beside one recorded = %v", err)
	}

	if asked := guest.asked(); len(asked) != 0 {
		t.Errorf("a suspension as another generation asked its guest %q", asked)
	}

	// THE ONE RECORDED, ASKED AGAIN WITH NO RECORD OF ITS GENERATION, IS UNDONE.
	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theSuspension, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension asked again before its record = %v, want undone", err)
	}

	if asked := guest.asked(); len(asked) != 1 || !strings.HasPrefix(asked[0], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the undone suspension asked its guest %q, want its release alone", asked)
	}

	// NO JAIL, AND A RECORD OF ANOTHER COMPUTE: never answered as this one's. The record is made
	// from the jail before it goes.
	rec := aGenerationRecord(t, h)

	if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
		t.Fatal(err)
	}

	if _, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration); err != nil {
		t.Fatal(err)
	}

	rec.Generation, rec.Source = theNextGeneration, "ffffffffffffffffffffffffffffffff"
	names := generationNames(rec.Source, rec.Workspace, rec.Generation)
	rec.RootSnap, rec.Suspended, rec.Volume, rec.VolumeSnap = names.rootSnap, names.suspended, names.volume,
		names.volumeSnap

	if _, err := h.p.writeGenerationRecord(rec); err != nil {
		t.Fatal(err)
	}

	if ev, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err == nil {
		t.Errorf("a suspension with no jail was answered from another compute's record: %+v", ev)
	}
}

// A SUSPENSION PAST ITS RECORD WHOSE STOP FAILS IS COMPLETE ALL THE SAME (#514): it answers its
// evidence and a stop asked again, never an error, since the generation is durable and resumable.
func TestASuspensionWhoseStopFailsAnswersItsEvidence(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	h.p.removeJailFn = func(jail) error { return errors.New("the jail would not go") }

	ev, teardown, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err != nil || teardown != provider.TeardownRequested || ev.Missing() != "" {
		t.Fatalf("a suspension whose stop failed = %+v, %v, %v; want its evidence and a stop asked again", ev,
			teardown, err)
	}
}

// A SCRATCH NOT PROVED MOUNTED AS THE VMM SEES IT TAKES NO CAPTURE (#514): the guest's memory is
// never written where it would land in the clear, and the suspension is undone.
func TestASuspensionWhoseScratchIsNotProvedMountedIsUndone(t *testing.T) {
	t.Parallel()

	h, _, vmm, _, _ := suspendTestHarness(t)
	h.p.scratchMounted = func(string, string, string) error { return errors.New("another filesystem") }

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "another filesystem") {
		t.Fatalf("a suspension whose scratch was not proved mounted = %v, want undone for it", err)
	}

	if _, captured := vmm.v.bodyPut("/snapshot/create"); captured {
		t.Error("the VMM was asked to capture onto a scratch not proved mounted")
	}

	assertUndone(t, h)
}

// AN UNDO OF A GENERATION WHOSE RECORD IS IN PLACE TOUCHES NOTHING (#514): the record is the point of
// no return, so its sealed files, its snapshots and its jail's record stay, could-not-tell.
func TestAnUndoNeverTouchesAGenerationWhoseRecordIsInPlace(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil {
		t.Fatal(err)
	}

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationMemoryFile), []byte("sealed"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := aGenerationRecord(t, h)
	rec.Generation = theNextGeneration
	names := generationNames(rec.Source, rec.Workspace, rec.Generation)
	rec.RootSnap, rec.Suspended, rec.Volume, rec.VolumeSnap = names.rootSnap, names.suspended, names.volume,
		names.volumeSnap

	if _, err := h.p.writeGenerationRecord(rec); err != nil {
		t.Fatal(err)
	}

	res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theNextGeneration, Phase: suspendCaptured,
		Generations: h.p.generationsDir}

	if err := h.p.writeResources(j, res); err != nil {
		t.Fatal(err)
	}

	err = h.p.abortSuspend(t.Context(), h.disk, j, res, theWorkspaceID, theNextGeneration, errors.New("a failure"))
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "nothing is undone") {
		t.Fatalf("an undo of a generation whose record is in place = %v, want could-not-tell", err)
	}

	if _, err := os.Stat(filepath.Join(dir, generationMemoryFile)); err != nil {
		t.Errorf("an undo of a generation whose record is in place removed its sealed files: %v", err)
	}

	if calls := h.disk.calledSuspensions(); len(calls) != 0 || len(guest.asked()) != 0 {
		t.Errorf("an undo of a generation whose record is in place asked the store %q and the guest %q", calls,
			guest.asked())
	}
}

// A SUSPENSION ASKED AGAIN IS JUDGED AS A TEARDOWN JUDGES IT (#514): one recorded under another
// generations directory, or recorded complete with no record, is could-not-tell, never undone.
func TestASuspensionAskedAgainThatCannotBeJudgedIsLeftAlone(t *testing.T) {
	t.Parallel()

	for name, s := range map[string]suspendRecord{
		"under another generations directory": {Phase: suspendCaptured, Generations: "/var/lib/billet/before/generations"},
		"complete with no record":             {Phase: suspendComplete},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, _, _, _ := suspendTestHarness(t)

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration); err != nil {
				t.Fatal(err)
			}

			s.Workspace, s.Generation = theWorkspaceID, theNextGeneration
			if s.Generations == "" {
				s.Generations = h.p.generationsDir
			}

			res.Suspend = &s

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
			})
			if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "could not be told") {
				t.Fatalf("a suspension %s asked again = %v, want could-not-tell", name, err)
			}

			if calls := h.disk.calledSuspensions(); len(calls) != 0 || len(guest.asked()) != 0 {
				t.Errorf("a suspension %s asked again asked the store %q and the guest %q", name, calls, guest.asked())
			}
		})
	}
}

// A GENERATION WRITTEN BEFORE IS NEVER WRITTEN AGAIN, AND ITS GUEST NEVER TOUCHED FOR IT (#514): a
// spent generation keeps its record, which no capture of this suspension could replace, so its
// suspension is refused before the barrier, the generation's files left as they were.
func TestASuspensionOfAGenerationWrittenBeforeIsRefused(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, generationClaimFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "written before") {
		t.Fatalf("a suspension as a generation written before = %v, want refused for it", err)
	}

	if asked := guest.asked(); len(asked) != 0 || len(vmm.since()) != 0 {
		t.Errorf("a refused suspension touched its guest: asked %q, moved %q", asked, vmm.since())
	}

	if _, err := os.Stat(filepath.Join(dir, generationClaimFile)); err != nil {
		t.Errorf("a refused suspension took the generation's files: %v", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Suspend != nil {
		t.Errorf("a refused suspension's jail records %+v, %v; want nothing", res.Suspend, err)
	}
}

// A SUSPENSION NEVER RECORDED WHOSE VMM A REMOVAL HAS MARKED IS LEFT TO THE REMOVAL (#514): asked
// again, its undo would resume a VMM the removal says is never resumed, so nothing is undone, its
// guest is not asked, and the answer is could-not-tell.
func TestASuspensionAskedAgainWhoseVMMARemovalMarkedIsLeftAlone(t *testing.T) {
	t.Parallel()

	for _, mark := range []string{savedPauseFile, savedStopFile} {
		t.Run(mark, func(t *testing.T) {
			t.Parallel()

			h, guest, vmm, _, _ := suspendTestHarness(t)

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			if _, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration); err != nil {
				t.Fatal(err)
			}

			res.Suspend = &suspendRecord{Workspace: theWorkspaceID, Generation: theNextGeneration,
				Phase: suspendBegun, Generations: h.p.generationsDir}

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(j.dir(), mark), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			// PAUSED BY THE REMOVAL, as an undo would resume it.
			vmm.v.mu.Lock()
			vmm.v.state = "Paused"
			vmm.v.mu.Unlock()

			_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
			})
			if err == nil || errors.Is(err, provider.ErrSuspendAborted) ||
				!strings.Contains(err.Error(), "a removal has marked its VMM") {
				t.Fatalf("a suspension asked again beside a removal's mark = %v, want could-not-tell for it", err)
			}

			if calls := h.disk.calledSuspensions(); len(calls) != 0 || len(guest.asked()) != 0 || len(vmm.since()) != 0 {
				t.Errorf("it asked the store %q and the guest %q, and moved the VMM %q", calls, guest.asked(),
					vmm.since())
			}

			if again, err := resourcesOf(j); err != nil || again.Suspend == nil {
				t.Errorf("its jail no longer records the suspension: %+v, %v", again.Suspend, err)
			}
		})
	}
}

// AN UNDO THAT LEAVES ITS GENERATION'S DIRECTORY IS NOT AN ABORT (#514): ErrSuspendAborted says
// nothing of the suspension is left, so a directory that would not go is could-not-tell, and it
// holds nothing that would refuse the generation asked again.
func TestAnUndoThatLeavesItsDirectoryIsCouldNotTell(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root removes a directory from one it cannot write")
	}

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner"}}}

	dir, err := h.p.generationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	// ITS WORKSPACE'S DIRECTORY WILL NOT LET IT GO, once the suspension has begun, and a seal's
	// temporary is in it, as a node that died mid-seal leaves one.
	guest.onSuspend = func() {
		if err := os.WriteFile(filepath.Join(dir, "."+generationMemoryFile+".partial"), []byte("x"), 0o600); err != nil {
			panic(err)
		}

		if err := os.Chmod(filepath.Dir(dir), 0o500); err != nil {
			panic(err)
		}
	}

	// A DIRECTORY GONE NEEDS NOTHING: the undo asked again takes it.
	t.Cleanup(func() {
		if err := os.Chmod(filepath.Dir(dir), 0o700); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})

	_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "directory is left") {
		t.Fatalf("an undo that left its directory = %v, want could-not-tell for it", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("the directory left holds %v (%v), want nothing", entries, err)
	}

	// ASKED AGAIN AS THE SAME GENERATION, its directory now let go of, it reaches its guest again,
	// which answers the attempt it ended as it did (a real barrier never runs it again), and the
	// suspension is undone with nothing left.
	if err := os.Chmod(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}

	guest.mu.Lock()
	guest.onSuspend = nil
	guest.mu.Unlock()

	before := len(guest.asked())

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Errorf("the generation asked again after an undo that left its directory = %v, want ErrSuspendAborted", err)
	}

	if asked := guest.asked(); len(asked) <= before {
		t.Errorf("the generation asked again never reached its guest: %q", asked)
	}

	assertUndone(t, h)
}

// A SCRATCH IS PROVED STILL THE SCRATCH BEFORE THE CAPTURE IS READ FROM IT (#514): a mount point
// that no longer holds the scratch when the capture is sealed is undone, and nothing is sealed.
func TestASuspensionWhoseScratchIsGoneBeforeItsSealIsUndone(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	sealer := &countingSealer{}
	proved := h.p.scratchMounted

	var asked int

	h.p.scratchMounted = func(root, target, device string) error {
		asked++
		if asked > 1 {
			return errors.New("another filesystem since")
		}

		return proved(root, target, device)
	}

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: sealer,
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "another filesystem since") {
		t.Fatalf("a suspension whose scratch was gone before its seal = %v, want undone for it", err)
	}

	if asked != 2 {
		t.Errorf("the scratch was proved %d times, want at its mount and before its seal", asked)
	}

	if n := sealer.sealed.Load(); n != 0 {
		t.Errorf("%d files were sealed from a scratch not proved again", n)
	}

	assertUndone(t, h)
}

// AN UNDO THAT CANNOT FIND ITS VMM KEEPS ITS SCRATCH (#514): whether the scratch is still mounted
// inside the VMM cannot be told, so it is not removed, and the answer is could-not-tell.
func TestAnUndoThatCannotFindItsVMMIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, _, _, host, mounts := suspendTestHarness(t)
	h.p.scratchMounted = func(string, string, string) error { return errors.New("another filesystem") }

	var asked int

	h.p.vmmProcess = func(jail) (int, error) {
		asked++
		if asked > 1 {
			return 0, errors.New("its process could not be read")
		}

		return theVMMPID, nil
	}

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) ||
		!strings.Contains(err.Error(), "find the VMM to unmount its scratch") {
		t.Fatalf("an undo that could not find its VMM = %v, want could-not-tell for it", err)
	}

	if calls := mounts.asked(); len(calls) != 1 || host.index(dmsetupBinary, "remove", "--retry",
		scratchMapperPrefix+theLease) >= 0 {
		t.Errorf("the scratch of a VMM that could not be found was taken: asked %q in its namespace", calls)
	}

	if _, err := os.Stat(filepath.Join(h.p.jailFor(theInstance).root(), scratchMount)); err != nil {
		t.Errorf("the mount point of a scratch kept was removed: %v", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Scratch == nil || res.Suspend == nil {
		t.Errorf("the jail no longer records the scratch and the suspension: %+v, %v", res, err)
	} else if res.Scratch.FileIno == 0 {
		// THE FILE'S IDENTITY IS IN THE JAIL (#1845), which a loop over it is let go by.
		t.Errorf("the jail records the scratch without its file's identity: %+v", *res.Scratch)
	}
}

// countingSealer is hexSealer, counting what it seals.
type countingSealer struct {
	hexSealer
	sealed atomic.Int32
}

func (c *countingSealer) Seal(generation, field string, dst io.Writer) (io.WriteCloser, error) {
	c.sealed.Add(1)

	return c.hexSealer.Seal(generation, field, dst)
}

// AN UNDO RESUMES ITS VMM ONLY ONCE IT ANSWERS PAUSED, AND PROVES IT RUNNING AFTER (#514): a VMM
// that answers its resume and stays paused is no undo, and the answer is could-not-tell.
func TestAnUndoWhoseVMMStaysPausedIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.refuse = map[string]string{"/snapshot/create": "no room on the scratch"}
	vmm.v.stayPausedOnResume = true
	vmm.v.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "not running again") {
		t.Fatalf("an undo whose VMM stayed paused = %v, want could-not-tell for it", err)
	}

	guest.mu.Lock()
	dials := guest.dials
	guest.mu.Unlock()

	if asked := guest.asked(); len(asked) != 1 || dials != 1 {
		t.Errorf("the guest of a VMM still paused was asked %q in %d dials, want its suspend alone", asked, dials)
	}
}

// A PAUSE WHOSE ANSWER WAS LOST IS UNDONE, AND UNDONE AGAIN (#514): it may land after the undo, so
// the suspension stays recorded and the answer is could-not-tell; the next ask undoes it again,
// resuming a pause that landed, and only then answers it aborted.
func TestASuspensionWhosePauseAnswerWasLostIsUndoneAgain(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.dropPauseAnswer = true
	vmm.v.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "may yet land") {
		t.Fatalf("a suspension whose pause answer was lost = %v, want could-not-tell for it", err)
	}

	if res, err := resourcesOf(h.p.jailFor(theInstance)); err != nil || res.Suspend == nil {
		t.Fatalf("its jail no longer records the suspension: %+v, %v", res.Suspend, err)
	}

	if states := vmm.since(); len(states) == 0 || states[len(states)-1] != "Resumed" {
		t.Errorf("the VMM was moved to %q, want it resumed last", states)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want its suspend then its release", asked)
	}

	// THE PAUSE LANDS LATE; the next ask resumes it and answers the suspension aborted.
	vmm.v.mu.Lock()
	vmm.v.dropPauseAnswer, vmm.v.state = false, "Paused"
	vmm.v.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("the suspension asked again after its pause landed late = %v, want ErrSuspendAborted", err)
	}

	if state := vmm.v.currentState(); state != "Running" {
		t.Errorf("the VMM whose pause landed late is %s, want running", state)
	}

	assertUndone(t, h)
}

// A SEAL'S TEMPORARY LEFT IN A GENERATION'S DIRECTORY IS NO WRITE (#514): a seal that died leaves
// one, which refuses nothing, and the suspension asked as that generation is carried out.
func TestASuspensionOverASealsTemporaryIsCarriedOut(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	dir, err := h.p.prepareGenerationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "."+generationMemoryFile+".partial"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); err != nil {
		t.Fatalf("a suspension over a seal's temporary = %v, want it carried out", err)
	}
}

// A PAUSE THE VMM REFUSED IS UNDONE IN ONE ASK (#514): a refusal was handled, so nothing can land
// after the undo, which resumes a VMM the refused request paused all the same.
func TestASuspensionWhosePauseWasRefusedIsUndoneAtOnce(t *testing.T) {
	t.Parallel()

	h, _, vmm, _, _ := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.losePauseAnswer = true
	vmm.v.mu.Unlock()

	if _, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	}); !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose pause was refused = %v, want ErrSuspendAborted", err)
	}

	if state := vmm.v.currentState(); state != "Running" {
		t.Errorf("the VMM whose pause was refused is %s, want running", state)
	}

	assertUndone(t, h)
}

// A PAUSE IS ASKED UNCANCELLED, WHATEVER THE SUSPENSION'S CALLER DOES (#514): a caller that gives up
// as its guest answers the barrier still has its VMM paused, which the undo, on a context of its
// own, resumes, and the suspension is answered undone, never left with a pause that may land.
func TestASuspensionWhoseCallerGivesUpStillPausesAndIsUndone(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	guest.mu.Lock()
	guest.onSuspend = cancel
	guest.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(ctx, provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose caller gave up at its pause = %v, want it undone", err)
	}

	if states := vmm.since(); len(states) < 2 || states[0] != "Paused" || states[len(states)-1] != "Resumed" {
		t.Errorf("the VMM was moved to %q, want paused, then resumed by the undo", states)
	}

	assertUndone(t, h)
}

// A SUSPENSION RUNS ONLY ON A VMM THAT KEEPS ITS GUEST'S VSOCK ACROSS A PAUSE (#514, firecracker#6100):
// v1.16.2 or later, as the binary the jailer is given answers; an older one, a prerelease of
// v1.16.2, an answer that cannot be read and no answer are each refused.
func TestASuspensionRunsOnlyOnAVMMThatKeepsItsGuestsVsockAcrossAPause(t *testing.T) {
	t.Parallel()

	for answer, says := range map[string]string{
		"Firecracker v1.16.2\n":      "",
		"Firecracker v1.17.0\n":      "",
		"Firecracker v1.16.1\n":      "needs Firecracker v1.16.2",
		"Firecracker v1.16.2-rc.1\n": "needs Firecracker v1.16.2",
		"Firecracker (unreleased)\n": "cannot read",
		"":                           "could not be told",
	} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			ran := h.p.run
			h.p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
				if bin == h.p.execPath && len(args) == 1 && args[0] == "--version" {
					if answer == "" {
						return nil, errors.New("exec: no such file")
					}

					return []byte(answer), nil
				}

				return ran(ctx, bin, args)
			}

			err := h.p.SuspendReady(t.Context())

			switch {
			case says == "" && err != nil:
				t.Errorf("SuspendReady of %q = %v, want nil", answer, err)
			case says != "" && (err == nil || !strings.Contains(err.Error(), says)):
				t.Errorf("SuspendReady of %q = %v, want refused saying %q", answer, err, says)
			}

			// PROVED TOO OLD, OR ANSWERED UNREADABLY EVERY TIME, IS UNSUPPORTED; NO ANSWER IS NOT.
			if unsupported := errors.Is(err, provider.ErrSuspendUnsupported); unsupported != (says != "" &&
				says != "could not be told") {
				t.Errorf("SuspendReady of %q = %v: unsupported %t, want it only for a version it read and refused",
					answer, err, unsupported)
			}
		})
	}
}

// A SUSPENSION ON A VMM THAT LOSES ITS GUEST'S VSOCK ACROSS A PAUSE IS REFUSED UNTOUCHED (#514): whatever
// its node said, it is refused before its guest is asked anything.
func TestASuspensionOnAnOldVMMIsRefusedUntouched(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	ran := h.p.run
	h.p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if bin == h.p.execPath && len(args) == 1 && args[0] == "--version" {
			return []byte("Firecracker v1.16.1\n"), nil
		}

		return ran(ctx, bin, args)
	}

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "needs Firecracker v1.16.2") {
		t.Fatalf("a suspension on v1.16.1 = %v, want it refused for it", err)
	}

	if asked := guest.asked(); len(asked) != 0 || len(vmm.since()) != 0 {
		t.Errorf("a refused suspension touched its guest: asked %q, moved %q", asked, vmm.since())
	}

	assertUndone(t, h)
}

// A SUSPENSION ITS OWNER ASKED TO END ITS HOLDERS ASKS ITS GUEST SO, AND ANSWERS WHOM IT ENDED (#514 (d)):
// the guest is asked with its end-holders word, the holders it ended are its evidence's and its
// record's, and a suspension asked again after it finished answers them again.
func TestASuspensionAskedToEndItsHoldersAnswersWhomItEnded(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Suspended,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner/notes"}}}

	req := provider.SuspendRequest{Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
		EndHolders: true}

	ev, teardown, err := h.p.SuspendWorkspace(t.Context(), req)
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("SuspendWorkspace = %v, %v", teardown, err)
	}

	// AND WHAT A REFUSAL ENDED, ASKED OF A FORK AT THIS BILLET'S REVISION (#1685).
	want := guestcheckout.RequestSuspend + " " + theNextGeneration + " " + guestcheckout.RequestEndHolders + " " +
		guestcheckout.RequestSaysEnded
	if asked := guest.asked(); len(asked) != 1 || asked[0] != want {
		t.Errorf("the guest was asked %q, want %q", asked, want)
	}

	if ev.Ended == nil || len(ev.Ended.Named) != 1 || ev.Ended.Named[0].PID != 41 || ev.Ended.Named[0].Command != "vim" {
		t.Fatalf("the suspension answers it ended %+v, want the holder its guest ended", ev.Ended)
	}

	// KEPT APART FROM THE RECORD, whose strict reader an earlier billet holds to the fields it knew.
	raw, _, found, err := h.p.readGenerationRecord(theWorkspaceID, theNextGeneration)
	if err != nil || !found || strings.Contains(string(raw), "vim") {
		t.Fatalf("the generation's record = %s, %t, %v; want one naming no holder", raw, found, err)
	}

	if kept := h.p.generationEnded(theWorkspaceID, theNextGeneration); kept == nil || kept.Named[0].PID != 41 {
		t.Fatalf("the generation keeps it ended %+v, want the holder its guest ended", kept)
	}

	again, _, err := h.p.SuspendWorkspace(t.Context(), req)
	if err != nil || again.Ended == nil || again.Ended.Named[0].PID != 41 {
		t.Errorf("the suspension asked again answers %+v, %v; want the holder its guest ended", again.Ended, err)
	}
}

// AND ONE THAT ENDED THEM AND THEN FAILED ANSWERS THEM WITH ITS ABORT (#514 (d)): they are gone, whether
// or not the suspension is, and the jail recorded them before its VMM was paused.
func TestASuspensionThatEndedItsHoldersAndFailedAnswersThem(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Suspended,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner/notes"}}}

	vmm.v.mu.Lock()
	vmm.v.losePauseAnswer = true
	vmm.v.mu.Unlock()

	_, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{Instance: theInstance,
		Generation: theNextGeneration, Sealer: hexSealer{}, EndHolders: true})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose pause was refused = %v, want ErrSuspendAborted", err)
	}

	ended, ok := errors.AsType[*provider.HoldersEnded](err)
	if !ok || len(ended.Holders.Named) != 1 || ended.Holders.Named[0].PID != 41 {
		t.Errorf("an aborted suspension that ended its holders carries %+v, want the holder its guest ended", ended)
	}

	if strings.Contains(err.Error(), "vim") || strings.Contains(err.Error(), "/home/runner") {
		t.Errorf("an aborted suspension says %q, which quotes its guest", err)
	}

	assertUndone(t, h)
}

// HOLDERS A GUEST NAMES WHEN NOBODY ASKED IT TO END THEM ARE NONE IT ENDED (#514 (d)): a suspension that did
// not ask answers it ended nothing, whatever its guest said.
func TestASuspensionThatDidNotAskEndedNoHolders(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Suspended,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner/notes"}}}

	ev, _, err := h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{Instance: theInstance,
		Generation: theNextGeneration, Sealer: hexSealer{}})
	if err != nil || ev.Ended != nil {
		t.Errorf("a suspension that did not ask answers %v, ended %+v; want nothing ended", err, ev.Ended)
	}
}

// AN UNDO THAT CANNOT BE PROVED STILL ANSWERS THE HOLDERS ITS GUEST ENDED, AND SO DOES THE UNDO ASKED AGAIN
// (#514 (d)): they are gone whatever the undo proves, and the jail keeps them until it is proved.
func TestAnUnprovedUndoAnswersTheHoldersItsGuestEnded(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Suspended,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner/notes"}}}

	vmm.v.mu.Lock()
	vmm.v.losePauseAnswer = true
	vmm.v.mu.Unlock()

	h.disk.mu.Lock()
	h.disk.suspensionFails = map[string]error{"unsnapshot ": errors.New("ceph: timed out")}
	h.disk.mu.Unlock()

	req := provider.SuspendRequest{Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
		EndHolders: true}

	_, _, err := h.p.SuspendWorkspace(t.Context(), req)
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose undo failed = %v, want could-not-tell", err)
	}

	if ended, ok := errors.AsType[*provider.HoldersEnded](err); !ok || ended.Holders.Named[0].PID != 41 {
		t.Errorf("an unproved undo carries %+v, want the holder its guest ended", ended)
	}

	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	_, _, err = h.p.SuspendWorkspace(t.Context(), req)
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("the undo asked again = %v, want ErrSuspendAborted", err)
	}

	if ended, ok := errors.AsType[*provider.HoldersEnded](err); !ok || ended.Holders.Named[0].PID != 41 {
		t.Errorf("the undo asked again carries %+v, want the holder its guest ended", ended)
	}
}

// A JAIL'S RECORD OF A SUSPENSION NAMING HOLDERS BILLET WOULD NOT WRITE IS NOT ITS RECORD (#514 (d)).
func TestAJailRecordNamingHoldersBilletWouldNotWriteIsRefused(t *testing.T) {
	t.Parallel()

	res := resources{Workspace: &workspaceRecord{WorkspaceID: theWorkspaceID}}
	ok := suspendRecord{Workspace: theWorkspaceID, Generation: theNextGeneration, Phase: suspendBegun}

	if err := ok.check(res); err != nil {
		t.Fatalf("a record naming no holders = %v", err)
	}

	for name, ended := range map[string]*homeHolders{
		"none named":    {},
		"a pid of none": {Named: []workspace.Holder{{PID: 0, User: "u", Command: "c", Path: "/p"}}},
	} {
		bad := ok
		bad.Ended = ended

		if err := bad.check(res); err == nil {
			t.Errorf("a record ending %s was taken as one billet writes", name)
		}
	}
}

// THE HOLDERS A SUSPENSION ENDED ARE ANSWERED WHOLE AT THEIR BOUNDS (#514 (d)): eight, each name as long as
// a guest may write it and escaped by JSON at every byte, answered by the suspension and by one asked
// again once its jail is gone.
func TestASuspensionAnswersTheHoldersItEndedWholeAtTheirBounds(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)

	long := strings.Repeat("<", guestcheckout.MaxName)
	ended := make([]guestcheckout.Holder, guestcheckout.MaxHolders)

	for i := range ended {
		ended[i] = guestcheckout.Holder{PID: 41 + i, User: long, Command: long, Path: long}
	}

	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Suspended, Holders: ended, HoldersMore: 2}

	req := provider.SuspendRequest{Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{},
		EndHolders: true}

	ev, _, err := h.p.SuspendWorkspace(t.Context(), req)
	if err != nil || ev.Ended == nil || ev.Ended.Count() != guestcheckout.MaxHolders+2 {
		t.Fatalf("the suspension answers %v, ended %+v; want all eight and two more", err, ev.Ended)
	}

	again, err := h.p.suspendedBefore(theNextGeneration, theLease)
	if err != nil || again.Ended == nil || again.Ended.Count() != guestcheckout.MaxHolders+2 {
		t.Errorf("asked again once its jail is gone, it answers %v, ended %v; want all eight and two more", err,
			again.Ended != nil)
	}
}

// A SUSPENSION ITS GUEST REFUSED PARTWAY THROUGH ENDING ITS HOLDERS CARRIES WHAT IT ENDED (#1685): a fork
// whose barrier says it is asked to, and the holders it ended come up as a suspension's ended holders,
// beside those it was refused for; one older is never asked, since it would refuse the request whole.
func TestARefusedSuspensionCarriesTheHoldersItsGuestEnded(t *testing.T) {
	t.Parallel()

	ended := []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner"}}
	left := []guestcheckout.Holder{{PID: 42, User: "runner", Command: "bash", Path: "/home/runner"}}

	for name, c := range map[string]struct {
		revision int
		asks     bool
	}{
		"a fork that says it":  {guesthold.SaysEndedRevision, true},
		"a fork older than it": {guesthold.SaysEndedRevision - 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, _, _, _ := suspendTestHarness(t)
			guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders,
				Holders: left}

			if c.asks {
				guest.suspendAnswer.Ended = ended
			}

			j := h.p.jailFor(theInstance)

			res, err := resourcesOf(j)
			if err != nil {
				t.Fatal(err)
			}

			res.Unique.Barrier = c.revision

			if err := h.p.writeResources(j, res); err != nil {
				t.Fatal(err)
			}

			_, _, err = h.p.SuspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: hexSealer{}, EndHolders: true,
			})
			if !errors.Is(err, provider.ErrSuspendAborted) {
				t.Fatalf("a refused suspension = %v, want ErrSuspendAborted", err)
			}

			asked := guest.asked()
			if len(asked) == 0 || strings.HasSuffix(asked[0], " "+guestcheckout.RequestSaysEnded) != c.asks {
				t.Fatalf("the guest was asked %q, want what it ended asked: %t", asked, c.asks)
			}

			refused, ok := errors.AsType[*provider.HoldersRefused](err)
			if !ok || len(refused.Holders.Named) != 1 || refused.Holders.Named[0].PID != 42 {
				t.Errorf("the refusal carries %+v, want the holder it was refused for", refused)
			}

			gone, ok := errors.AsType[*provider.HoldersEnded](err)
			switch {
			case c.asks && (!ok || len(gone.Holders.Named) != 1 || gone.Holders.Named[0].PID != 41):
				t.Errorf("the refusal carries ended %+v (%t), want the holder its guest ended", gone, ok)
			case !c.asks && ok:
				t.Errorf("a fork never asked what it ended carries ended %+v", gone)
			}
		})
	}
}
