package guestgolden

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/goldenspec"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/guestsetup"
)

const stackDeclaration = `version: 1
compose: {files: [compose.yaml], project: app}
build:
  warm_up: [make, seed]
services:
  db: {class: warm, health: compose}
  api: {class: checkout, health: {http: "http://127.0.0.1:3000/healthz"}}
  migrate: {class: checkout, health: {exited: 0}}
`

func id(n byte) string { return strings.Repeat(string(rune('0'+n)), 64) }

// plain is a plain local volume, the one mount a warm container may hold.
var plain = Mount{Type: "volume", Driver: "local"}

// fakeDocker is dockerd as the build sees it: what compose names, the containers Up makes,
// and every call in order.
type fakeDocker struct {
	mu     sync.Mutex
	events *[]string

	services []string
	// made is what Up makes; extra is what dockerd holds besides (a warm-up's own run).
	made, extra []Container
	held        []Container
	// listErr fails every Containers from the call numbered listErrFrom on.
	listErr     error
	listErrFrom int
	lists       int
	// stuck leaves Remove's containers where they are; alsoRemoves is what else Remove takes,
	// and afterRemove changes what is left.
	stuck       bool
	alsoRemoves []string
	afterRemove func([]Container)
	// staleHealth leaves every healthy container's last probe where it was before the first
	// look, as a healthcheck that has not run since would; probeDuringRemove leaves it where
	// Remove left it, a probe that passed while the checkout's services were going.
	staleHealth       bool
	probeDuringRemove bool
	probedAt          time.Time
	// startErr and upErr fail dockerd's start and compose's up.
	startErr, upErr error
	// prepareErr fails the checkout services' images.
	prepareErr error
}

func (d *fakeDocker) record(e string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	*d.events = append(*d.events, e)
}

func (d *fakeDocker) Start(context.Context) error { d.record("start"); return d.startErr }

func (d *fakeDocker) Services(context.Context) ([]string, error) {
	d.record("services")

	return slices.Clone(d.services), nil
}

func (d *fakeDocker) Up(context.Context) error {
	d.record("up")
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.upErr != nil {
		return d.upErr
	}

	d.held = append(slices.Clone(d.made), d.extra...)

	return nil
}

// errNoServices is the fake's refusal of a list naming none, as the guest's own refuses it.
var errNoServices = errors.New("no service named")

// Prepare records the services whose images were made, and makes no container.
func (d *fakeDocker) Prepare(_ context.Context, services []string) error {
	if len(services) == 0 {
		return errNoServices
	}

	d.record("prepare " + strings.Join(services, ","))

	return d.prepareErr
}

// UpServicesBuilt makes the named services' containers alone, and what dockerd holds besides.
func (d *fakeDocker) UpServicesBuilt(_ context.Context, services []string) error {
	if len(services) == 0 {
		return errNoServices
	}

	d.record("up " + strings.Join(services, ","))
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.upErr != nil {
		return d.upErr
	}

	d.held = append(slices.DeleteFunc(slices.Clone(d.made), func(c Container) bool {
		return !slices.Contains(services, c.Service)
	}), d.extra...)

	return nil
}

func (d *fakeDocker) Containers(context.Context) ([]Container, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.lists++
	if d.listErr != nil && d.lists >= d.listErrFrom {
		return nil, d.listErr
	}

	// EACH LOOK FINDS A HEALTHY CONTAINER PROBED JUST NOW, unless its probes stopped.
	out := slices.Clone(d.held)
	for i := range out {
		switch {
		case out[i].Health != "healthy":
		case !d.probedAt.IsZero():
			out[i].HealthAt = d.probedAt
		case !d.staleHealth:
			out[i].HealthAt = time.Now()
		}
	}

	return out, nil
}

func (d *fakeDocker) Remove(_ context.Context, services []string) error {
	d.record("remove " + strings.Join(services, ","))
	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.stuck {
		gone := append(slices.Clone(services), d.alsoRemoves...)
		d.held = slices.DeleteFunc(d.held, func(c Container) bool { return slices.Contains(gone, c.Service) })
	}

	if d.afterRemove != nil {
		d.afterRemove(d.held)
	}

	if d.probeDuringRemove {
		d.probedAt = time.Now()
		d.staleHealth = true
	}

	return nil
}

