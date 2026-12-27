package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/node"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinpool"
	"github.com/billet-dev/billet/internal/thinroot"
)

// A RUNNER WHOSE GOLDEN IS REFUSED BOOTS COLD FROM ITS THIN ORIGIN, on a real host, launched as a node launches a job:
// a golden is captured from one verified generation of an image, a newer one is verified, and the node's runtime, told
// to start the job from that golden, is refused it as stale (#939) and boots the job's guest cold, its root a thin
// volume of the node's own origin of the newer generation (#707), which the job then writes to.
//
// THE IMAGE IS THE TEST'S OWN, a clone of the golden image snapshotted under two generation names, so nothing is
// downloaded and no other image's verifications are written. OPT IN, AS ROOT, as TestRealRootPoolKeepsEveryOtherDisk-
// InCeph is, whose golden generation this one's is.
func TestRealRunnerWhoseGoldenIsStaleBootsColdFromItsThinOrigin(t *testing.T) {
	env, ok := requireRealRootPool(t)
	if !ok {
		return
	}

	const older, newer = "g20260101000000", "g20260102000000"

	image := "billet-real-stale-" + env.sandbox.Tag()

	// REMOVED LAST, once everything cloned from it is gone (cleanups run in reverse).
	t.Cleanup(func() { env.removeOwnImage(t, image) })
	env.cloneGenerations(t, image, older, newer)

	if err := env.client.MarkVerified(t.Context(), image+"@"+older, firecracker.GuestContract, time.Now()); err != nil {
		t.Fatal(err)
	}

	builderLease := randomLease(t)
	builder, golden := provider.InstanceName(builderLease), "golden-"+builderLease

	t.Cleanup(func() { env.removeImage(t, golden) })
	env.makePool(t, env.generationSize(t)+(2<<30))

	thin, err := thinroot.New(slog.Default(), env.client, env.pool, env.stateDir, env.prefix, 85)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { env.emptyPool(t, thin) })

	p := env.provider(t, app.PoolRootDisk(thin, env.client))

	t.Cleanup(func() { env.destroy(t, p, builder) })

	if _, err := p.Launch(t.Context(), provider.Spec{
		Name: builder, Image: image + "@" + older, VCPU: 2, Memory: config.GiB,
		Trust: provider.TrustTrusted, Workload: provider.WorkloadGoldenBuild,
	}); err != nil {
		t.Fatalf("Launch the golden build: %v", err)
	}

	snapshot := "stale-" + builderLease[:12]

	evidence, err := p.Capture(t.Context(), builder, snapshot, "runner:real-stale")
	if err != nil {
		t.Fatalf("Capture the golden: %v", err)
	}

	if _, err := p.Destroy(t.Context(), builder); err != nil {
		t.Fatalf("Destroy the builder: %v", err)
	}

	// THE IMAGE MOVES ON, as a refresh moves it.
	if err := env.client.MarkVerified(t.Context(), image+"@"+newer, firecracker.GuestContract, time.Now()); err != nil {
		t.Fatal(err)
	}

	// THE JOB SAYS IT RUNS by writing more than a boot does to its own root.
	const wrote = 256 << 20

	tier := config.Tier{
		Label: "real-stale", Provider: config.ProviderFirecracker, GuestOS: config.GuestLinux,
		Trust: config.WorkloadTrusted, RunnerGroup: "trusted",
		Workflows: staleWorkflows(),
		VCPU:      2, Memory: config.GiB, Image: image + "@" + ceph.Verified,
		Command: []string{"/bin/bash", "-c",
			"dd if=/dev/urandom of=/var/tmp/billet-ran bs=1M count=256 conv=fsync && exec sleep 600"},
	}
	leases, lease := assignedOn(t, tier, "real-node")
	name := provider.InstanceName(lease.ID)

	t.Cleanup(func() { env.destroy(t, p, name) })

	report, err := node.New(leases, "real-node", oneSet{}, p, slog.Default()).LaunchFrom(t.Context(), lease,
		nodeapi.TierSpecOf(tier, config.ProviderFirecracker), node.Job{RequestID: lease.RequestID, Event: "push"},
		&nodeapi.RunnerGolden{ID: "golden-1", Snapshot: snapshot, Evidence: nodeapi.SnapshotEvidence{
			Deployment: evidence.Deployment, Builder: evidence.Builder, Scope: evidence.Scope, Disk: evidence.Disk,
			Fingerprint: evidence.Fingerprint, Record: evidence.Record, State: evidence.State, Memory: evidence.Memory,
		}})
	if err != nil {
		t.Fatalf("LaunchFrom: %v", err)
	}

	if *report != (nodeapi.StartReport{Golden: "golden-1", Cold: nodeapi.StartColdGoldenStale}) {
		t.Fatalf("the launch reported %+v, want a cold boot for a stale golden", *report)
	}

	if !mapped(t, name) || env.inStore(t, name) {
		t.Fatalf("%s is not a thin volume alone (mapped %v, in the cache pool %v)", name, mapped(t, name),
			env.inStore(t, name))
	}

	registry, err := thinpool.OpenRegistry(env.stateDir)
	if err != nil {
		t.Fatal(err)
	}

	volumes, origins := registry.Volumes(), registry.Origins()
	if len(volumes) != 1 || volumes[0].Name != name || len(origins) != 1 || volumes[0].Origin != origins[0].Name ||
		origins[0].Generation != image+"@"+newer {
		t.Fatalf("the pool holds %+v of %+v, want %s alone, of an origin of %s@%s", volumes, origins, name, image, newer)
	}

	// THE COMMAND'S OWN WRITES reach the volume the guest was given.
	started, deadline := time.Now(), time.Now().Add(3*time.Minute)

	for env.written(t, name) < wrote {
		if time.Now().After(deadline) {
			t.Fatalf("%s wrote %d bytes to its root in three minutes, want its job's %d", name, env.written(t, name), wrote)
		}

		time.Sleep(2 * time.Second)
	}

	t.Logf("the job's guest wrote %d MiB to its thin root within %s of its launch", wrote>>20,
		time.Since(started).Round(time.Second))
}

