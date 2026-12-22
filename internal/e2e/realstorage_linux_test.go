package e2e

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// steeredProvider is the real Firecracker backend with three steps a test steers: a capture that does its work
// and then answers failed, a golden's reclaim refused before it touches the store, and a destroy held until it is
// let go.
type steeredProvider struct {
	*firecracker.Provider

	failCaptures atomic.Bool
	captured     atomic.Int64

	refuseReclaims atomic.Bool
	refused        atomic.Int64

	mu            sync.Mutex
	held          string
	entered, free chan struct{}
}

func (p *steeredProvider) Capture(ctx context.Context, id, snapshot, scope string) (provider.SnapshotEvidence, error) {
	evidence, err := p.Provider.Capture(ctx, id, snapshot, scope)
	if err != nil || !p.failCaptures.Load() {
		return evidence, err
	}

	p.captured.Add(1)

	return provider.SnapshotEvidence{}, errors.New("the test fails a capture whose family is in the store")
}

func (p *steeredProvider) ReclaimGolden(ctx context.Context, builder string) error {
	if p.refuseReclaims.Load() {
		p.refused.Add(1)

		return errors.New("the test refuses a golden's reclaim")
	}

	return p.Provider.ReclaimGolden(ctx, builder)
}

func (p *steeredProvider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	p.mu.Lock()
	held, entered, free := p.held == id, p.entered, p.free
	if held {
		p.held = ""
	}
	p.mu.Unlock()

	if held {
		close(entered)

		select {
		case <-free:
		case <-ctx.Done():
			return provider.TeardownRequested, ctx.Err()
		}
	}

	return p.Provider.Destroy(ctx, id)
}

// holdDestroy holds the next destroy of the instance id: entered closes as it begins, and let lets it go on.
func (p *steeredProvider) holdDestroy(id string) (entered <-chan struct{}, let func()) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.held, p.entered, p.free = id, make(chan struct{}), make(chan struct{})

	return p.entered, sync.OnceFunc(func() { close(p.free) })
}

// poolNames is every name the cache pool holds, its trash's among them.
func (env realWorkspaceHost) poolNames(t *testing.T) []string {
	t.Helper()

	var (
		names   []string
		trashed []struct{ Name string }
	)

	env.rbdJSON(t, &names, "ls", env.ceph.CachePool)
	env.rbdJSON(t, &trashed, "trash", "ls", "--all", env.ceph.CachePool)

	for _, e := range trashed {
		names = append(names, e.Name)
	}

	return names
}