// stackGuest is a guest whose stack comes up healthy, and records what each step was asked.
type stackGuest struct {
	events  []string
	docker  *fakeDocker
	probe   bool
	warmErr error
	record  *StackRecord
	// declared is the declaration the build recorded.
	declared *goldenspec.Spec
}

func aStackGuest() *stackGuest {
	g := &stackGuest{probe: true}
	g.docker = &fakeDocker{events: &g.events, services: []string{"api", "db", "migrate"},
		made: []Container{
			{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy", Mounts: []Mount{plain}},
			{ID: id(2), Project: "app", Service: "api", State: "running", Mounts: []Mount{{Type: "bind"}}},
			{ID: id(3), Project: "app", Service: "migrate", State: "exited"},
		}}

	return g
}

func (g *stackGuest) steps() StackSteps {
	return StackSteps{
		Checkout: func(_ context.Context, checkout, commit string) error {
			g.events = append(g.events, "checkout "+commit+" in "+checkout)

			return nil
		},
		Docker: func(compose goldenspec.Compose, checkout string) Docker {
			g.events = append(g.events, "docker "+compose.Project+" in "+checkout)

			return g.docker
		},
		Probe: func(context.Context, goldenspec.Health) bool { return g.probe },
		WarmUp: func(_ context.Context, argv []string, checkout string) error {
			g.events = append(g.events, "warm-up "+strings.Join(argv, " ")+" in "+checkout)

			return g.warmErr
		},
		Empty: func(checkout string) error { g.events = append(g.events, "empty "+checkout); return nil },
		Declaration: func(spec goldenspec.Spec) error {
			g.events = append(g.events, "declaration")
			g.declared = &spec

			return nil
		},
		Record: func(r StackRecord) error { g.events = append(g.events, "record"); g.record = &r; return nil },
		Poll:   time.Millisecond,
	}
}

func aStackSpec(t *testing.T) goldenspec.Spec {
	t.Helper()

	spec, err := goldenspec.Parse([]byte(stackDeclaration))
	if err != nil {
		t.Fatal(err)
	}

	return spec
}

// A BUILD BRINGS ITS WARM STACK UP AND LEAVES THE GOLDEN IT (#518): the commit checked out,
// dockerd started, every service compose names classed, the checkout services' images made and
// none of them started (a build holds no secrets, which a workspace's start gives them), the warm
// services up and healthy, the warm-up run, anything of the checkout services removed, every
// container judged, the checkout emptied, and the warm stack recorded, in that order.
func TestABuildLeavesTheGoldenItsWarmStack(t *testing.T) {
	t.Parallel()

	g := aStackGuest()

	if why := bringUp(t.Context(), aStackSpec(t), theCheckout, aCommit, g.steps()); why != "" {
		t.Fatalf("bringUp = %q, want the stack up", why)
	}

	want := []string{"checkout " + aCommit + " in " + theCheckout, "docker app in " + theCheckout, "start",
		"services", "prepare api,migrate", "up db",
		"warm-up make seed in " + theCheckout, "remove api,migrate", "empty " + theCheckout, "declaration", "record"}
	if !slices.Equal(g.events, want) {
		t.Errorf("the build's steps were %q, want %q", g.events, want)
	}

	if g.record == nil || g.record.Project != "app" || len(g.record.Services) != 1 ||
		!slices.Equal(g.record.Services["db"].Containers, []string{id(1)}) ||
		g.record.Services["db"].Health != (goldenspec.Health{Kind: goldenspec.HealthCompose}) {
		t.Errorf("the warm stack recorded is %+v, want db by its one container and its declared check", g.record)
	}
}

// WHAT A GOLDEN MAY NOT CARRY REFUSES IT, BY ITS REASON (#518): a service billet cannot class,
// a container no declared warm service owns, a warm container given anything of the guest's
// or holding anything but named volumes, a one-shot that failed, a warm-up that failed, and a
// stack never healthy within the bound.
func TestWhatAGoldenMayNotCarryRefusesIt(t *testing.T) {
	t.Parallel()

	warm := func(mutate func(*Container)) func(*stackGuest) {
		return func(g *stackGuest) { mutate(&g.docker.made[0]) }
	}

	for name, c := range map[string]struct {
		mutate func(*stackGuest)
		want   string
	}{
		"a service compose names that is not classed": {func(g *stackGuest) {
			g.docker.services = append(g.docker.services, "worker")
		}, guesthold.RefusedUnclassified},
		"a classed service compose does not name": {func(g *stackGuest) {
			g.docker.services = []string{"api", "db"}
		}, guesthold.RefusedUnclassified},
		"a container the warm-up ran": {func(g *stackGuest) {
			g.docker.extra = []Container{{ID: id(4), State: "running"}}
		}, guesthold.RefusedUnclassified},
		"another project's container": {func(g *stackGuest) {
			g.docker.extra = []Container{{ID: id(4), Project: "other", Service: "db", State: "running"}}
		}, guesthold.RefusedUnclassified},
		"a privileged warm container":            {warm(func(c *Container) { c.Privileged = true }), guesthold.RefusedWarm},
		"a warm container on the host's network": {warm(func(c *Container) { c.HostNetwork = true }), guesthold.RefusedWarm},
		"a warm container in the host's pids":    {warm(func(c *Container) { c.HostPID = true }), guesthold.RefusedWarm},
		"a warm container in the host's ipc":     {warm(func(c *Container) { c.HostIPC = true }), guesthold.RefusedWarm},
		"a warm container with a capability":     {warm(func(c *Container) { c.CapAdd = []string{"SYS_ADMIN"} }), guesthold.RefusedWarm},
		"a warm container with a device":         {warm(func(c *Container) { c.Devices = 1 }), guesthold.RefusedWarm},
		"a warm container binding a path": {warm(func(c *Container) {
			c.Mounts = []Mount{plain, {Type: "bind"}}
		}), guesthold.RefusedWarm},
		"a warm container on a volume binding a path": {warm(func(c *Container) {
			c.Mounts = []Mount{{Type: "volume", Driver: "local", Options: 3}}
		}), guesthold.RefusedWarm},
		"a warm container on another driver's volume": {warm(func(c *Container) {
			c.Mounts = []Mount{{Type: "volume", Driver: "nfs"}}
		}), guesthold.RefusedWarm},
		"a warm container on tmpfs": {warm(func(c *Container) {
			c.Mounts = []Mount{{Type: "tmpfs"}}
		}), guesthold.RefusedWarm},
		"a warm container in the host's uts":     {warm(func(c *Container) { c.HostUTS = true }), guesthold.RefusedWarm},
		"a warm container in the host's userns":  {warm(func(c *Container) { c.HostUserns = true }), guesthold.RefusedWarm},
		"a warm container in the host's cgroups": {warm(func(c *Container) { c.HostCgroupns = true }), guesthold.RefusedWarm},
		"a warm container unconfined":            {warm(func(c *Container) { c.Unconfined = true }), guesthold.RefusedWarm},
		"a warm container under a cgroup of its own": {warm(func(c *Container) {
			c.CgroupParent = "/elsewhere"
		}), guesthold.RefusedWarm},
		"a compose run left beside a warm service": {func(g *stackGuest) {
			g.docker.extra = []Container{{ID: id(4), Project: "app", Service: "db", State: "running", Health: "healthy",
				Mounts: []Mount{plain}, OneOff: true}}
		}, guesthold.RefusedUnclassified},
		"the checkout services' images not made": {func(g *stackGuest) {
			g.docker.prepareErr = errors.New("pull access denied")
		}, guesthold.RefusedBuild},
		"a warm service that died": {warm(func(c *Container) { c.State = "exited" }), guesthold.RefusedUnhealthy},
		"a warm-up that failed": {func(g *stackGuest) {
			g.warmErr = errors.New("exit status 2")
		}, guesthold.RefusedBuild},
		// ONE THE WARM-UP STARTED, which the build removes, and which would not go.
		"a checkout service that never went": {func(g *stackGuest) {
			g.docker.extra = []Container{g.docker.made[1]}
			g.docker.stuck = true
		}, guesthold.RefusedTimedOut},
		"a warm service whose own healthcheck never passes": {warm(func(c *Container) {
			c.Health = "starting"
		}), guesthold.RefusedTimedOut},
		"a warm service gone with the checkout's": {func(g *stackGuest) {
			g.docker.alsoRemoves = []string{"db"}
		}, guesthold.RefusedTimedOut},
		"dockerd unread at the last look": {func(g *stackGuest) {
			g.docker.listErr, g.docker.listErrFrom = errors.New("dockerd"), 5
		}, guesthold.RefusedBuild},
		"a warm service healthy only by a probe from before the checkout's went": {func(g *stackGuest) {
			g.docker.staleHealth = true
		}, guesthold.RefusedTimedOut},
		"a warm service probed only while the checkout's were going": {func(g *stackGuest) {
			g.docker.probeDuringRemove = true
		}, guesthold.RefusedTimedOut},
		"a warm service unhealthy once the checkout's are gone": {func(g *stackGuest) {
			g.docker.afterRemove = func(held []Container) {
				for i := range held {
					if held[i].Service == "db" {
						held[i].Health = "unhealthy"
					}
				}
			}
		}, guesthold.RefusedTimedOut},
	} {
		g := aStackGuest()
		c.mutate(g)

		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)

		why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, g.steps())
		cancel()

		if why != c.want {
			t.Errorf("%s: bringUp = %q after %q, want %q", name, why, g.events, c.want)
		}

		if slices.Contains(g.events, "record") || slices.Contains(g.events, "empty "+theCheckout) {
			t.Errorf("%s: the build recorded a stack or emptied its checkout: %q", name, g.events)
		}
	}
}

