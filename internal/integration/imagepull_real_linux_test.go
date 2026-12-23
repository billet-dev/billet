package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/imageaccept"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// A REAL PULL OF A PUBLISHED GUEST IMAGE, COMPLETED IN A MICROVM, IN ONE CLUSTER (#2397): the billet
// binary's own `images pull`, over a release already on this host, into an image of the test's own that
// no generation is in, so the completion boots the image as published (a completion root). Every rbd
// call it makes is held to one set of monitors; the generation records what was installed; no
// completion root and no mapping is left. Run in a sandbox of its own (internal/realsandbox). Needs:
//
//   - BILLET_REAL_PULL_RELEASE: a directory holding a published release's manifest, its signature, the
//     root filesystem's parts and the kernel, readable by root; one repacked from a generation the
//     cluster holds has no signature, which BILLET_REAL_PULL_UNSIGNED=1 says;
//   - BILLET_REAL_PULL_BINARY: the billet to run;
//   - BILLET_REAL_PULL_STAGING: a directory with room for the decompressed image and its component;
//   - the throwaway cluster's variables (realsandbox.TestCeph), with room for the image twice, and with
//     nothing else using its pools: a pull lets go of the image pool's idle generation maps and the
//     cleanup purges what nobody recorded in the cache pool's trash, as a node's do;
//   - a -timeout of 2h30m or longer: pullBudget, and what the sandbox keeps for its own teardown.
func TestRealImagePullIsCompletedInOneCluster(t *testing.T) {
	const (
		pullBound, pullStop, cleanupBound = 100 * time.Minute, 5 * time.Minute, 20 * time.Minute
		// What it asks of the cluster around the pull.
		askBound   = 10 * time.Minute
		pullBudget = pullBound + pullStop + cleanupBound + askBound
	)

	if os.Geteuid() != 0 {
		t.Skip("not root: a completion boots a microVM and attaches a loop device")
	}

	release := requiredEnv(t, "BILLET_REAL_PULL_RELEASE", "a directory holding a published release")
	binary := requiredEnv(t, "BILLET_REAL_PULL_BINARY", "the billet to run")
	staging := requiredEnv(t, "BILLET_REAL_PULL_STAGING", "a directory with room for the decompressed image")

	if _, err := os.Stat("/dev/kvm"); err != nil {
		t.Skipf("no /dev/kvm: %v", err)
	}

	cephCfg := purgeableCeph(t)

	sandbox, ok := realsandbox.Enter(t)
	if !ok {
		return
	}

	if sandbox.RBD == "" {
		t.Fatal("the sandbox has no rbd, and this host's ceph pools were named")
	}

	// REFUSED BEFORE ANYTHING IS MADE: a run its deadline ends partway leaves the image and its maps behind.
	if deadline, ok := t.Deadline(); ok && time.Until(deadline) < pullBudget {
		t.Fatalf("this test may need %s, its cleanup included, and has %s; run it with a longer -timeout",
			pullBudget, time.Until(deadline).Round(time.Minute))
	}

	// A NAME NOTHING ELSE CAN HOLD, so what its cleanup removes is this run's.
	image, deployment := "billet-real-pull-"+freshLease(t), freshLease(t)
	rbd := func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, sandbox.OwnRBD(), append(realsandbox.CephArgs(cephCfg), args...)...)
		// A CHILD THE WRAPPER LEAVES RUNNING holds its output open past the deadline.
		cmd.WaitDelay = 10 * time.Second

		return cmd.Output()
	}

	asking, asked := context.WithTimeout(t.Context(), askBound/2)
	defer asked()

	if imageListed(asking, t, rbd, cephCfg.ImagePool, image) {
		t.Fatalf("%s/%s is already there; remove it by hand if an earlier run left it", cephCfg.ImagePool, image)
	}

	// THE IMAGE GOES WHATEVER THE PULL REACHED, by its own name and nothing else's.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), cleanupBound/2)
		defer cancel()

		if !imageListed(ctx, t, rbd, cephCfg.ImagePool, image) {
			return
		}

		// NEVER WHILE IT IS MAPPED: its removal would fail, and having been asked would keep the sandbox's
		// teardown from letting go of the map, which it does by the image's name.
		for device, spec := range mappedIn(ctx, t, rbd, cephCfg) {
			if spec == cephCfg.ImagePool+"/"+image {
				t.Errorf("%s is still mapped at %s, so it is left; remove it by hand once nothing maps it", spec, device)

				return
			}
		}

		if _, err := rbd(ctx, "--rbd_blocklist_on_break_lock", "false", "snap", "purge", cephCfg.ImagePool+"/"+image); err != nil {
			t.Errorf("remove the snapshots of %s/%s: %v", cephCfg.ImagePool, image, err)
		}

		if _, err := rbd(ctx, "--rbd_blocklist_on_break_lock", "false", "rm", cephCfg.ImagePool+"/"+image); err != nil {
			t.Errorf("remove %s/%s: %v", cephCfg.ImagePool, image, err)
		}
	})

	// THE COMPLETION'S GUEST'S ROOT DISK FIRST, so registered last, and whatever becomes of the image: the pull
	// discarded it into the trash and it still reads the image. Purged as the node's purge would, by the
	// deployment it was recorded for.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), cleanupBound/2)
		defer cancel()

		client, err := ceph.New(cephCfg, ceph.WithDeployment(deployment), ceph.WithBinary(sandbox.RBD), ceph.WithCephBinary(sandbox.Ceph))
		if err != nil {
			t.Fatal(err)
		}

		if _, err := client.PurgeTrash(ctx); err != nil {
			t.Errorf("purge the completion's discards: %v", err)
		}
	})

	dir := t.TempDir()
	cfgPath, calls := writePullHost(t, dir, deployment, sandbox, cephCfg)

	ctx, cancel := context.WithTimeout(t.Context(), pullBound)
	defer cancel()

	before := mappedIn(asking, t, rbd, cephCfg)
	started := time.Now()
	args := []string{"images", "pull", "--config", cfgPath, "--from", release,
		"--staging-dir", staging}

	if os.Getenv("BILLET_REAL_PULL_UNSIGNED") == "1" {
		args = append(args, "--skip-signature-verification")
	}

	cmd := exec.CommandContext(ctx, binary, append(args, image)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = pullStop

	out, err := cmd.CombinedOutput()
	t.Logf("the pull ran %s and said:\n%s", time.Since(started).Round(time.Second), out)

	if err != nil {
		t.Fatalf("billet images pull: %v", err)
	}

	for _, said := range []string{"completing " + image + " with codex", "a completion root no tier can boot"} {
		if !strings.Contains(string(out), said) {
			t.Errorf("the pull never said %q, so it did not complete the image as this test asks", said)
		}
	}

	// BOUNDED, so a cluster that stops answering leaves the cleanup its time.
	checking, checked := context.WithTimeout(t.Context(), askBound/2)
	defer checked()

	checkPulled(checking, t, rbd, sandbox, cephCfg, image)
	checkOneCluster(t, calls)

	// THE IMAGE AND THE COMPLETION'S GUEST'S ROOT ALIKE, in either pool.
	for device, spec := range mappedIn(checking, t, rbd, cephCfg) {
		if before[device] != spec {
			t.Errorf("the pull left %s mapped at %s", spec, device)
		}
	}
}

