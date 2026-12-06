package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// A POOL NODE KEEPS EVERY DISK BUT A JOB'S ROOT IN CEPH (#707), through the disk a node
// assembles (app.PoolRootDisk), in a sandbox: a job's root is a thin volume and never an
// image in the cache pool; a golden build's is an RBD clone, which a real capture
// publishes as a golden; a restore of that golden is an RBD clone too; and each teardown
// discards in its own store, so once the purge has run the pool's registry is empty and
// the cache pool holds no clone of any of the three.
//
// OPT IN, AS ROOT, on a prepared Firecracker host, as TestRealRootPoolKeepsRootDisksLocal-
// AndFallsBackToCeph is, its golden generation one whose guest holds at a golden build's
// hold.
func TestRealRootPoolKeepsEveryOtherDiskInCeph(t *testing.T) {
	env, ok := requireRealRootPool(t)
	if !ok {
		return
	}

	lease := make([]byte, 16)
	if _, err := rand.Read(lease); err != nil {
		t.Fatal(err)
	}

	builderLease := hex.EncodeToString(lease)
	golden := "golden-" + builderLease

	forkLease := make([]byte, 16)
	if _, err := rand.Read(forkLease); err != nil {
		t.Fatal(err)
	}

	fork := provider.InstanceName(hex.EncodeToString(forkLease))

	// THE GOLDEN'S DISK LAST, after every teardown and purge below (cleanups run in the
	// reverse of their registration): a restore's clone reads it until its own is deleted
	// from the trash, which only the restore's clone is, never the cluster's other entries.
	t.Cleanup(func() { env.removeImage(t, golden, fork) })

	env.makePool(t, env.generationSize(t)+(2<<30))

	thin, err := thinroot.New(slog.Default(), env.client, env.pool, env.stateDir, env.prefix, 85)
	if err != nil {
		t.Fatal(err)
	}

	disk := app.PoolRootDisk(thin, env.client)

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())

		for deadline := time.Now().Add(3 * time.Minute); ; {
			thin.WaitPurges()

			if _, err := thin.PurgeTrash(ctx); err != nil {
				t.Logf("cleanup: purge: %v", err)
			}

			thin.WaitPurges()

			reg, err := thinpool.OpenRegistry(env.stateDir)
			if err != nil || len(reg.Volumes()) == 0 || time.Now().After(deadline) {
				break
			}

			time.Sleep(2 * time.Second)
		}

		if _, err := thin.Reclaim(ctx); err != nil {
			t.Logf("cleanup: reclaim: %v", err)
		}
	})

	p := env.provider(t, disk)

	// A JOB: its root on the pool.
	job := env.launch(t, p)

	if !mapped(t, job) || env.inStore(t, job) {
		t.Errorf("%s, a job, is not a thin volume alone (mapped %v, in the cache pool %v)", job, mapped(t, job),
			env.inStore(t, job))
	}

	// A GOLDEN BUILD: its root in Ceph, which alone can publish it.
	builder := provider.InstanceName(builderLease)

	t.Cleanup(func() { env.destroy(t, p, builder) })

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: env.image, VCPU: 2, Memory: config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the golden build: %v", err)
	}

	if !env.inStore(t, builder) || mapped(t, builder) {
		t.Fatalf("%s, a golden build, is not an RBD clone", builder)
	}

	snapshot := "rootpool-" + builderLease[:12]

	evidence, err := p.Capture(t.Context(), builder, snapshot, "repository:billet-selftest/rootpool")
	if err != nil {
		t.Fatalf("Capture the golden build on a pool node: %v", err)
	}

	if !strings.HasPrefix(evidence.Disk, golden+"@") || !env.inStore(t, golden) {
		t.Fatalf("the capture published %q, want the golden's own disk %s in the cache pool", evidence.Disk, golden)
	}

	// A RESTORE OF IT: its root in Ceph, a clone of the golden's disk.
	t.Cleanup(func() { env.destroy(t, p, fork) })

	inst, err := p.Restore(t.Context(), provider.Spec{
		Name: fork, Image: env.image, VCPU: 2, Memory: config.GiB, Command: []string{"./run.sh"},
		Trust: provider.TrustTrusted, JITConfig: "not-a-real-registration",
	}, snapshot, evidence)
	if err != nil {
		t.Fatalf("Restore on a pool node: %v", err)
	}

	if !inst.Running || !env.inStore(t, fork) || mapped(t, fork) {
		t.Fatalf("%s, a restore, is not a running RBD clone (running %v)", fork, inst.Running)
	}

	// EVERY TEARDOWN IN ITS OWN STORE.
	for _, name := range []string{fork, builder, job} {
		if _, err := p.Destroy(t.Context(), name); err != nil {
			t.Fatalf("Destroy %s: %v", name, err)
		}
	}

	thin.WaitPurges()

	if reg, err := thinpool.OpenRegistry(env.stateDir); err != nil || len(reg.Volumes()) != 0 {
		t.Errorf("after the teardowns' purges the registry holds %v (%v)", reg, err)
	}

	for _, name := range []string{fork, builder} {
		if env.inStore(t, name) {
			t.Errorf("%s's RBD clone is still in the cache pool after its teardown", name)
		}
	}
}

