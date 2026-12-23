package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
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
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// steeredProvider is the real Firecracker backend with the steps a storage charge ends by each held until the test
// lets it go: a capture whose evidence the plane refuses, a golden's reclaim and the listing after it, a
// workspace's destroy and its checkout's discard.
type steeredProvider struct {
	*firecracker.Provider

	// misname answers a capture that published with evidence of another scope: refused for good, where a
	// capture that only failed is asked again and answers what it published.
	misname  atomic.Bool
	reclaims refusal
	// listings refuses a listing asked once a reclaim has succeeded, so nothing proves what it removed gone.
	listings  refusal
	reclaimed atomic.Bool
	discards  refusal

	mu    sync.Mutex
	held  string
	enter func()
	free  chan struct{}
}

// refusal is a step refused, before it touches anything, while it is on, and how often it was.
type refusal struct {
	on  atomic.Bool
	got atomic.Int64
}

func (r *refusal) check(what string) error {
	if !r.on.Load() {
		return nil
	}

	r.got.Add(1)

	return errors.New("the test refuses " + what)
}

func (p *steeredProvider) Capture(ctx context.Context, id, snapshot, scope string) (provider.SnapshotEvidence, error) {
	evidence, err := p.Provider.Capture(ctx, id, snapshot, scope)
	if err == nil && p.misname.Load() {
		evidence.Scope = "acme/another"
	}

	return evidence, err
}

func (p *steeredProvider) ReclaimGolden(ctx context.Context, builder string) error {
	if err := p.reclaims.check("a golden's reclaim"); err != nil {
		return err
	}

	err := p.Provider.ReclaimGolden(ctx, builder)
	if err == nil {
		p.reclaimed.Store(true)
	}

	return err
}

func (p *steeredProvider) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	if p.reclaimed.Load() {
		if err := p.listings.check("a listing after a reclaim"); err != nil {
			return nil, err
		}
	}

	return p.Provider.GoldenDisks(ctx)
}

func (p *steeredProvider) DiscardWorkspace(ctx context.Context, ws, volume string, generations []string) error {
	if err := p.discards.check("a checkout's discard"); err != nil {
		return err
	}

	return p.Provider.DiscardWorkspace(ctx, ws, volume, generations)
}

func (p *steeredProvider) Destroy(ctx context.Context, id string) (provider.Teardown, error) {
	p.mu.Lock()
	held, enter, free := p.held == id, p.enter, p.free
	p.mu.Unlock()

	// EVERY TRY OF IT WAITS, so one whose caller gave up is not followed by one that goes through.
	if held {
		enter()

		select {
		case <-free:
		case <-ctx.Done():
			return provider.TeardownRequested, ctx.Err()
		}
	}

	return p.Provider.Destroy(ctx, id)
}

// holdDestroy holds every destroy of the instance id: entered closes as the first begins, and let lets them go on.
func (p *steeredProvider) holdDestroy(id string) (entered <-chan struct{}, let func()) {
	p.mu.Lock()
	defer p.mu.Unlock()

	begun, free := make(chan struct{}), make(chan struct{})
	p.held, p.enter, p.free = id, sync.OnceFunc(func() { close(begun) }), free

	return begun, sync.OnceFunc(func() { close(free) })
}

