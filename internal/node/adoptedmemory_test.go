package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/usage"
)

// adoptedHost is a runner that has adopted one running guest, whose process, pid 4242
// started at 77, and cgroup are files under root.
type adoptedHost struct {
	r     *Runner
	p     *measuredProvider
	root  string
	lease string
}

func (h *adoptedHost) write(t *testing.T, file, body string) {
	t.Helper()

	path := filepath.Join(h.root, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// started writes the guest's process as one that started at start.
func (h *adoptedHost) started(t *testing.T, start int) {
	t.Helper()

	h.write(t, "proc/4242/stat", fmt.Sprintf("4242 (firecracker) S%s %d 0 0\n", strings.Repeat(" 0", 18), start))
}

// heldPages is a memory.stat of a guest holding anon and shmem beside its file pages.
func heldPages(anon, shmem int) string {
	return fmt.Sprintf("anon %d\nfile 90000\nshmem %d\ninactive_anon 0\nactive_anon %d\n", anon, shmem, anon+shmem)
}

func adoptGuest(t *testing.T, targetErr error) *adoptedHost {
	t.Helper()

	root := t.TempDir()
	p := &measuredProvider{
		fakeProvider: &fakeProvider{kind: config.ProviderDocker}, root: root, targetErr: targetErr,
		target: &provider.UsageTarget{CgroupDir: "/cg/guest", PID: 4242, PIDStart: 77},
	}
	a, host := newAllocatorWithHost(t)
	lease := assignedLease(t, a)
	before := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := before.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, RunID: 101, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	h := &adoptedHost{r: New(a, host, &fakeJIT{setID: 7}, p, nil), p: p, root: root, lease: lease.ID}
	h.r.counters = usage.Reader{Root: root}
	h.started(t, 77)
	h.write(t, "cg/guest/memory.stat", heldPages(5000, 40))
	if err := h.r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	return h
}

// AN ADOPTED GUEST'S MEMORY IS READ FROM ITS ADOPTION, AND ONLY WHILE ITS OWN PROCESS
// RUNS (#2564): not once its pid is another process's or gone, or its cgroup cannot be
// read, and it is never named as a guest this process launched.
func TestAnAdoptedGuestsMemoryIsReadOnlyWhileItsProcessRuns(t *testing.T) {
	h := adoptGuest(t, nil)
	if got := h.r.AdoptedMemory(); len(got) != 1 || got[h.lease] != 5040 {
		t.Fatalf("read %v, want 5040 for %s", got, h.lease)
	}
	if got := h.r.RunningLeases(); len(got) != 0 {
		t.Fatalf("an adopted guest was named as launched: %v", got)
	}

	h.write(t, "cg/guest/memory.stat", heldPages(7000, 0))
	if got := h.r.AdoptedMemory(); got[h.lease] != 7000 {
		t.Fatalf("read %v after the guest grew, want 7000", got)
	}

	// ADOPTED AGAIN, as every registration does: still read, and not asked about again.
	asked := h.p.targets.Load()
	if err := h.r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if got := h.r.AdoptedMemory(); got[h.lease] != 7000 || h.p.targets.Load() != asked {
		t.Fatalf("adopted again it read %v after %d more questions", got, h.p.targets.Load()-asked)
	}

	h.started(t, 78)
	if got := h.r.AdoptedMemory(); len(got) != 0 {
		t.Fatalf("a pid another process took answered %v", got)
	}

	h.started(t, 77)
	if err := os.Remove(filepath.Join(h.root, "cg", "guest", "memory.stat")); err != nil {
		t.Fatal(err)
	}
	if got := h.r.AdoptedMemory(); len(got) != 0 {
		t.Fatalf("an unread cgroup answered %v", got)
	}
}

// A GUEST WHOSE PROCESS THE BACKEND COULD NOT PROVE IS LEFT OUT, and asked about again
// at each tend until it is proved, then no more.
func TestAGuestNotProvedAtItsAdoptionIsAskedAboutAgain(t *testing.T) {
	h := adoptGuest(t, errors.New("the jail could not be read"))
	if got := h.r.AdoptedMemory(); len(got) != 0 {
		t.Fatalf("an unproved guest answered %v", got)
	}

	h.p.targetErr = nil
	if err := h.r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if got := h.r.AdoptedMemory(); got[h.lease] != 5040 {
		t.Fatalf("read %v after a tend proved it, want 5040", got)
	}

	asked := h.p.targets.Load()
	if err := h.r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if got := h.p.targets.Load(); got != asked {
		t.Fatalf("a proved guest was asked about %d more times", got-asked)
	}
}

// A GUEST BEING TORN DOWN IS NOT ASKED ABOUT: its teardown waits for no answer that only
// a guest left running needs.
func TestAGuestBeingTornDownIsNotAskedAbout(t *testing.T) {
	h := adoptGuest(t, errors.New("the jail could not be read"))
	h.p.asyncTeardown = true
	asked := h.p.targets.Load()
	h.r.mu.Lock()
	request := h.r.custody[h.lease].requestID
	h.r.mu.Unlock()
	if err := h.r.Destroy(t.Context(), request); !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Destroy = %v, want the unconfirmed teardown held in custody", err)
	}
	if err := h.r.Tend(t.Context()); err != nil && !errors.Is(err, dispatch.ErrCustody) {
		t.Fatalf("Tend: %v", err)
	}
	if got := h.p.targets.Load() - asked; got != 0 {
		t.Fatalf("a guest being torn down was asked about %d times", got)
	}
}

// IT GOES WITH ITS CUSTODY: a guest that ended is read no more once its lease is let go.
func TestAnEndedAdoptedGuestIsReadNoMore(t *testing.T) {
	h := adoptGuest(t, nil)
	clear(h.p.live)
	if err := h.r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}
	if got := h.r.AdoptedMemory(); len(got) != 0 {
		t.Fatalf("a released guest answered %v", got)
	}
}