// destroy destroys name within three minutes of the test's end, saying a failure.
func (env *realRootPool) destroy(t *testing.T, p *firecracker.Provider, name string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	defer cancel()

	if _, err := p.Destroy(ctx, name); err != nil {
		t.Logf("cleanup: destroy %s: %v", name, err)
	}
}

// removeImage removes a test's image from the cache pool, its snapshots first, once the
// clones of it the test made and moved to the trash (trashed, by name) are deleted from
// it; a name the pool does not hold is no failure. Nothing else in the trash is touched.
func (env *realRootPool) removeImage(t *testing.T, name string, trashed ...string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	defer cancel()

	rbd := func(args ...string) ([]byte, error) {
		full := append([]string{"--id", env.cephCfg.User}, args...)
		if env.cephCfg.KeyringPath != "" {
			full = append([]string{"--keyring", env.cephCfg.KeyringPath}, full...)
		}

		var stderr strings.Builder

		cmd := exec.CommandContext(ctx, env.sandbox.RBD, full...)
		cmd.Stderr = &stderr

		out, err := cmd.Output()
		if err != nil {
			return []byte(stderr.String()), err
		}

		return out, nil
	}

	// THE LISTING ONLY FINDS WHAT TO DELETE: the disk's own purge usually has deleted the
	// test's clones already, and the golden's removal below is what proves nothing is left,
	// so a listing that cannot be read is said and not judged.
	var entries []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}

	if out, err := rbd("trash", "ls", "--format", "json", env.cephCfg.CachePool); err != nil {
		t.Logf("cleanup: rbd trash ls: %v: %s", err, strings.TrimSpace(string(out)))
	} else if err := json.Unmarshal(out, &entries); err != nil {
		t.Logf("cleanup: rbd trash ls answered %d bytes that are not its listing: %v", len(out), err)
	}

	for _, e := range entries {
		if !slices.Contains(trashed, e.Name) {
			continue
		}

		if out, err := rbd("trash", "rm", env.cephCfg.CachePool+"/"+e.ID); err != nil {
			t.Errorf("cleanup: rbd trash rm %s (%s): %v: %s", e.ID, e.Name, err, strings.TrimSpace(string(out)))
		}
	}

	spec := env.cephCfg.CachePool + "/" + name

	for _, args := range [][]string{{"snap", "purge", spec}, {"rm", spec}} {
		out, err := rbd(args...)
		if err != nil && !strings.Contains(string(out), "No such file or directory") {
			t.Errorf("cleanup: rbd %s %s: %v: %s", args[0], spec, err, strings.TrimSpace(string(out)))
		}
	}
}
