package firecracker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/junioryono/billet/internal/guestcheckout"
	"github.com/junioryono/billet/internal/provider"
)

// barrierGuest is a guest's checkout service that answers a suspension's barrier as a test
// scripts it: suspend with suspendAnswer, unsuspend with woken, recording every request.
type barrierGuest struct {
	mu            sync.Mutex
	suspendAnswer guestcheckout.Report
	requests      []string
}

func (g *barrierGuest) dial(context.Context, string) (io.ReadWriteCloser, error) {
	node, guest := net.Pipe()

	go func() {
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
		case strings.HasPrefix(request, guestcheckout.RequestUnsuspend+" "):
			answer = guestcheckout.Report{State: guestcheckout.Woken}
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

// prefixSealer seals by framing what is written with the generation and the field, so a test
// can tell a sealed file from the plaintext it was given.
type prefixSealer struct{}

func (prefixSealer) Seal(generation, field string, dst io.Writer) (io.WriteCloser, error) {
	if _, err := fmt.Fprintf(dst, "sealed %s %s\n", generation, field); err != nil {
		return nil, err
	}

	return &sealedStream{dst: dst}, nil
}

func (prefixSealer) Open(_, _ string, src io.Reader) (io.Reader, error) { return src, nil }

type sealedStream struct{ dst io.Writer }

func (s *sealedStream) Write(b []byte) (int, error) { return s.dst.Write(b) }

func (s *sealedStream) Close() error {
	_, err := io.WriteString(s.dst, "\nend\n")

	return err
}

// mountsInVMM records each mount and unmount asked inside a VMM's namespace.
type mountsInVMM struct {
	mu    sync.Mutex
	calls []string
}

func (m *mountsInVMM) mount(pid int, device, target string, uid, gid int) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.calls = append(m.calls, fmt.Sprintf("mount %s %s %d:%d", device, target, uid, gid))

	return nil
}

func (m *mountsInVMM) unmount(pid int, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.calls = append(m.calls, "unmount "+target)

	return nil
}

func (m *mountsInVMM) asked() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Clone(m.calls)
}

// theNextGeneration is the generation a test's suspension captures.
const theNextGeneration = "aa11bb22cc33dd44ee55ff6600778899"

// suspendTestHarness is a workspace launched, released and holding its checkout, on a node
// that keeps generations and makes scratch through scripted commands, whose guest answers its
// barrier as guest does.
func suspendTestHarness(t *testing.T) (*harness, *barrierGuest, *vmmStates, *scratchHost, *mountsInVMM) {
	t.Helper()

	h, _, vmm := checkoutGuestHarness(t, guestcheckout.Report{State: guestcheckout.Saved})

	guest := &barrierGuest{suspendAnswer: guestcheckout.Report{State: guestcheckout.Suspended}}
	h.p.checkoutDialer = guest.dial

	h.p.generationsDir, h.p.scratchDir, h.p.mapperDir, h.p.sysBlock = t.TempDir(), t.TempDir(), t.TempDir(),
		t.TempDir()
	h.p.dmCrypt = t.TempDir()

	host := &scratchHost{loop: "/dev/loop7", sysBlock: h.p.sysBlock, other: "/var/lib/other/disk.img"}

	ran := h.p.run
	h.p.run = func(ctx context.Context, bin string, args []string) ([]byte, error) {
		if bin == losetupBinary || bin == dmsetupBinary || bin == mkfsExt4Binary {
			return host.run(ctx, bin, args)
		}

		return ran(ctx, bin, args)
	}
	h.p.runInput = host.runInput

	looked := h.p.lookPath
	h.p.lookPath = func(bin string) (string, error) {
		if bin == losetupBinary || bin == dmsetupBinary || bin == mkfsExt4Binary {
			return "/usr/sbin/" + bin, nil
		}

		return looked(bin)
	}

	mounts := &mountsInVMM{}
	h.p.mountInVMM, h.p.unmountInVMM = mounts.mount, mounts.unmount

	// THE FAKE VMM IS NO PROCESS: its pid is the test's own, and its view of its chroot the jail's.
	root := h.p.jailFor(theInstance).root()
	h.p.vmmProcess = func(jail) (int, error) { return os.Getpid(), nil }
	h.p.vmmRoot = func(int) string { return root }
	h.p.freeBytes = func(string) (uint64, uint64, error) { return 1 << 50, 1, nil }

	return h, guest, vmm, host, mounts
}