// randomLease is a lease id of the test's own.
func randomLease(t *testing.T) string {
	t.Helper()

	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}

	return hex.EncodeToString(raw)
}

// assignedOn is a ledger whose one host is a firecracker node called host, and a lease of tier assigned a job there.
func assignedOn(t *testing.T, tier config.Tier, host string) (*alloc.Allocator, *alloc.Lease) {
	t.Helper()

	db, err := state.Open(t.Context(), ledgertest.Dir(t))
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 8, MaxMemory: 16 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: host, Provider: config.ProviderFirecracker, VCPU: 8, Memory: 16 * config.GiB,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	lease, err := a.Reserve(t.Context(), tier.Label)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	lease.RequestID = 11
	if err := a.Assign(t.Context(), lease.ID, lease.Epoch, lease.RequestID, lease.RequestID); err != nil {
		t.Fatalf("Assign: %v", err)
	}

	return a, lease
}

// oneSet mints a registration GitHub never made, for whichever tier asks.
type oneSet struct{}

func (oneSet) Describe(_ context.Context, name, _ string) (*node.Set, []string, error) {
	return &node.Set{ID: 7, Name: name}, nil, nil
}

func (oneSet) JITConfig(_ context.Context, _ int, runnerName, _ string) (node.Registration, error) {
	return mintedFor(runnerName), nil
}

// staleWorkflows is the allowlist of the test's trusted tier.
func staleWorkflows() []string { return []string{"acme/api/.github/workflows/ci.yml@refs/heads/main"} }

