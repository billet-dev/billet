package e2e

import (
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
)

// A JOB'S ROOT IS DISCARDED WITHOUT WRITING BACK WHAT THE HOST CACHES FOR IT (#1554), through
// the disk a Ceph node assembles (app.FirecrackerRootDisk), in a sandbox: a job is launched,
// its root clone's device takes 2 GiB of writes from the host through the page cache (as a
// guest's writes reach it), and its teardown takes the held path, never the plain one,
// leaving no mapping and no clone. The teardown's time is logged beside what the plain path
// took when measured (4.5 s for 2 GiB, nothing queued).
//
// OPT IN, AS ROOT, on a prepared Firecracker host, as TestRealRootPoolKeepsRootDisksLocal-
// AndFallsBackToCeph is (BILLET_REAL_ROOTPOOL=1 and its variables; no pool is made).
func TestRealHeldRootIsDiscardedWithoutWritingItBack(t *testing.T) {
	env, ok := requireRealRootPool(t)
	if !ok {
		return
	}

	logs := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	p, err := firecracker.New(env.deployment, config.FirecrackerConfig{
		KernelImage: env.kernel, Bridge: env.sandbox.Bridge, ChrootBase: env.sandbox.ChrootBase,
		JailUIDMin: env.sandbox.JailUIDMin, JailUIDCount: env.sandbox.JailUIDCount,
	}, app.FirecrackerRootDisk(env.client), firecracker.WithBootWait(30*time.Second), firecracker.WithLogger(logger))
	if err != nil {
		t.Fatalf("firecracker.New: %v", err)
	}

	name := env.launch(t, p)
	device := env.mappedDevice(t, name)

	// THE GUEST'S WRITES, AS THE HOST HOLDS THEM: 2 GiB through the page cache, the
	// writer's own descriptor closed after, which is not the device's last close.
	f, err := os.OpenFile(device, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}

	chunk := make([]byte, 1<<20)
	if _, err := rand.Read(chunk); err != nil {
		t.Fatal(err)
	}

	for range 2048 {
		if _, err := f.Write(chunk); err != nil {
			t.Fatalf("write the root device: %v", err)
		}
	}

	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	started := time.Now()

	if _, err := p.Destroy(t.Context(), name); err != nil {
		t.Fatalf("Destroy: %v\n%s", err, logs.String())
	}

	t.Logf("the teardown of a job whose root held 2 GiB of the host's writes took %s",
		time.Since(started).Round(time.Millisecond))

	for _, refusal := range []string{"could not hold a job's root device", "could not prove the root device held",
		"could not discard a job's root disk without writing it back"} {
		if strings.Contains(logs.String(), refusal) {
			t.Errorf("the held path was not taken (%q):\n%s", refusal, logs.String())
		}
	}

	if env.mappedDeviceOrEmpty(t, name) != "" || env.inStore(t, name) {
		t.Errorf("%s is still mapped or in the cache pool after its teardown", name)
	}
}

// mappedDevice is the device the kernel has the cache pool's image name mapped to.
func (env *realRootPool) mappedDevice(t *testing.T, name string) string {
	t.Helper()

	device := env.mappedDeviceOrEmpty(t, name)
	if device == "" {
		t.Fatalf("%s is not mapped", name)
	}

	return device
}

// mappedDeviceOrEmpty is the device name's head is mapped to, or empty when it is not.
func (env *realRootPool) mappedDeviceOrEmpty(t *testing.T, name string) string {
	t.Helper()

	args := []string{"--id", env.cephCfg.User, "device", "list", "--format", "json"}
	if env.cephCfg.KeyringPath != "" {
		args = append([]string{"--keyring", env.cephCfg.KeyringPath}, args...)
	}

	out, err := exec.CommandContext(t.Context(), env.sandbox.RBD, args...).Output()
	if err != nil {
		t.Fatalf("rbd device list: %v", err)
	}

	var rows []struct {
		Pool, Name, Snap, Device string
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		t.Fatalf("rbd device list answered %q: %v", out, err)
	}

	for _, r := range rows {
		if r.Pool == env.cephCfg.CachePool && r.Name == name && r.Snap == "-" {
			return r.Device
		}
	}

	return ""
}