// A SUSPENSION ASKS ITS GUEST FIRST, PAUSES IT, SNAPSHOTS BOTH ITS DISKS, CAPTURES IT ONTO A
// SCRATCH MOUNTED IN THE VMM'S OWN NAMESPACE, SEALS WHAT IT CAPTURED, RECORDS IT AND ONLY THEN
// RENAMES ITS ROOT AND STOPS IT (#514): the answer is the record's evidence, the VMM was never
// resumed, the sealed files hold no plaintext, the scratch is gone, and the root's stamp moved
// to its suspended name.
func TestASuspensionCapturesSealsAndRecordsBeforeItStops(t *testing.T) {
	t.Parallel()

	h, guest, vmm, host, mounts := suspendTestHarness(t)

	ev, teardown, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	})
	if err != nil || teardown != provider.TeardownStopped {
		t.Fatalf("suspendWorkspace = %v, %v", teardown, err)
	}

	if ev.Missing() != "" || ev.Generation != theNextGeneration || ev.Source != theLease ||
		ev.Workspace != theWorkspaceID {
		t.Errorf("the suspension's evidence = %+v", ev)
	}

	if asked := guest.asked(); !slices.Equal(asked, []string{guestcheckout.RequestSuspend + " " + theNextGeneration}) {
		t.Errorf("the guest was asked %q, want its suspend alone", asked)
	}

	if states := vmm.since(); !slices.Equal(states, []string{"Paused"}) {
		t.Errorf("the VMM was moved to %q, want paused and never resumed", states)
	}

	body, ok := vmm.v.bodyPut("/snapshot/create")
	if !ok || body["snapshot_path"] != "/"+scratchMount+"/"+suspendStateFile ||
		body["mem_file_path"] != "/"+scratchMount+"/"+suspendMemoryFile {
		t.Errorf("the VMM was asked to capture into %v, want the scratch's mount", body)
	}

	if calls := mounts.asked(); len(calls) != 1 ||
		!strings.HasPrefix(calls[0], "mount /"+scratchNode+" /"+scratchMount+" ") {
		t.Errorf("inside the VMM's namespace billet asked %q, want the scratch mounted once", calls)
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

	dir, err := h.p.generationDir(theWorkspaceID, theNextGeneration)
	if err != nil {
		t.Fatal(err)
	}

	for _, file := range []string{generationStateFile, generationMemoryFile} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || !bytes.HasPrefix(raw, []byte("sealed "+theNextGeneration+" ")) ||
			!bytes.HasSuffix(raw, []byte("\nend\n")) {
			t.Errorf("%s is not sealed whole: %q, %v", file, raw, err)
		}
	}

	if _, found, err := h.p.Find(t.Context(), theInstance); err != nil || found {
		t.Errorf("the suspended workspace's VMM is still there: %t, %v", found, err)
	}

	if host.index(dmsetupBinary, "remove", "--retry", scratchMapperPrefix+theLease) < 0 {
		t.Error("the scratch's mapping was never removed")
	}

	// ASKED AGAIN, ITS JAIL GONE: answered from its record, never captured twice.
	again, teardown, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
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

	_, teardown, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || teardown != provider.TeardownRequested {
		t.Fatalf("a refused suspension = %v, %v; want ErrSuspendAborted", teardown, err)
	}

	if !strings.Contains(err.Error(), "2 processes holding") {
		t.Errorf("a refused suspension says %q, want how many hold the home", err)
	}

	if asked := guest.asked(); len(asked) != 2 || !strings.HasPrefix(asked[1], guestcheckout.RequestUnsuspend+" ") {
		t.Errorf("the guest was asked %q, want its suspend then its release", asked)
	}

	if states := vmm.since(); slices.Contains(states, "Paused") && states[len(states)-1] != "Resumed" {
		t.Errorf("the VMM was left %q", states)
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

	_, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose capture failed = %v, want ErrSuspendAborted", err)
	}

	if calls := mounts.asked(); len(calls) != 2 || calls[1] != "unmount /"+scratchMount {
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

			_, _, err = h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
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

	if _, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	}); err == nil || errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose rename was refused = %v, want could-not-tell", err)
	}

	_, rec, found, err := h.p.readGenerationRecord(theWorkspaceID, theNextGeneration)
	if err != nil || !found {
		t.Fatalf("the record of a suspension past its point of no return = %t, %v", found, err)
	}

	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	ev, teardown, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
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
}

// orderedDisk is a device written back, which records whether the store had been asked to
// snapshot anything when it was.
type orderedDisk struct {
	h       *harness
	device  string
	written *[]string
	mu      *sync.Mutex
}

func (d orderedDisk) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	snapshotted := slices.ContainsFunc(d.h.disk.calledSuspensions(), func(c string) bool {
		return strings.HasPrefix(c, "snapshot")
	})

	*d.written = append(*d.written, fmt.Sprintf("%s snapshotted=%t", d.device, snapshotted))

	return nil
}

func (orderedDisk) Close() error { return nil }

// BOTH DISKS ARE WRITTEN BACK BEFORE EITHER IS SNAPSHOTTED (#514): an unflushed write leaves a
// snapshot's diff clean (measured on Ceph 20.2.0), so a snapshot asked first would keep a root and
// a checkout without what the guest's memory remembers writing.
func TestASuspensionWritesBackBothDisksBeforeItsSnapshots(t *testing.T) {
	t.Parallel()

	h, _, _, _, _ := suspendTestHarness(t)

	var (
		mu      sync.Mutex
		written []string
	)

	h.p.openDisk = func(device string) (diskHandle, error) {
		return orderedDisk{h: h, device: device, written: &written, mu: &mu}, nil
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	shape, err := shapeOf(h.p.jailFor(theInstance))
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	}); err != nil {
		t.Fatalf("suspendWorkspace: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	for _, device := range []string{shape.Device, res.CheckoutDevice} {
		if !slices.Contains(written, device+" snapshotted=false") {
			t.Errorf("%s was not written back before the snapshots: %q", device, written)
		}
	}
}