// poolNames is every name the cache pool holds, its trash's among them, read on ctx so a cleanup can ask.
func (env realWorkspaceHost) poolNames(ctx context.Context) ([]string, error) {
	var (
		names   []string
		trashed []struct{ ID, Name string }
	)

	for _, read := range []struct {
		into any
		args []string
	}{{&names, []string{"ls", env.ceph.CachePool}}, {&trashed, []string{"trash", "ls", "--all", env.ceph.CachePool}}} {
		out, err := exec.CommandContext(ctx, env.sandbox.OwnRBD(),
			append(append(realsandbox.CephArgs(env.ceph), "--format", "json"), read.args...)...).Output()
		if err != nil {
			return nil, fmt.Errorf("rbd %v: %w", read.args, err)
		}

		if err := json.Unmarshal(out, read.into); err != nil {
			return nil, fmt.Errorf("decode rbd %v: %w", read.args, err)
		}
	}

	// NULL, OR AN ENTRY WITH NO NAME, IS NO LISTING, and proves nothing gone.
	if names == nil || trashed == nil {
		return nil, errors.New("rbd answered no listing")
	}

	for _, e := range trashed {
		if e.ID == "" || e.Name == "" {
			return nil, errors.New("rbd listed a trashed image with no id or no name")
		}

		names = append(names, e.Name)
	}

	if slices.Contains(names, "") {
		return nil, errors.New("rbd listed an image with no name")
	}

	return names, nil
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

	if env.ceph.FSID == "" {
		t.Fatal("the test's cluster was not proved, and what this test removes is removed from that one alone")
	}

	if _, generation, _ := strings.Cut(env.image, "@"); generation == "" || generation == "verified" {
		t.Fatalf("BILLET_TEST_GOLDEN_IMAGE is %s, and this test measures the generation it builds: name one", env.image)
	}

	// provisioned is what the store says an image's size is, decoded into a value of its own.
	provisioned := func(image string) int64 {
		t.Helper()

		var info struct{ Size int64 }

		env.rbdJSON(t, &info, "info", image)

		if info.Size <= 0 {
			t.Fatalf("%s is provisioned at %d bytes", image, info.Size)
		}

		return info.Size
	}

	root := provisioned(env.ceph.ImagePool + "/" + env.image)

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
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Minute)
		defer cancel()

		var mine []string

		for _, ws := range workspaces {
			mine = append(mine, ws.Volume)

			if ws.CurrentCompute != "" {
				name := provider.InstanceName(ws.CurrentCompute)
				mine = append(mine, name)

				// WHAT IS NOT PROVED ENDED KEEPS ITS CHECKOUT: a removal asked of one still mapped would fail,
				// and the sandbox's teardown never unmaps a name a run asked to remove.
				if _, err := steered.Provider.Destroy(ctx, name); err != nil {
					t.Errorf("cleanup: destroy the workspace's VMM, whose checkout %s is left: %v", ws.Volume, err)

					continue
				}

				env.purgeTrashed(t, ctx, name)
			}

			// THE PROVIDER'S OWN DISCARD, which lets go of a mapping that finished late before it removes.
			if err := steered.Provider.DiscardWorkspace(ctx, ws.ID, ws.Volume, nil); err != nil {
				t.Errorf("cleanup: discard the workspace's checkout: %v", err)

				continue
			}

			env.purgeTrashed(t, ctx, ws.Volume)
		}

		for _, g := range goldens {
			if g.BuilderCompute == "" {
				continue
			}

			mine = append(mine, g.BuilderCompute)

			builder := provider.InstanceName(g.BuilderCompute)
			mine = append(mine, builder)

			// ITS FAMILY ONLY ONCE ITS BUILDER IS PROVED ENDED, by the provider's own reclaim, which refuses it
			// otherwise.
			if _, err := steered.Provider.Destroy(ctx, builder); err != nil {
				t.Errorf("cleanup: destroy a golden's builder, whose family is left: %v", err)

				continue
			}

			env.purgeTrashed(t, ctx, builder)

			if err := steered.Provider.ReclaimGolden(ctx, g.BuilderCompute); err != nil {
				t.Errorf("cleanup: reclaim the golden of %s, which is left: %v", builder, err)

				continue
			}

			env.removeGolden(t, g)
			env.purgeTrashed(t, ctx, "golden-"+g.BuilderCompute)
		}

		names, err := env.poolNames(ctx)
		if err != nil {
			t.Errorf("cleanup: what the test left in the pool could not be read: %v", err)
		}

		for _, n := range names {
			if slices.ContainsFunc(mine, func(m string) bool { return m != "" && strings.Contains(n, m) }) {
				t.Errorf("cleanup: %s is left in the pool or its trash", n)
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

		goldens[g.ID] = g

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

	names, err := env.poolNames(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	if refused.BuilderCompute == "" || slices.ContainsFunc(names, func(n string) bool {
		return strings.Contains(n, refused.BuilderCompute)
	}) {
		t.Fatalf("a build refused before its clone (builder %q) left something in the pool or its trash: %q", refused.BuilderCompute, names)
	}

	if got := charged(); got != 0 {
		t.Fatalf("a build refused before its clone is charged %d", got)
	}

	// 2. A BUILD THAT FAILS WITH ITS FAMILY IN THE STORE IS CHARGED UNTIL A LISTING PROVES THE FAMILY GONE: while
	// its reclaim is refused, and once it is reclaimed and nothing has listed the store since.
	steered.misname.Store(true)
	steered.reclaims.on.Store(true)
	steered.listings.on.Store(true)

	failed := build()
	if failed.State != workspace.GoldenFailed || !strings.Contains(failed.Detail, "acme/another") ||
		failed.ReservedBytes != root {
		t.Fatalf("the second build is %s, reserving %d (%s), want its evidence refused for its scope, reserving %d",
			failed.State, failed.ReservedBytes, failed.Detail, root)
	}

	steered.misname.Store(false)

	family := "golden-" + failed.BuilderCompute

	stillCharged := func(when string, inStore bool) {
		t.Helper()

		if got, is := charged(), env.volumeListed(t, family); got != root || is != inStore ||
			!inStore && (env.volumeListed(t, family+"-state") || env.volumeListed(t, family+"-memory")) {
			t.Fatalf("%s, the failed build is charged %d with its family in the store %t, want %d and %t", when, got, is,
				root, inStore)
		}
	}

	waitUntilWithin(t, 2*time.Minute, "the failed build's reclaim to be asked twice", func() bool {
		return steered.reclaims.got.Load() >= 2
	})
	stillCharged("while its reclaim is refused", true)

	steered.reclaims.on.Store(false)

	waitUntilWithin(t, 5*time.Minute, "the store to be listed twice after the reclaim", func() bool {
		return steered.reclaimed.Load() && steered.listings.got.Load() >= 2
	})
	stillCharged("reclaimed and not listed since", false)

	steered.listings.on.Store(false)

	waitUntilWithin(t, 2*time.Minute, "the failed build's charge to end", func() bool { return charged() == 0 })

	// 3. THE NEXT IS CHARGED WHAT ITS STORE PROVISIONS ITS DISK AT.
	golden := build()
	if golden.State != workspace.GoldenPublished || golden.DiskBytes != root || !golden.RootHeld {
		t.Fatalf("the third build is %s, its disk read at %d (held %t: %s), want it published at the store's %d",
			golden.State, golden.DiskBytes, golden.RootHeld, golden.Detail, root)
	}

	if got, is := charged(), provisioned(env.ceph.CachePool+"/golden-"+golden.BuilderCompute); got != is {
		t.Fatalf("the golden is charged %d, and its store provisions its disk at %d", got, is)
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
			ws = workspaceIn(t, s, ws.ID)

			return ws.State == workspace.StateRunning
		})

		return ws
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

	name := provider.InstanceName(first.CurrentCompute)

	instances, err := s.provider.List(t.Context())
	if err != nil {
		t.Fatalf("list the host: %v", err)
	}

	if got := workspaceIn(t, s, first.ID); got.State != workspace.StateRunning || got.CurrentCompute != first.CurrentCompute ||
		!slices.ContainsFunc(instances, func(i *provider.Instance) bool {
			return i.Name == name && i.Running && i.RunningObserved && !i.Ended
		}) {
		t.Fatalf("after the refusal the first workspace is %s on %s, or its VMM is not seen running", got.State,
			got.CurrentCompute)
	}

	// wholeCharge is that the first workspace is charged both its disks: any charge at all would refuse the next.
	wholeCharge := func(when string) {
		t.Helper()

		if got := charged(); got != 2*root+checkout {
			t.Fatalf("%s, the golden and the first workspace are charged %d, want %d", when, got, 2*root+checkout)
		}
	}

	// 5. NOT WHILE THE FIRST'S VMM IS BEING ENDED, NOR WHILE ITS CHECKOUT IS STILL IN THE STORE, AND AS SOON AS
	// ITS REMOVAL IS PROVED.
	steered.discards.on.Store(true)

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

	wholeCharge("while the first's VMM is being ended")

	if _, err := create("early"); !errors.Is(err, alloc.ErrStorageCap) {
		t.Fatalf("a workspace asked for while the first is being ended: %v, want it refused for storage", err)
	}

	let()

	waitUntilWithin(t, 3*time.Minute, "the first workspace's checkout to be asked discarded twice", func() bool {
		return steered.discards.got.Load() >= 2
	})

	if listed(t, s.provider, name) || !env.volumeListed(t, first.Volume) {
		t.Fatalf("before its discard, the first workspace's VMM is listed %t and its checkout %t, want only the checkout",
			listed(t, s.provider, name), env.volumeListed(t, first.Volume))
	}

	wholeCharge("before the first's checkout is discarded")

	if _, err := create("between"); !errors.Is(err, alloc.ErrStorageCap) {
		t.Fatalf("a workspace asked for while the first's checkout is in the store: %v, want it refused for storage", err)
	}

	steered.discards.on.Store(false)

	waitUntilWithin(t, 3*time.Minute, "the first workspace to be destroyed", func() bool {
		return workspaceIn(t, s, first.ID).State == workspace.StateDestroyed
	})

	if env.volumeListed(t, first.Volume) {
		t.Fatalf("the first workspace's charge ended with its checkout %s still in the pool", first.Volume)
	}

	if got := charged(); got != root {
		t.Fatalf("with the first workspace removed the golden alone is charged %d, want %d", got, root)
	}

	second, err := create("after")
	if err != nil {
		t.Fatalf("a workspace asked for once the first's removal was proved: %v", err)
	}

	running(second)
}
