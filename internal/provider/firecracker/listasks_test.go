package firecracker

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// launchMany starts n microVMs whose VMMs call info as each is asked what it runs, and answers their names in order.
func launchMany(t *testing.T, n int, info func()) (*harness, []string) {
	t.Helper()

	h := newHarness(t)
	h.p.cfg.JailUIDCount = 64

	var (
		names []string
		vmms  []*fakeVMM
	)

	for i := range n {
		spec := aSpec()
		spec.Name = provider.InstanceName(fmt.Sprintf("%032x", i+1))
		_, vmm := h.launchSpec(t, spec)
		names, vmms = append(names, spec.Name), append(vmms, vmm)
	}

	for _, vmm := range vmms {
		vmm.mu.Lock()
		vmm.beforeInfo = info
		vmm.mu.Unlock()
	}

	return h, names
}

// A LIST ASKS listAsks VMMs AT ONCE and no more (#2655), so that a few that do not answer do not use up the time a node
// gives it, and answers in the jails' order.
func TestAListAsksItsVMMsBesideEachOther(t *testing.T) {
	t.Parallel()

	var (
		mu        sync.Mutex
		out, most int
	)

	together := make(chan struct{})
	all := sync.OnceFunc(func() { close(together) })

	h, want := launchMany(t, listAsks+2, func() {
		mu.Lock()
		out++
		most = max(most, out)
		if out == listAsks {
			all()
		}
		mu.Unlock()

		// EACH IS HELD until as many are asked as may be.
		select {
		case <-together:
		case <-time.After(5 * time.Second):
			t.Error("the VMMs were asked one after another")
		}

		// LONG ENOUGH for one more to be seen, where nothing kept it back.
		time.Sleep(200 * time.Millisecond)

		mu.Lock()
		out--
		mu.Unlock()
	})

	listed, err := h.p.List(t.Context())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var got []string
	for _, inst := range listed {
		got = append(got, inst.Name)

		if !inst.Running {
			t.Errorf("%s is not running", inst.Name)
		}
	}

	if !slices.Equal(got, want) {
		t.Errorf("listed %q, want %q", got, want)
	}

	mu.Lock()
	defer mu.Unlock()

	if most != listAsks {
		t.Errorf("%d VMMs were asked at once, want %d", most, listAsks)
	}
}

// ONCE ONE JAIL CANNOT BE READ NO FURTHER ONE IS ASKED (#2655): the list has failed, and goes on holding the host's
// lifecycle lock for as long as it runs.
func TestAFailedListAsksNoFurtherVMM(t *testing.T) {
	t.Parallel()

	end := make(chan struct{})
	h, names := launchMany(t, listAsks+4, func() { <-end })
	t.Cleanup(sync.OnceFunc(func() { close(end) }))

	first := jail{base: h.p.cfg.ChrootBase, execName: h.p.execName, id: names[0]}
	if err := os.WriteFile(first.resourceFile(), []byte("not a record"), 0o600); err != nil {
		t.Fatalf("break the first jail's record: %v", err)
	}

	var (
		mu    sync.Mutex
		asked int
	)

	answer := h.p.apiAs
	h.p.apiAs = func(socket string, uid int) *vmmAPI {
		mu.Lock()
		asked++
		mu.Unlock()

		return answer(socket, uid)
	}

	if listed, err := h.p.List(t.Context()); err == nil {
		t.Fatalf("List answered %d microVMs, want it failed", len(listed))
	}

	mu.Lock()
	defer mu.Unlock()

	if asked >= listAsks {
		t.Errorf("%d VMMs were asked once the list had failed, want no more than the %d beside it", asked, listAsks-1)
	}
}