// A HOST THAT CANNOT HOLD THE SUSPENSION, OR MAKE ITS SCRATCH, REFUSES IT BEFORE ITS GUEST IS
// TOUCHED (#514): too little room for the scratch and the sealed files together, or no dmsetup.
func TestASuspensionAHostCannotHoldIsRefusedBeforeItsGuestIsTouched(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(h *harness){
		"too little room": func(h *harness) {
			h.p.freeBytes = func(string) (uint64, uint64, error) { return 3 << 30, 1, nil }
		},
		"no dmsetup": func(h *harness) {
			looked := h.p.lookPath
			h.p.lookPath = func(bin string) (string, error) {
				if bin == dmsetupBinary {
					return "", &exec.Error{Name: bin, Err: exec.ErrNotFound}
				}

				return looked(bin)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, guest, vmm, _, _ := suspendTestHarness(t)
			set(h)

			_, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
				Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
			})
			if !errors.Is(err, provider.ErrSuspendAborted) {
				t.Fatalf("a suspension on a host with %s = %v, want ErrSuspendAborted", name, err)
			}

			if asked := guest.asked(); len(asked) != 0 || len(vmm.since()) != 0 {
				t.Errorf("a refused suspension touched its guest: asked %q, moved %q", asked, vmm.since())
			}

			assertUndone(t, h)
		})
	}
}

// A CAPTURED FILE LARGER THAN ITS GUEST COULD WRITE IS NEVER SEALED (#514): the suspension is
// undone, its guest let go.
func TestASuspensionWhoseCaptureIsTooLargeIsUndone(t *testing.T) {
	t.Parallel()

	h, guest, vmm, _, _ := suspendTestHarness(t)

	vmm.v.mu.Lock()
	vmm.v.onCreate = func(root string) {
		if err := os.Truncate(filepath.Join(root, scratchMount, suspendStateFile), maxCapturedState+1); err != nil {
			panic(err)
		}
	}
	vmm.v.mu.Unlock()

	_, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	})
	if !errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "of at most") {
		t.Fatalf("a suspension whose capture is too large = %v, want undone for it", err)
	}

	if asked := guest.asked(); len(asked) != 2 {
		t.Errorf("the guest was asked %q, want its suspend then its release", asked)
	}

	assertUndone(t, h)
}

// AN UNDO THAT CANNOT BE PROVED IS COULD-NOT-TELL, NEVER ErrSuspendAborted (#514): the jail keeps
// its record of the suspension, so the undo asked again begins where this one stopped, and the
// guest is not let go of while a snapshot of its disk may remain.
func TestASuspensionWhoseUndoFailsIsCouldNotTell(t *testing.T) {
	t.Parallel()

	h, guest, _, _, _ := suspendTestHarness(t)
	guest.suspendAnswer = guestcheckout.Report{State: guestcheckout.Unsettled, Why: guestcheckout.WhyHolders,
		Holders: []guestcheckout.Holder{{PID: 41, User: "runner", Command: "vim", Path: "/home/runner"}}}

	h.disk.mu.Lock()
	h.disk.suspensionFails = map[string]error{"unsnapshot ": errors.New("ceph: timed out")}
	h.disk.mu.Unlock()

	_, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	})
	if err == nil || errors.Is(err, provider.ErrSuspendAborted) {
		t.Fatalf("a suspension whose undo failed = %v, want could-not-tell", err)
	}

	if asked := guest.asked(); len(asked) != 1 {
		t.Errorf("the guest was asked %q, want its suspend alone while its undo is not proved", asked)
	}

	res, err := resourcesOf(h.p.jailFor(theInstance))
	if err != nil || res.Suspend == nil {
		t.Fatalf("an undo not proved left the jail recording %+v, %v; want the suspension kept", res.Suspend, err)
	}

	// ASKED AGAIN, THE UNDO IS FINISHED.
	h.disk.mu.Lock()
	h.disk.suspensionFails = nil
	h.disk.mu.Unlock()

	if _, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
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

	if _, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	}); err == nil || errors.Is(err, provider.ErrSuspendAborted) || !strings.Contains(err.Error(), "not begun beside") {
		t.Errorf("a suspension as another generation beside one recorded = %v", err)
	}

	if asked := guest.asked(); len(asked) != 0 {
		t.Errorf("a suspension as another generation asked its guest %q", asked)
	}

	// THE ONE RECORDED, ASKED AGAIN WITH NO RECORD OF ITS GENERATION, IS UNDONE.
	if _, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theSuspension, Sealer: prefixSealer{},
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

	if ev, _, err := h.p.suspendWorkspace(t.Context(), provider.SuspendRequest{
		Instance: theInstance, Generation: theNextGeneration, Sealer: prefixSealer{},
	}); err == nil {
		t.Errorf("a suspension with no jail was answered from another compute's record: %+v", ev)
	}
}
