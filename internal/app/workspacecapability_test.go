package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/simulated"
)

// notSuspending is a backend seen as everything a node reads its workspace capability
// from but WorkspaceSuspender.
type notSuspending interface {
	provider.Provider
	provider.GoldenStore
	provider.GoldenCapturer
	provider.HostFingerprinter
	provider.WorkspaceHost
}

// hostOnly hides every method of the backend it wraps but notSuspending's.
type hostOnly struct{ notSuspending }

// forking is a backend seen as notSuspending is, and forking too.
type forking interface {
	notSuspending
	provider.WorkspaceForker
}

// forkingOnly is a backend that runs workspaces and forks them, and does not suspend.
type forkingOnly struct{ forking }

// A NODE SAYS IT SUSPENDS ONLY WHEN ITS PROVIDER IS A WORKSPACESUSPENDER (#1070), which
// carries the readiness a resume needs: the simulated backend is one and says so, and
// the same backend seen as everything else does not.
func TestANodeSaysItSuspendsOnlyFromTheInterface(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	c := NodeWorkspaceCapability(t.Context(), p, log)
	if c == nil || !c.Runs || !c.Suspends || c.Forks {
		t.Fatalf("the simulated backend's capability is %+v, want it to run and suspend, its forking "+
			"left to its suspending", c)
	}

	host := hostOnly{p}
	if _, suspends := any(host).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the stand-in is a WorkspaceSuspender")
	}

	if c := NodeWorkspaceCapability(t.Context(), host, log); c == nil || !c.Runs || c.Suspends || c.Forks {
		t.Errorf("a backend that runs workspaces and does not suspend or fork says %+v, want it only to run", c)
	}

	// A BACKEND THAT FORKS AND DOES NOT SUSPEND SAYS SO APART (#1150).
	forker := forkingOnly{p}
	if _, suspends := any(forker).(provider.WorkspaceSuspender); suspends {
		t.Fatal("the forking stand-in is a WorkspaceSuspender")
	}

	if c := NodeWorkspaceCapability(t.Context(), forker, log); c == nil || !c.Runs || c.Suspends || !c.Forks {
		t.Errorf("a backend that forks and does not suspend says %+v, want it to run and fork only", c)
	}
}

// browsingHost is hostOnly with a browser host whose readiness the test says.
type browsingHost struct {
	hostOnly

	ready error
}

func (b browsingHost) BrowserReady(context.Context) error { return b.ready }

func (b browsingHost) LaunchBrowser(context.Context, provider.Spec, string, provider.SnapshotEvidence) (
	*provider.Instance, error,
) {
	return nil, errors.New("not reached")
}

func (b browsingHost) DialBrowser(context.Context, string, string, int) (io.ReadWriteCloser, error) {
	return nil, errors.New("not reached")
}

// A NODE SAYS IT RUNS BROWSER SESSIONS ONLY WHEN ITS PROVIDER IS A BROWSERHOST THAT IS READY
// NOW (#1022): one that is not ready, or is no browser host, says nothing of them, and the
// rest of what it says is unchanged.
func TestANodeSaysItRunsBrowserSessionsOnlyWhenItsHostIsReady(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		backend provider.Provider
		want    bool
	}{
		"a ready browser host":     {browsingHost{hostOnly: hostOnly{p}}, true},
		"a browser host not ready": {browsingHost{hostOnly: hostOnly{p}, ready: errors.New("no range")}, false},
		"no browser host":          {hostOnly{p}, false},
	} {
		c := NodeWorkspaceCapability(t.Context(), tc.backend, log)
		if c == nil || !c.Runs || c.Browsers != tc.want {
			t.Errorf("%s says %+v, want it to run workspaces and browsers %t", name, c, tc.want)
		}
	}
}

// refusingHost is hostOnly whose node learns its own address, and has learned one when held.
type refusingHost struct {
	hostOnly

	learns, held bool
}

func (r refusingHost) OwnAddress() (bool, bool) { return r.learns, r.held }

// buildingRefuser is a refusingHost that runs no workspace yet and builds goldens.
type buildingRefuser struct{ refusingHost }