// mappedIn answers what the host maps of the test's two pools, each device's pool and image.
func mappedIn(
	ctx context.Context, t *testing.T, rbd func(context.Context, ...string) ([]byte, error), cephCfg config.CephConfig,
) map[string]string {
	t.Helper()

	raw, err := rbd(ctx, "--format", "json", "device", "list")
	if err != nil {
		t.Fatalf("list the host's mappings: %v", err)
	}

	var rows []struct{ Pool, Name, Device string }
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		t.Fatalf("the host's mappings are not a list (%v): %s", err, raw)
	}

	mapped := map[string]string{}

	for _, m := range rows {
		if m.Pool == "" || m.Name == "" || m.Device == "" {
			t.Fatalf("a mapping does not say what it maps: %s", raw)
		}

		if m.Pool == cephCfg.ImagePool || m.Pool == cephCfg.CachePool {
			mapped[m.Device] = m.Pool + "/" + m.Name
		}
	}

	return mapped
}

// writePullHost writes the node's half the pull reads (its configuration, its identity and the
// acceptance its control plane sent, codex alone), and an rbd ahead of the host's on the pull's PATH
// that records each call's arguments before it is the sandbox's own. It answers the configuration's
// path and the record's.
func writePullHost(
	t *testing.T, dir, deployment string, sandbox realsandbox.Sandbox, cephCfg config.CephConfig,
) (string, string) {
	t.Helper()

	state := filepath.Join(dir, "state")
	for _, sub := range []string{"state", "locks", "kernels", "bin"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	kernels := filepath.Join(dir, "kernels")
	if err := os.WriteFile(filepath.Join(state, "deployment-id"), []byte(deployment+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := imageaccept.Write(state, deployment, true, []string{string(config.ComponentCodex)}, time.Now()); err != nil {
		t.Fatal(err)
	}

	cfg := fmt.Sprintf(`node:
  name: real-pull-%s
  server_addr: 127.0.0.1:9
  provider: firecracker
  state_dir: %s
  lock_dir: %s
  firecracker:
    kernel_image: %s/none
    kernel_dir: %s
    bridge: %s
    chroot_base: %s
    jail_uid_min: %d
    jail_uid_count: %d
  ceph:
    fsid: %q
    conf_path: %q
    user: %q
    keyring_path: %q
    image_pool: %q
    cache_pool: %q
`, sandbox.Tag(), state, filepath.Join(dir, "locks"), kernels, kernels, sandbox.Bridge, sandbox.ChrootBase,
		sandbox.JailUIDMin, sandbox.JailUIDCount, cephCfg.FSID, cephCfg.ConfPath, cephCfg.User,
		cephCfg.KeyringPath, cephCfg.ImagePool, cephCfg.CachePool)

	cfgPath := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := filepath.Join(dir, "rbd-calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >>'%s' || exit 125\nexec '%s' \"$@\"\n", calls, sandbox.RBD)

	syscall.ForkLock.Lock()
	err := errors.Join(
		os.WriteFile(filepath.Join(dir, "bin", "rbd"), []byte(script), 0o700),
		os.Symlink(sandbox.Ceph, filepath.Join(dir, "bin", "ceph")),
	)
	syscall.ForkLock.Unlock()

	if err != nil {
		t.Fatal(err)
	}

	return cfgPath, calls
}

// checkPulled holds the image to exactly one snapshot, a generation recording codex as installed.
func checkPulled(
	ctx context.Context, t *testing.T, rbd func(context.Context, ...string) ([]byte, error),
	sandbox realsandbox.Sandbox, cephCfg config.CephConfig, image string,
) {
	t.Helper()

	raw, err := rbd(ctx, "--format", "json", "snap", "ls", cephCfg.ImagePool+"/"+image)
	if err != nil {
		t.Fatalf("list the image's snapshots: %v", err)
	}

	var snaps []struct{ Name string }
	if err := json.Unmarshal(raw, &snaps); err != nil {
		t.Fatalf("the image's snapshots: %v: %s", err, raw)
	}

	if len(snaps) != 1 || !strings.HasPrefix(snaps[0].Name, ceph.GenerationPrefix) {
		t.Fatalf("the image holds %+v, want one generation and no completion root", snaps)
	}

	client, err := ceph.New(cephCfg, ceph.WithBinary(sandbox.RBD), ceph.WithCephBinary(sandbox.Ceph))
	if err != nil {
		t.Fatal(err)
	}

	record, found, err := client.Components(ctx, image, snaps[0].Name)
	if err != nil {
		t.Fatalf("read the generation's components: %v", err)
	}

	if !found || record.Installed[string(config.ComponentCodex)] == "" || len(record.Installed) != 1 {
		t.Errorf("the generation records %+v (found %t), want codex alone installed", record, found)
	}
}

// checkOneCluster holds every rbd call the pull made to one set of monitors, named on its command line.
func checkOneCluster(t *testing.T, calls string) {
	t.Helper()

	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("read the pull's rbd calls: %v", err)
	}

	var (
		lines    = strings.Split(strings.TrimSpace(string(raw)), "\n")
		monitors string
		imported bool
	)

	for _, line := range lines {
		fields := strings.Fields(line)

		at := slices.Index(fields, "-m")
		if at < 0 || at+1 == len(fields) {
			t.Errorf("a call named no monitors, so its cluster is whatever its configuration then says: rbd %s", line)

			continue
		}

		if monitors == "" {
			monitors = fields[at+1]
		}

		if fields[at+1] != monitors {
			t.Errorf("a call named the monitors %s and an earlier one %s: rbd %s", fields[at+1], monitors, line)
		}

		imported = imported || slices.Contains(fields, "snap") && slices.Contains(fields, "create")
	}

	if !imported {
		t.Errorf("none of the %d recorded calls took a snapshot, so they are not the pull's", len(lines))
	}

	t.Logf("all %d of the pull's rbd calls were judged against the monitors %s", len(lines), monitors)
}

// imageListed reports whether pool lists image.
func imageListed(
	ctx context.Context, t *testing.T, rbd func(context.Context, ...string) ([]byte, error), pool, image string,
) bool {
	t.Helper()

	raw, err := rbd(ctx, "--format", "json", "ls", pool)
	if err != nil {
		t.Fatalf("list the images of %s: %v", pool, err)
	}

	var names []string
	if err := json.Unmarshal(raw, &names); err != nil || names == nil || slices.Contains(names, "") {
		t.Fatalf("the images of %s are not a list (%v): %s", pool, err, raw)
	}

	return slices.Contains(names, image)
}