// ValidateTrustedRunnerGroup vouches for the one group and allowlist the test's tier names, as the plane does for a
// trusted tier before its runner is registered.
func (oneSet) ValidateTrustedRunnerGroup(_ context.Context, tier, group string, workflows []string) error {
	if tier != "real-stale" || group != "trusted" || !slices.Equal(workflows, staleWorkflows()) {
		return fmt.Errorf("the node asked about %s's group %q and %v", tier, group, workflows)
	}

	return nil
}

func (oneSet) RemoveRunner(context.Context, string, int64, string) error { return nil }

func (oneSet) EnsureRunnerRemoved(context.Context, string) error { return nil }

func (oneSet) RecoverRunner(context.Context, string, string, int64, string) (node.RunnerRecovery, error) {
	return node.RunnerRecoveryRetired, nil
}

// written is how many bytes the guest called name has written to its thin root.
func (env *realRootPool) written(t *testing.T, name string) int64 {
	t.Helper()

	out, err := hostRun(t.Context(), "readlink", "-f", "/dev/mapper/"+name)
	if err != nil {
		t.Fatal(err)
	}

	return writeSectors(t, strings.TrimSpace(string(out))) * 512
}

// imageRBD runs rbd against the test's cluster.
func (env *realRootPool) imageRBD(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, env.sandbox.OwnRBD(), append(realsandbox.CephArgs(env.cephCfg), args...)...)
	cmd.WaitDelay = 10 * time.Second

	return cmd.Output()
}

// cloneGenerations makes image in the image pool a clone of the golden generation, snapshotted under each of names,
// each recording what the golden generation does but its verification.
func (env *realRootPool) cloneGenerations(t *testing.T, image string, names ...string) {
	t.Helper()

	must := func(args ...string) []byte {
		t.Helper()

		out, err := env.imageRBD(t.Context(), args...)
		if err != nil {
			t.Fatalf("rbd %s: %v", strings.Join(args, " "), err)
		}

		return out
	}

	from, generation, _ := strings.Cut(env.image, "@")
	pool := env.cephCfg.ImagePool + "/"

	must("clone", pool+env.image, pool+image)

	var recorded map[string]string
	if err := json.Unmarshal(must("--format", "json", "image-meta", "list", pool+from), &recorded); err != nil {
		t.Fatalf("what %s records: %v", from, err)
	}

	for _, name := range names {
		for key, value := range recorded {
			field, ok := strings.CutSuffix(key, "."+generation)
			if ok && !slices.Contains([]string{ceph.VerifiedKey, ceph.OwedKey}, field) {
				must("image-meta", "set", pool+image, field+"."+name, value)
			}
		}

		must("snap", "create", pool+image+"@"+name)
	}
}

// removeOwnImage removes an image cloneGenerations made, by its own name.
func (env *realRootPool) removeOwnImage(t *testing.T, image string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
	defer cancel()

	spec := env.cephCfg.ImagePool + "/" + image

	for _, args := range [][]string{{"snap", "purge", spec}, {"rm", spec}} {
		if _, err := env.imageRBD(ctx, args...); err != nil {
			t.Errorf("cleanup: rbd %s: %v; remove it by hand", strings.Join(args, " "), err)
		}
	}
}

// emptyPool purges what the test's teardowns discarded and releases the pool's origins, within three minutes.
func (env *realRootPool) emptyPool(t *testing.T, thin *thinroot.Disk) {
	t.Helper()

	ctx := context.WithoutCancel(t.Context())

	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
		thin.WaitPurges()

		if _, err := thin.PurgeTrash(ctx); err != nil {
			t.Logf("cleanup: purge: %v", err)
		}

		thin.WaitPurges()

		registry, err := thinpool.OpenRegistry(env.stateDir)
		if err != nil || len(registry.Volumes()) == 0 || time.Now().After(deadline) {
			break
		}
	}

	if _, err := thin.Reclaim(ctx); err != nil {
		t.Logf("cleanup: reclaim: %v", err)
	}
}

func (oneSet) RunnerEnded(context.Context, string) (node.RunnerEnd, error) {
	return node.RunnerEndUnknown, nil
}