// A BUILD GIVEN NO WAY TO BRING ITS STACK UP IS UNFIT, never built.
func TestABuildWithNoStackStepsIsUnfit(t *testing.T) {
	t.Parallel()

	if why := bringUp(t.Context(), aStackSpec(t), theCheckout, aCommit, StackSteps{}); why != guesthold.RefusedBuild {
		t.Errorf("bringUp with no steps = %q, want unfit for its build", why)
	}
}

// A STACK RECORD IS WRITTEN WHOLE AND ONLY AS ONE: a project, and every warm service by a
// container named whole.
func TestAStackRecordIsWrittenWhole(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "lib", "golden-stack.json")

	compose := goldenspec.Health{Kind: goldenspec.HealthCompose}
	good := StackRecord{Project: "app", Services: map[string]StackService{"db": {Containers: []string{id(1)},
		Health: compose}}}
	if err := WriteStack(path, good); err != nil {
		t.Fatalf("WriteStack: %v", err)
	}

	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the stack record's mode: %v, %v, want 0600", info, err)
	}

	for name, r := range map[string]StackRecord{
		"no project":        {Services: good.Services},
		"a service unnamed": {Project: "app", Services: map[string]StackService{"db": {}}},
		"a short id": {Project: "app", Services: map[string]StackService{"db": {Containers: []string{"abc"},
			Health: compose}}},
		"no check": {Project: "app", Services: map[string]StackService{"db": {Containers: []string{id(1)}}}},
		"a check no fork asks": {Project: "app", Services: map[string]StackService{"db": {Containers: []string{id(1)},
			Health: goldenspec.Health{Kind: goldenspec.HealthExited}}}},
		"an http check with no url": {Project: "app", Services: map[string]StackService{"db": {Containers: []string{id(1)},
			Health: goldenspec.Health{Kind: goldenspec.HealthHTTP}}}},
		"a tcp check with no port": {Project: "app", Services: map[string]StackService{"db": {Containers: []string{id(1)},
			Health: goldenspec.Health{Kind: goldenspec.HealthTCP}}}},
		"compose's check with an exit code": {Project: "app", Services: map[string]StackService{"db": {
			Containers: []string{id(1)}, Health: goldenspec.Health{Kind: goldenspec.HealthCompose, Code: 1}}}},
		"an http check off the loopback": {Project: "app", Services: map[string]StackService{"db": {
			Containers: []string{id(1)}, Health: goldenspec.Health{Kind: goldenspec.HealthHTTP,
				URL: "http://example.com/healthz"}}}},
	} {
		if err := WriteStack(path, r); err == nil {
			t.Errorf("%s: WriteStack wrote it", name)
		}
	}
}

