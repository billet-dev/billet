package firecracker

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"
)

// heldDevice stands in for a root device the node opens: its close is recorded with how
// many held and plain discards the disk had been asked for by then.
type heldDevice struct {
	mu     sync.Mutex
	opened []string
	closes []string
	disk   *fakeDisk
}

func (h *heldDevice) open(path string) (io.Closer, uint64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.opened = append(h.opened, path)

	return closerFunc(func() error {
		_, held, plain := h.disk.heldCalls()

		h.mu.Lock()
		defer h.mu.Unlock()

		h.closes = append(h.closes, fmt.Sprintf("held=%d plain=%d", len(held), len(plain)))

		return nil
	}), 0x2b0070, nil
}

func (h *heldDevice) record() (opened, closes []string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return slices.Clone(h.opened), slices.Clone(h.closes)
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// A JOB'S OWN ROOT IS HELD OPEN FROM ITS LAUNCH AND DISCARDED THROUGH THAT HOLD, never
// written back (#1554); a hold that cannot be proved, or a discard through it that fails,
// lets the device go before the plain discard, which a held device would refuse; and nothing
// but a job's own root is ever held.
func TestAJobsRootIsHeldAndDiscardedWithoutWritingItBack(t *testing.T) {
	t.Parallel()

	proved := theInstance + " 2818160"

	for _, c := range []struct {
		name                 string
		golden               bool
		proveErr, discardErr error
		wantOpened           int
		wantProved, wantHeld []string
		wantPlain            []string
		wantCloses           []string
	}{
		{name: "held and discarded so", wantOpened: 1, wantProved: []string{proved},
			wantHeld: []string{proved}, wantCloses: []string{"held=1 plain=0"}},
		{name: "a hold not proved", proveErr: errors.New("mapped twice"), wantOpened: 1,
			wantProved: []string{proved}, wantPlain: []string{theInstance}, wantCloses: []string{"held=0 plain=0"}},
		{name: "a held discard that fails", discardErr: errors.New("rbd: unmap failed"), wantOpened: 1,
			wantProved: []string{proved}, wantHeld: []string{proved}, wantPlain: []string{theInstance},
			wantCloses: []string{"held=1 plain=0"}},
		{name: "a golden build", golden: true, wantPlain: []string{theInstance}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness(t)
			h.disk.heldProveErr, h.disk.heldDiscardErr = c.proveErr, c.discardErr

			device := &heldDevice{disk: h.disk}
			h.p.openRootDeviceFn = device.open

			if c.golden {
				h.launchGolden(t)
			} else {
				h.launch(t)
			}

			// A HELD DISCARD THAT FAILS FAILS ITS TEARDOWN AND KEEPS THE JAIL, letting the device go
			// off the teardown's path; the teardown asked again discards it plainly.
			if _, err := h.p.Destroy(t.Context(), theInstance); c.discardErr == nil && err != nil {
				t.Fatalf("Destroy: %v", err)
			} else if c.discardErr != nil {
				if err == nil {
					t.Fatal("Destroy succeeded though its held discard failed")
				}

				if _, _, plain := h.disk.heldCalls(); len(plain) != 0 {
					t.Fatalf("a failed held discard went on to discard plainly in the same teardown: %v", plain)
				}

				for deadline := time.Now().Add(5 * time.Second); ; {
					if _, closes := device.record(); len(closes) > 0 || time.Now().After(deadline) {
						break
					}

					time.Sleep(10 * time.Millisecond)
				}

				if _, err := h.p.Destroy(t.Context(), theInstance); err != nil {
					t.Fatalf("Destroy asked again: %v", err)
				}
			}

			gotProved, gotHeld, gotPlain := h.disk.heldCalls()
			opened, closes := device.record()

			if len(opened) != c.wantOpened || !slices.Equal(gotProved, c.wantProved) ||
				!slices.Equal(gotHeld, c.wantHeld) || !slices.Equal(gotPlain, c.wantPlain) ||
				!slices.Equal(closes, c.wantCloses) {
				t.Errorf("opened %v, proved %v, discarded held %v and plain %v, closed %v; want %d opened, %v, %v, "+
					"%v, %v", opened, gotProved, gotHeld, gotPlain, closes, c.wantOpened, c.wantProved, c.wantHeld,
					c.wantPlain, c.wantCloses)
			}
		})
	}
}