func (buildingRefuser) WorkspaceReady(context.Context) error {
	return errors.New("no workspace volumes")
}

// A NODE THAT RUNS NO WORKSPACE YET AND BUILDS GOLDENS SAYS ITS OWN ADDRESS TOO (#1511): under the
// requirement its builds are placed only on its yes, which it must send to be placed one.
func TestANodeThatRunsNoWorkspaceSaysItsOwnAddress(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	c := NodeWorkspaceCapability(t.Context(),
		buildingRefuser{refusingHost{hostOnly: hostOnly{p}, learns: true, held: true}}, slog.New(slog.DiscardHandler))
	if c == nil || c.Runs || !c.Builds || c.OwnAddress != nodeapi.OwnAddressRefused {
		t.Errorf("a builder that runs no workspace says %+v, want it to build and say %q of its own address", c,
			nodeapi.OwnAddressRefused)
	}
}

// A NODE SAYS IT REFUSES ITS OWN ADDRESS ONLY WHEN ITS PROVIDER HOLDS ONE (#1437), that it has
// learned none while it learns one and holds none, and nothing at all when it learns none, so
// its registration reaches an older plane as before.
func TestANodeSaysItRefusesItsOwnAddressOnlyWhenItHoldsOne(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		backend provider.Provider
		want    string
	}{
		"one held":           {refusingHost{hostOnly: hostOnly{p}, learns: true, held: true}, nodeapi.OwnAddressRefused},
		"learns, none held":  {refusingHost{hostOnly: hostOnly{p}, learns: true}, nodeapi.OwnAddressUnlearned},
		"learns none":        {refusingHost{hostOnly: hostOnly{p}}, ""},
		"no such capability": {hostOnly{p}, ""},
	} {
		c := NodeWorkspaceCapability(t.Context(), tc.backend, log)
		if c == nil || !c.Runs || c.OwnAddress != tc.want {
			t.Errorf("%s says %+v, want it to run workspaces and say %q of its own address", name, c, tc.want)
		}
	}
}

// sizingHost is hostOnly saying the size it creates a checkout at, and not ready when told.
type sizingHost struct {
	hostOnly

	bytes int64
	ready error
}

func (s sizingHost) WorkspaceVolumeBytes() int64 { return s.bytes }

func (s sizingHost) WorkspaceReady(ctx context.Context) error {
	if s.ready != nil {
		return s.ready
	}

	return s.hostOnly.WorkspaceReady(ctx)
}

// A NODE SAYS THE SIZE ITS CHECKOUTS ARE CREATED AT ONLY WHEN ITS PROVIDER SAYS IT AND IT RUNS
// WORKSPACES (#516): a backend without the interface says none, and one not ready to run a
// workspace creates no checkout and says none either.
func TestANodeSaysItsCheckoutSizeOnlyWhereItRunsWorkspaces(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	const size = int64(1) << 35

	sized := sizingHost{hostOnly: hostOnly{p}, bytes: size}
	if _, ok := any(sized).(provider.WorkspaceVolumeSizer); !ok {
		t.Fatal("the stand-in is not a WorkspaceVolumeSizer")
	}

	if c := NodeWorkspaceCapability(t.Context(), sized, log); c == nil || !c.Runs || c.VolumeBytes != size {
		t.Errorf("a backend that runs workspaces and sizes its checkouts says %+v, want it to run at %d", c, size)
	}

	if c := NodeWorkspaceCapability(t.Context(), hostOnly{p}, log); c == nil || !c.Runs || c.VolumeBytes != 0 {
		t.Errorf("a backend that does not size its checkouts says %+v, want it to run and say no size", c)
	}

	unready := sizingHost{hostOnly: hostOnly{p}, bytes: size,
		ready: fmt.Errorf("%w: no network", provider.ErrWorkspaceNotReady)}
	if c := NodeWorkspaceCapability(t.Context(), unready, log); c == nil || c.Runs || c.VolumeBytes != 0 {
		t.Errorf("a backend not ready to run a workspace says %+v, want it to run none and say no size", c)
	}
}