// A BUILD THAT CAME UP PAST ITS BOUND IS TIMED OUT, THOUGH ITS CONTEXT HAS NOT BEEN TOLD (#2342): the
// build's clock past build.timeout says so, as a context's timer would a moment later.
func TestABuildThatCameUpPastItsBoundIsTimedOut(t *testing.T) {
	t.Parallel()

	g := aGuest()
	g.file = []byte(stackDeclaration)

	req := aRequest()
	req.Digest = goldenspec.FileDigest(g.file)

	sg := aStackGuest()
	steps := g.steps()
	steps.Stack = sg.steps()

	past := time.Now().Add(req.Timeout + time.Hour)
	steps.Now = func() time.Time { return past }

	got := Build(t.Context(), req, theCheckout, steps)
	if got.State != Failed || got.Reason != guesthold.RefusedTimedOut {
		t.Errorf("a build that came up past its bound: Build = %+v, want timed out", got)
	}
}

// A STEP THAT FAILED AT ITS BOUND IS TIMED OUT, THOUGH ITS CONTEXT HAS NOT BEEN TOLD (#2342), and one
// that failed within it is the build's.
func TestAStepThatFailedAtItsBoundIsTimedOut(t *testing.T) {
	t.Parallel()

	if got := failed(untoldDeadline{t.Context()}); got != guesthold.RefusedTimedOut {
		t.Errorf("a step that failed past its bound: %q, want timed out", got)
	}

	within, stop := context.WithTimeout(t.Context(), time.Hour)
	defer stop()

	if got := failed(within); got != guesthold.RefusedBuild {
		t.Errorf("a step that failed within its bound: %q, want the build", got)
	}

	if got := ended(untoldDeadline{t.Context()}, guestsetup.ReasonWarmUpFailed); got != guestsetup.ReasonTimedOut {
		t.Errorf("a setup step that failed past its bound: %q, want timed out", got)
	}

	if got := ended(within, guestsetup.ReasonWarmUpFailed); got != guestsetup.ReasonWarmUpFailed {
		t.Errorf("a setup step that failed within its bound: %q, want its own reason", got)
	}
}

