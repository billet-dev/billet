//go:build linux

package firecracker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A JAIL'S REMOVAL STOPS AT A REAL MOUNT BENEATH IT (#1383): a tmpfs, as a resume's scratch is a
// filesystem of its own (#514), and a bind mount of the same filesystem, which shares its device and is
// told apart only by its mount id. Each keeps what it holds, and the jail goes once they are unmounted.
// The evidence for TestAJailsRemovalNeverCrossesAMountBeneathIt's fake.
//
// Opt-in, as root, in a mount namespace of its own, never the host's: BILLET_TEST_JAIL_MOUNT=1 under
// `unshare -m --propagation private`.
func TestAJailsRemovalStopsAtARealMount(t *testing.T) {
	if os.Getenv("BILLET_TEST_JAIL_MOUNT") != "1" {
		t.Skip("set BILLET_TEST_JAIL_MOUNT=1, as root, under unshare -m --propagation private")
	}

	if os.Geteuid() != 0 {
		t.Skip("not root: mounting needs it")
	}

	var self, first unix.Stat_t
	if err := unix.Stat("/proc/self/ns/mnt", &self); err != nil {
		t.Fatal(err)
	}

	if err := unix.Stat("/proc/1/ns/mnt", &first); err != nil {
		t.Fatal(err)
	}

	if self.Ino == first.Ino {
		t.Skip("in the host's mount namespace: run under unshare -m --propagation private")
	}

	for name, mount := range map[string]func(t *testing.T, base, at string){
		"a tmpfs": func(t *testing.T, _, at string) {
			t.Helper()

			if err := unix.Mount("tmpfs", at, "tmpfs", 0, "size=1m"); err != nil {
				t.Fatalf("mount a tmpfs: %v", err)
			}
		},
		"a bind mount of the same filesystem": func(t *testing.T, base, at string) {
			t.Helper()

			src := filepath.Join(base, "source")
			if err := os.Mkdir(src, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := unix.Mount(src, at, "", unix.MS_BIND, ""); err != nil {
				t.Fatalf("bind mount: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			j := jail{base: base, execName: "firecracker", id: "billet-0123456789abcdef"}

			at := filepath.Join(j.root(), "scratch")
			if err := os.MkdirAll(at, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(filepath.Join(j.root(), "own"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}

			mount(t, base, at)

			mounted := true

			t.Cleanup(func() {
				if !mounted {
					return
				}

				if err := unix.Unmount(at, unix.MNT_DETACH); err != nil {
					t.Errorf("unmount %s: %v", at, err)
				}
			})

			precious := filepath.Join(at, "precious")
			if err := os.WriteFile(precious, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}

			if err := j.remove(); !errors.Is(err, errAcrossMount) {
				t.Fatalf("the jail's removal = %v, want it stopped at the mount", err)
			}

			if _, err := os.Stat(precious); err != nil {
				t.Fatalf("what was on the mount beneath the jail was taken: %v", err)
			}

			t.Logf("MEASURED: the removal stopped at %s, its file kept", name)

			if err := unix.Unmount(at, 0); err != nil {
				t.Fatalf("unmount: %v", err)
			}

			mounted = false

			if err := j.remove(); err != nil {
				t.Fatalf("the jail's removal once unmounted: %v", err)
			}

			if _, err := os.Lstat(j.dir()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the jail is still there once unmounted: %v", err)
			}
		})
	}
}
