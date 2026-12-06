package firecracker

import (
	"errors"
	"io/fs"
	"testing"
)

// A LAUNCH'S KERNEL, AS A NODE ASKS IT OF ITS IMAGES (#1544): a generation verified against a
// kernel that is not on this host answers fs.ErrNotExist, which the node reads as not holding
// the image; one that records none boots the configured kernel; and a kernel record that
// could not be read is no such answer, which the node reads as could-not-tell.
func TestBootKernelSaysAGenerationsMissingKernelIsNotHere(t *testing.T) {
	t.Parallel()

	h := newHarness(t)

	h.disk.mu.Lock()
	h.disk.kernel = "vmlinux-not-installed-1544"
	h.disk.mu.Unlock()

	if _, err := h.p.BootKernel(t.Context(), "ubuntu-2404-x64@20261205"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a generation whose kernel is not here answered %v, want fs.ErrNotExist", err)
	}

	h.disk.mu.Lock()
	h.disk.kernel = ""
	h.disk.mu.Unlock()

	if got, err := h.p.BootKernel(t.Context(), "ubuntu-2404-x64@20261205"); err != nil || got != h.p.cfg.KernelImage {
		t.Fatalf("a generation recording no kernel boots %q, %v; want the configured %q", got, err, h.p.cfg.KernelImage)
	}

	h.disk.mu.Lock()
	h.disk.kernelErr = errors.New("rbd: timed out")
	h.disk.mu.Unlock()

	if _, err := h.p.BootKernel(t.Context(), "ubuntu-2404-x64@20261205"); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a kernel record that could not be read answered %v, want an error that is not fs.ErrNotExist", err)
	}
}