// untoldDeadline is a context whose deadline has passed and which has not been told so yet.
type untoldDeadline struct{ context.Context }

func (untoldDeadline) Deadline() (time.Time, bool) { return time.Unix(1, 0), true }

// A BUILD WHOSE STACK CAME UP IS BUILT, CLAIMING WHAT ITS GUEST READ (#518): the commit its
// clone holds and the digest of the declaration's bytes, the stack brought up from them.
func TestABuildWhoseStackCameUpIsBuilt(t *testing.T) {
	t.Parallel()

	g := aGuest()
	g.file = []byte(stackDeclaration)

	req := aRequest()
	req.Digest = goldenspec.FileDigest(g.file)

	sg := aStackGuest()
	steps := g.steps()
	steps.Stack = sg.steps()

	got := Build(t.Context(), req, theCheckout, steps)
	if got != (Outcome{State: Built, Commit: aCommit, Digest: req.Digest}) {
		t.Errorf("a build whose stack came up: Build = %+v after %q, want built claiming what it read", got, sg.events)
	}

	// AND A STACK THAT DID NOT COME UP IS UNFIT FOR ITS OWN REASON, naming what it read.
	broken := aStackGuest()
	broken.docker.made[0].Privileged = true
	steps.Stack = broken.steps()

	got = Build(t.Context(), req, theCheckout, steps)
	if got != (Outcome{State: Failed, Reason: guesthold.RefusedWarm, Commit: aCommit, Digest: req.Digest}) {
		t.Errorf("a build whose warm container is privileged: Build = %+v, want unfit as warm", got)
	}
}