// gated is the simulated backend behind a suspend gate that answers err.
type gated struct {
	*simulated.Provider
	err error
}

func (g gated) SuspendReady(context.Context) error { return g.err }

// A NODE WHOSE HOST MAY NOT SUSPEND SAYS IT DOES NOT (#514): a backend's gate that refuses its host
// keeps its node from saying it suspends, and one that admits it changes nothing.
func TestANodeWhoseHostMayNotSuspendSaysItDoesNot(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	// FORKING IS SAID APART BY A NODE THAT DOES NOT SUSPEND, so one whose gate refuses says it forks.
	refused := fmt.Errorf("%w: Firecracker v1.16.1", provider.ErrSuspendUnsupported)
	if c := NodeWorkspaceCapability(t.Context(), gated{p, refused}, log); c == nil || !c.Runs || c.Suspends ||
		!c.Forks {
		t.Errorf("a node whose gate refuses says %+v, want it to run and fork and not suspend", c)
	}

	// A GATE THAT COULD NOT TELL CHANGES NOTHING: a node holding generations that said it does not
	// suspend would be refused its registration, and each suspension asks the gate again.
	if c := NodeWorkspaceCapability(t.Context(), gated{p, errors.New("firecracker --version: timed out")}, log); c == nil ||
		!c.Runs || !c.Suspends {
		t.Errorf("a node whose gate could not tell says %+v, want it to suspend as before", c)
	}

	if c := NodeWorkspaceCapability(t.Context(), gated{p, nil}, log); c == nil || !c.Runs || !c.Suspends || c.Forks {
		t.Errorf("a node whose gate admits says %+v, want it to suspend, its forking left to its suspending", c)
	}
}

// coldHost is a backend whose runner-fork gate answers err.
type coldHost struct {
	notSuspending
	err error
}

func (h coldHost) RunnerForkSupported() error { return h.err }

// A NODE SAYS ITS RUNNERS START COLD ONLY WHERE ITS GATE PROVES IT (#2498): not for a gate that answers they do not,
// nor one that could not tell, nor a backend with no gate.
func TestANodeSaysItsRunnersStartColdOnlyOnProof(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	for name, tc := range map[string]struct {
		p    provider.Provider
		want bool
	}{
		"refused":           {coldHost{p, fmt.Errorf("%w: no range", provider.ErrRunnerForkUnsupported)}, true},
		"supported":         {coldHost{p, nil}, false},
		"could not tell":    {coldHost{p, errors.New("the probe failed")}, false},
		"a backend unasked": {hostOnly{p}, false},
	} {
		c := NodeWorkspaceCapability(t.Context(), tc.p, slog.New(slog.DiscardHandler))
		if c == nil || c.ColdRunners != tc.want {
			t.Errorf("%s: the capability is %+v, want cold runners %t", name, c, tc.want)
		}
	}
}

// storeless is a backend whose golden store cannot say what it is.
type storeless struct{ coldHost }

func (storeless) StoreID(context.Context) (string, error) {
	return "", errors.New("ceph fsid timed out")
}

// A STORE THAT CANNOT SAY WHAT IT IS HIDES NO PROOF THAT RUNNERS START COLD (#2498): the node says that alone, and
// nothing where its runners do not.
func TestANodeWithoutItsStoreStillSaysItsRunnersStartCold(t *testing.T) {
	t.Parallel()

	p, err := simulated.New("deployment-a")
	if err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.DiscardHandler)
	cold := storeless{coldHost{p, provider.ErrRunnerForkUnsupported}}

	if c := NodeWorkspaceCapability(t.Context(), cold, log); c == nil ||
		!reflect.DeepEqual(*c, nodeapi.WorkspaceCapability{ColdRunners: true}) {
		t.Errorf("a node that starts runners cold, its store unread, says %+v, want that alone", c)
	}

	if c := NodeWorkspaceCapability(t.Context(), storeless{coldHost{p, nil}}, log); c != nil {
		t.Errorf("a node whose store is unread says %+v, want nothing", c)
	}
}