// A STORAGE LIMIT ON A REAL STORE, AS A PERSON MEETS IT (#516): with room for one golden and one workspace of it, a
// build whose root its node finds larger than was reserved is refused before anything is cloned, and the next
// reserves that size; a build that fails with its family in the store is charged until a listing proves the family
// gone; a published golden is charged what its store provisions its disk at; one workspace is admitted and the next
// refused, the first running on; and the next is admitted once the first's removal is proved, never while its VMM
// is being ended. It needs what TestRealFirecrackerWorkspaceLivesUntilItsOwnerDestroysIt does.
func TestRealStorageLimitAdmitsWhatTheStoreHasRoomFor(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	var info struct{ Size int64 }

	env.rbdJSON(t, &info, "info", env.ceph.ImagePool+"/"+env.image)

	root := info.Size
	if root <= 0 {
		t.Fatalf("%s is provisioned at %d bytes", env.image, root)
	}

	// THE CHECKOUT env.build GIVES A WORKSPACE.
	const checkout = int64(config.GiB)

	var (
		steered    *steeredProvider
		goldens    = map[string]workspace.Golden{}
		workspaces []workspace.Workspace
	)

	// AFTER THE STACK'S OWN TEARDOWN, so registered before it: the VMMs, then what they mapped, then the goldens
	// their roots read.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Minute)
		defer cancel()

		for _, ws := range workspaces {
			if ws.CurrentCompute != "" {
				if _, err := steered.Provider.Destroy(ctx, provider.InstanceName(ws.CurrentCompute)); err != nil {
					t.Logf("cleanup: destroy a workspace's VMM: %v", err)
				}

				env.purgeTrashed(t, ctx, provider.InstanceName(ws.CurrentCompute))
			}

			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+ws.Volume)
			env.purgeTrashed(t, ctx, ws.Volume)
		}

		for _, g := range goldens {
			if g.BuilderCompute != "" {
				env.removeGolden(t, g)
				env.purgeTrashed(t, ctx, "golden-"+g.BuilderCompute)
			}
		}
	})

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		backend, ok := env.build(t, deployment).(*firecracker.Provider)
		if !ok {
			t.Fatal("the real host's backend is not Firecracker's")
		}

		steered = &steeredProvider{Provider: backend}

		return steered
	}), withConfigure(func(c *config.Config) {
		c.Server.Workspaces = &config.WorkspacesConfig{
			GoldenImages: []string{env.image}, MaxVCPU: 2, MaxMemory: config.GiB,
			MaxStorage: config.ByteSize(2*root + checkout),
			Network:    &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{"example.com"}}},
		}
	}))
	stop := s.run(t)
	defer stop()

	ctl := s.scheduler.Workspaces()

	build := func() workspace.Golden {
		t.Helper()

		g, err := ctl.BuildGolden(t.Context(), alloc.GoldenBuildRequest{
			Scope: "acme/test", Image: env.image, VCPU: 2, Memory: config.GiB, RequestedBy: "e2e",
		}, workspacectl.DeclarationRead{})
		if err != nil {
			t.Fatalf("BuildGolden: %v", err)
		}

		waitUntilWithin(t, 5*time.Minute, "golden "+g.ID+" to be published or failed", func() bool {
			got, err := s.alloc.Golden(t.Context(), g.ID)
			if err != nil {
				t.Fatalf("read golden: %v", err)
			}

			g, goldens[g.ID] = got, got

			return g.State == workspace.GoldenPublished || g.State == workspace.GoldenFailed
		})

		return g
	}

	charged := func() int64 {
		t.Helper()

		sum, unknown, err := s.alloc.StorageTotals(t.Context())
		if err != nil || unknown != 0 {
			t.Fatalf("what the limit sums: %d and %d it cannot tell (%v)", sum, unknown, err)
		}

		return sum
	}

	// 1. REFUSED BEFORE ANYTHING IS CLONED, by the size the store says.
	refused := build()
	if refused.State != workspace.GoldenFailed || refused.RefusedRootBytes != root {
		t.Fatalf("the first build is %s, its root refused at %d (%s), want it refused at the store's %d", refused.State,
			refused.RefusedRootBytes, refused.Detail, root)
	}

	if names := env.poolNames(t); refused.BuilderCompute == "" || slices.ContainsFunc(names, func(n string) bool {
		return strings.Contains(n, refused.BuilderCompute)
	}) {
		t.Fatalf("a build refused before its clone (builder %q) left something in the pool: %q", refused.BuilderCompute, names)
	}

	if got := charged(); got != 0 {
		t.Fatalf("a build refused before its clone is charged %d", got)
	}

	// 2. A BUILD THAT FAILS WITH ITS FAMILY IN THE STORE IS CHARGED UNTIL A LISTING PROVES THE FAMILY GONE.
	steered.failCaptures.Store(true)
	steered.refuseReclaims.Store(true)

	failed := build()
	if failed.State != workspace.GoldenFailed || steered.captured.Load() == 0 || failed.ReservedBytes != root {
		t.Fatalf("the second build is %s after %d captures, reserving %d (%s), want it failed by the test's capture, "+
			"reserving %d", failed.State, steered.captured.Load(), failed.ReservedBytes, failed.Detail, root)
	}

	steered.failCaptures.Store(false)

	family := "golden-" + failed.BuilderCompute

	// TWO RECLAIMS REFUSED, so passes ran over a store that still holds the family.
	waitUntilWithin(t, 2*time.Minute, "the failed build's family to be asked reclaimed", func() bool {
		return steered.refused.Load() >= 2
	})

	if got := charged(); got != root || !env.volumeListed(t, family) {
		t.Fatalf("a failed build whose family is in the store (listed %t) is charged %d, want its reservation %d",
			env.volumeListed(t, family), got, root)
	}

	steered.refuseReclaims.Store(false)

	waitUntilWithin(t, 5*time.Minute, "the failed build's charge to end", func() bool { return charged() == 0 })

	if env.volumeListed(t, family) {
		t.Fatal("the failed build's charge ended with its family still in the store")
	}

	// 3. THE NEXT IS CHARGED WHAT ITS STORE PROVISIONS ITS DISK AT.
	golden := build()
	if golden.State != workspace.GoldenPublished || golden.DiskBytes != root || !golden.RootHeld {
		t.Fatalf("the third build is %s, its disk read at %d (held %t: %s), want it published at the store's %d",
			golden.State, golden.DiskBytes, golden.RootHeld, golden.Detail, root)
	}

	env.rbdJSON(t, &info, "info", env.ceph.CachePool+"/golden-"+golden.BuilderCompute)

	if got := charged(); got != info.Size {
		t.Fatalf("the golden is charged %d, and its store provisions its disk at %d", got, info.Size)
	}

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	create := func(name string) (workspace.Workspace, error) {
		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: "acme", Repository: "acme/test", Name: name,
			GoldenID: golden.ID, By: "octocat",
		})
		if err == nil {
			workspaces = append(workspaces, ws)
		}

		return ws, err
	}

	running := func(ws workspace.Workspace) workspace.Workspace {
		t.Helper()

		waitUntilWithin(t, 3*time.Minute, "workspace "+ws.Name+" to run", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
		})

		return workspaceIn(t, s, ws.ID)
	}

	// 4. ONE FITS, AND THE NEXT IS REFUSED WITHOUT TOUCHING IT.
	first, err := create("fits")
	if err != nil {
		t.Fatalf("a workspace the limit has room for: %v", err)
	}

	first = running(first)

	if got := charged(); got != 2*root+checkout {
		t.Fatalf("a golden and a workspace of it are charged %d, want %d", got, 2*root+checkout)
	}

	if _, err := create("past"); !errors.Is(err, alloc.ErrStorageCap) {
		t.Fatalf("a workspace past the limit: %v, want it refused for storage", err)
	}

	// 5. NOT WHILE THE FIRST IS BEING ENDED, AND AS SOON AS ITS REMOVAL IS PROVED.
	name := provider.InstanceName(first.CurrentCompute)

	entered, let := steered.holdDestroy(name)
	defer let()

	if err := ctl.Request(t.Context(), first.ID, workspace.RequestDestroy, "octocat"); err != nil {
		t.Fatalf("request destroy: %v", err)
	}

	select {
	case <-entered:
	case <-time.After(2 * time.Minute):
		t.Fatal("the workspace's VMM was not asked to end")
	}

	if !listed(t, s.provider, name) {
		t.Fatal("the refused create ended the workspace the limit summed")
	}

	if _, err := create("early"); !errors.Is(err, alloc.ErrStorageCap) {
		t.Fatalf("a workspace asked for while the first is being ended: %v, want it refused for storage", err)
	}

	let()

	waitUntilWithin(t, 3*time.Minute, "the first workspace to be destroyed", func() bool {
		return workspaceIn(t, s, first.ID).State == workspace.StateDestroyed
	})

	if env.volumeListed(t, first.Volume) {
		t.Fatalf("the first workspace's charge ended with its checkout %s still in the pool", first.Volume)
	}

	second, err := create("after")
	if err != nil {
		t.Fatalf("a workspace asked for once the first's removal was proved: %v", err)
	}

	running(second)
}