// A STACK OF CHECKOUT SERVICES ALONE LEAVES NO WARM ONE, AND IS BUILT ALL THE SAME (#518).
func TestAStackOfCheckoutServicesAloneIsBuilt(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte("version: 1\ncompose: {files: [compose.yaml], project: app}\n" +
		"services:\n  api: {class: checkout, health: {http: \"http://127.0.0.1:3000/\"}}\n"))
	if err != nil {
		t.Fatal(err)
	}

	g := aStackGuest()
	g.docker.services = []string{"api"}
	g.docker.made = g.docker.made[1:2]

	if why := bringUp(t.Context(), spec, theCheckout, aCommit, g.steps()); why != "" {
		t.Fatalf("bringUp = %q after %q, want the stack up", why, g.events)
	}

	if g.record == nil || g.record.Project != "app" || len(g.record.Services) != 0 {
		t.Errorf("the warm stack recorded is %+v, want the project and no warm service", g.record)
	}

	if err := WriteStack(filepath.Join(t.TempDir(), "golden-stack.json"), *g.record); err != nil {
		t.Errorf("a stack of no warm service is not written: %v", err)
	}
}

// A BUILD THAT RUNS PAST ITS BOUND WHILE IT RECORDS ITS STACK IS NEVER BUILT (#518).
func TestABuildPastItsBoundAtItsRecordIsNeverBuilt(t *testing.T) {
	t.Parallel()

	g := aStackGuest()
	steps := g.steps()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	steps.Record = func(StackRecord) error {
		cancel()

		return nil
	}

	if why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, steps); why != guesthold.RefusedTimedOut {
		t.Errorf("a bound ended at the record: bringUp = %q, want unfit for its timeout", why)
	}
}

// A WARM CONTAINER NOT RUNNING AT THE LAST LOOK IS NEVER CARRIED (#518): paused, created or
// restarting, it is not what a fork would resume.
func TestAWarmContainerNotRunningIsNeverCarried(t *testing.T) {
	t.Parallel()

	// A WARM CONTAINER HEALTHY BY DOCKER'S STATUS ALONE, its last probe failed or begun before the
	// checkout's went, is not carried: docker keeps healthy through failed probes until its
	// retries run out.
	removed := time.Now()
	for name, at := range map[string]time.Time{
		"its last probe failed":             {},
		"its last probe begun before then":  removed.Add(-time.Second),
		"its last probe begun as they went": removed,
	} {
		c := Container{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy", HealthAt: at,
			Mounts: []Mount{plain}}
		if _, why := judge(aStackSpec(t), []Container{c}, removed); why != guesthold.RefusedUnhealthy {
			t.Errorf("a warm container, %s: judge = %q, want unfit as unhealthy", name, why)
		}
	}

	fresh := Container{ID: id(1), Project: "app", Service: "db", State: "running", Health: "healthy",
		HealthAt: removed.Add(time.Second), Mounts: []Mount{plain}}
	if _, why := judge(aStackSpec(t), []Container{fresh}, removed); why != "" {
		t.Errorf("a warm container probed since: judge = %q, want it carried", why)
	}

	// A WARM CONTAINER ITS OWN HEALTHCHECK CALLS UNHEALTHY AT THE LAST LOOK IS NOT CARRIED.
	sick := Container{ID: id(1), Project: "app", Service: "db", State: "running", Health: "unhealthy",
		Mounts: []Mount{plain}}
	if _, why := judge(aStackSpec(t), []Container{sick}, time.Time{}); why != guesthold.RefusedUnhealthy {
		t.Errorf("a warm container unhealthy at the last look: judge = %q, want unfit as unhealthy", why)
	}

	// AND A WARM SERVICE WITH NO CONTAINER LEFT IS NOT CARRIED.
	if _, why := judge(aStackSpec(t), nil, time.Time{}); why != guesthold.RefusedUnhealthy {
		t.Errorf("no warm container at all: judge = %q, want unfit as unhealthy", why)
	}

	for _, state := range []string{"paused", "created", "restarting"} {
		c := Container{ID: id(1), Project: "app", Service: "db", State: state, Health: "healthy", Mounts: []Mount{plain}}

		if _, why := judge(aStackSpec(t), []Container{c}, time.Time{}); why != guesthold.RefusedWarm {
			t.Errorf("a %s warm container: judge = %q, want unfit as warm", state, why)
		}
	}
}

// A BUILD NEVER STARTS A CHECKOUT SERVICE (a build holds no secrets): one whose health would fail
// fails no build, since it is never started, and nothing of it is held when the stack is judged.
func TestABuildNeverStartsACheckoutService(t *testing.T) {
	t.Parallel()

	g := aStackGuest()
	g.docker.made[2].ExitCode = 1
	g.probe = false

	// BOUNDED, so a build waiting for a checkout service fails here rather than at the package's
	// own timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if why := bringUp(ctx, aStackSpec(t), theCheckout, aCommit, g.steps()); why != "" {
		t.Fatalf("bringUp = %q, want built: no checkout service is started, healthy or not", why)
	}

	for _, e := range g.events {
		if e == "up" || strings.HasPrefix(e, "up ") && e != "up db" {
			t.Fatalf("the build started %q; want the warm services alone", e)
		}
	}

	if g.record == nil || len(g.record.Services) != 1 || g.record.Services["db"].Containers == nil {
		t.Fatalf("the golden records %+v; want its warm service alone", g.record)
	}
}

// A WARM SERVICE'S OWN HTTP OR TCP CHECK IS ASKED ON THE GUEST'S LOOPBACK, and one never passing
// times the build out.
func TestAWarmServicesProbeHoldsTheBuild(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte(`version: 1
compose: {files: [compose.yaml], project: app}
services:
  db: {class: warm, health: {tcp: 5432}}
`))
	if err != nil {
		t.Fatal(err)
	}

	for _, probe := range []bool{true, false} {
		g := aStackGuest()
		g.docker.services = []string{"db"}
		g.docker.made = g.docker.made[:1]
		g.docker.made[0].Health = ""
		g.probe = probe

		// ROOM TO PASS, and a short bound to time out in.
		bound := map[bool]time.Duration{true: 30 * time.Second, false: 300 * time.Millisecond}[probe]
		ctx, cancel := context.WithTimeout(t.Context(), bound)
		why := bringUp(ctx, spec, theCheckout, aCommit, g.steps())

		cancel()

		if want := map[bool]string{true: "", false: guesthold.RefusedTimedOut}[probe]; why != want {
			t.Errorf("a warm service whose probe answers %t: bringUp = %q, want %q", probe, why, want)
		}

		// A DECLARATION OF WARM SERVICES ALONE PREPARES NOTHING, its warm list never taken for a
		// checkout one; preparing an empty list the fake refuses, as the guest's own does.
		if slices.ContainsFunc(g.events, func(e string) bool { return strings.HasPrefix(e, "prepare") }) {
			t.Errorf("a declaration with no checkout service prepared one: %q", g.events)
		}
	}
}

// A DECLARATION OF CHECKOUT SERVICES ALONE STARTS NOTHING: its images are made, and compose's up,
// which would read no service named as every one, is never asked.
func TestADeclarationOfCheckoutServicesAloneStartsNothing(t *testing.T) {
	t.Parallel()

	spec, err := goldenspec.Parse([]byte(`version: 1
compose: {files: [compose.yaml], project: app}
services:
  api: {class: checkout, health: {http: "http://127.0.0.1:3000/healthz"}}
  migrate: {class: checkout, health: {exited: 0}}
`))
	if err != nil {
		t.Fatal(err)
	}

	g := aStackGuest()
	g.docker.services = []string{"api", "migrate"}

	if why := bringUp(t.Context(), spec, theCheckout, aCommit, g.steps()); why != "" {
		t.Fatalf("bringUp = %q, want built", why)
	}

	for _, e := range g.events {
		if e == "up" || strings.HasPrefix(e, "up ") {
			t.Fatalf("a declaration of checkout services alone was brought up: %q", g.events)
		}
	}

	if !slices.Contains(g.events, "prepare api,migrate") {
		t.Fatalf("its images were not made: %q", g.events)
	}
}
