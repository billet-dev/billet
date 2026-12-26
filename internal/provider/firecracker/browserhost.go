package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

var _ provider.BrowserHost = (*Provider)(nil)

// A BROWSER SESSION IS A RESTORE OF A BROWSER GOLDEN IN A NETWORK NAMESPACE OF ITS OWN
// (#1022), made by the same restore a workspace's fork is: the namespace and its rules
// recorded before anything is made and held until the fork is proved unique and released
// (#938, #1070), every port but the hold's unreachable until then, and the destroy's proof
// the same (#1094). The session it runs is recorded with its namespace (resources.Browser),
// and every finish, end and dial of a session judges the instance by it, under the lease's
// lock: one that names another session, or none, is left as it is. It never has a checkout,
// so nothing in it is anyone's data, and a fork that cannot be finished is ended and
// restored afresh.

// errNotThisSession is an instance under a session's name whose record names another
// session, or none: it is not that session's to finish, end or reach, and is left alone.
var errNotThisSession = errors.New("its record names no such browser session, so it is left as it is")

// errServedSince is a fork found not served as its start's full workspace that is served so by
// the time the teardown holds the lease's lock: something restored or recovered its rules
// meanwhile, and it is finished rather than ended.
var errServedSince = errors.New("its egress is its start's full workspace's by now")

// BrowserReady is nil when this node can start a browser session now: everything
// WorkspaceReady asks for its network and its goldens, an egress host to enforce its
// egress, and nothing of a checkout's.
func (p *Provider) BrowserReady(ctx context.Context) error {
	if !p.pool.IsValid() {
		return fmt.Errorf("%w: this node has no node.firecracker.workspace_network to give a browser session's "+
			"veth an address in", provider.ErrWorkspaceNotReady)
	}

	// A SESSION'S NAMESPACE IS ATTACHED TO THE EGRESS HOST, which enforces its egress (#1469),
	// so a node without one would answer ready and refuse every launch.
	if err := p.EgressReady(); err != nil {
		return fmt.Errorf("%w: a browser session's egress cannot be enforced: %w", provider.ErrWorkspaceNotReady,
			err)
	}

	if err := p.checkPoolRoutes(ctx); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	if err := p.ensureHostRules(ctx); err != nil {
		return fmt.Errorf("%w: the host's rules around browser sessions are not in force: %w",
			provider.ErrWorkspaceNotReady, err)
	}

	if _, err := p.goldens(); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	return nil
}

// LaunchBrowser restores the golden want names as spec's VMM, in a network namespace of
// its own, and answers only once the fork is recorded proved unique and released and its
// namespace is open.
//
// ASKED AGAIN, IT FINISHES: a launch whose answer was lost finds its fork by name and
// opens its namespace again as its record says. A fork of this session found never
// released, never proved, not executing, or not served as the full workspace its start
// asks (#1469) is ended and restored afresh, once in this call; an instance under its name
// recorded as anything else is left as it is.
func (p *Provider) LaunchBrowser(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	if err := provider.CheckBrowser(spec); err != nil {
		return nil, fmt.Errorf("firecracker: %w", err)
	}

	inst, err := p.launchBrowserOnce(ctx, spec, snapshot, want)
	if errors.Is(err, errEndedAfresh) && ctx.Err() == nil {
		p.log.Info("a browser session's fork was ended before it was finished; restoring it afresh",
			"runner", spec.Name, "reason", err)

		inst, err = p.launchBrowserOnce(ctx, spec, snapshot, want)
		if errors.Is(err, errEndedAfresh) {
			return nil, fmt.Errorf("firecracker: %s was restored afresh and ended again: %w", spec.Name, err)
		}
	}

	return inst, err
}

// launchBrowserOnce is one attempt of LaunchBrowser, answering errEndedAfresh for a
// fork it ended because it could not be finished.
func (p *Provider) launchBrowserOnce(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*Instance, error) {
	session := spec.Browser.SessionID

	inst, found, err := p.Find(ctx, spec.Name)
	if err != nil {
		return nil, err
	}

	// A RESTORE RELEASES ONLY A FORK PROVED UNIQUE, and opens its namespace only then
	// (startAndRestore).
	if !found {
		return p.Restore(ctx, spec, snapshot, want)
	}

	if !inst.Running {
		// ENDED ONLY AS THIS SESSION'S, AND ONLY ON WHAT ITS VMM ANSWERS under the
		// teardown's own hold of the lease's lock (notExecuting): one running by then is
		// finished like any other.
		err := p.destroyGuarded(context.WithoutCancel(ctx), spec.Name, func(j jail) error {
			res, err := resourcesOf(j)
			if err != nil {
				return err
			}

			if !sessionsFork(res, session) {
				return errNotThisSession
			}

			return p.notExecuting(ctx, j, res)
		})

		switch {
		case errors.Is(err, errExecutingNow):
			inst = &Instance{ID: spec.Name, Name: spec.Name, Running: true}
		case err != nil:
			return nil, fmt.Errorf("firecracker: %s exists and is not running, and could not be torn down: %w",
				spec.Name, err)
		default:
			return nil, fmt.Errorf("firecracker: %s was not executing, and was torn down: %w", spec.Name,
				errEndedAfresh)
		}
	}

	// A FORK WHOSE EGRESS IS NOT THE ONE ITS START ASKS IS ENDED AND RESTORED AFRESH (#1469, #1031):
	// one an older node process started open is refused nothing of its own, one started with
	// another deny list refuses another, and one started with another list of allowed hosts, or
	// none, reaches what its start does not allow; a start asked again by a plane that holds
	// sessions to wire 90 is answered by none of them. This process serves its rules so or it does
	// not; could-not-tell ends it too, and its session, never recorded running, loses nothing by a
	// fresh fork.
	if !p.servesAsAsked(spec) {
		err := p.destroyUnserved(context.WithoutCancel(ctx), spec, session)

		switch {
		case errors.Is(err, errServedSince):
		case err != nil:
			return nil, fmt.Errorf("firecracker: %s runs without the egress its start asks, and could not be "+
				"ended: %w", spec.Name, err)
		default:
			return nil, fmt.Errorf("firecracker: %s ran without the egress its start asks, and was ended: %w",
				spec.Name, errEndedAfresh)
		}
	}

	if err := p.finishBrowser(ctx, spec); err != nil {
		if !errors.Is(err, errNeverReleased) && !errors.Is(err, errNeverProved) {
			return nil, err
		}

		// A FORK NEVER RELEASED OR NEVER PROVED holds its golden's identity, and may wait
		// at its hold for ever: ended, on its record read again under the teardown's hold
		// of the lease's lock, and restored afresh.
		if derr := p.destroyUnproved(context.WithoutCancel(ctx), spec.Name, session); derr != nil {
			if errors.Is(derr, errProvedSince) {
				if err := p.finishBrowser(ctx, spec); err != nil {
					return nil, err
				}

				inst.Reused = true

				return inst, nil
			}

			return nil, errors.Join(err, fmt.Errorf("firecracker: %s could not be ended: %w", spec.Name, derr))
		}

		return nil, fmt.Errorf("firecracker: %s was ended: %w: %w", spec.Name, err, errEndedAfresh)
	}

	inst.Reused = true

	return inst, nil
}

// servesAsAsked says whether this process serves spec's fork under exactly the egress its start
// asks: a full workspace's (#1469), or its list of allowed hosts (#1031), each refusing exactly
// the start's deny list.
func (p *Provider) servesAsAsked(spec provider.Spec) bool {
	return p.egress != nil && p.egress.Serves(spec.Name, spec.Egress)
}

var _ provider.BrowserTeardown = (*Provider)(nil)

// DestroyBrowser ends instance only while its record, read under the same hold of the lease's
// lock that stops its VMM, is not another's (#1138), as a launch's own teardown is held
// (destroyUnserved, destroyUnproved): an instance recorded as another session's, a workspace's,
// or with a checkout, is left as it is, its charge with it. A RECORD THAT NAMES NOTHING (no
// workspace, no session, no checkout, or no record at all) is this compute's own restore cut off
// before it recorded its session, under the compute's own name, and is ended as Destroy would end
// it: refusing it would leave its compute charged for good, with nothing else to clear it. No jail
// is nothing to hold it to, and its leftovers are cleaned up as Destroy cleans them.
func (p *Provider) DestroyBrowser(ctx context.Context, instance, session string) (provider.Teardown, error) {
	// A TEARDOWN NAMING NO SESSION IS REFUSED BEFORE ANYTHING, since a record naming nothing would
	// otherwise be ended by it.
	if !provider.SessionID(session) {
		return provider.TeardownRequested, fmt.Errorf("firecracker: %w: the teardown names no session",
			provider.ErrNotWorkspace)
	}

	err := p.destroyGuarded(ctx, instance, func(j jail) error {
		// A RECORD THAT CANNOT BE READ STOPS NOTHING, its VMM among it: whose it is cannot be told, and
		// a plain destroy that stopped the guest first still failed on it, holding the charge.
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if namesNothing(res, instance) || sessionsFork(res, session) {
			return nil
		}

		return fmt.Errorf("firecracker: %w: %s %w", provider.ErrNotWorkspace, instance, errNotThisSession)
	})
	if err != nil {
		return provider.TeardownRequested, err
	}

	return provider.TeardownStopped, nil
}

// destroyUnserved ends spec's fork of session, not served as its start's full workspace, only
// while its record, read under the same hold of the lease's lock as the teardown, still names
// session and it is still not served so: what was not served when it was read may be by the time
// it is ended (errServedSince), as destroyUnproved asks its own question again.
func (p *Provider) destroyUnserved(ctx context.Context, spec provider.Spec, session string) error {
	return p.destroyGuarded(ctx, spec.Name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if !sessionsFork(res, session) {
			return errNotThisSession
		}

		if p.servesAsAsked(spec) {
			return errServedSince
		}

		return nil
	})
}

// finishBrowser opens a running fork of spec's session's namespace as its record says, under the
// lease's lock, only once the fork is recorded session's, proved unique and released: a
// launch whose open failed after the release left it held, and one asked again finds it
// so. The jail is found wherever it is, an earlier Firecracker build's directory among
// them.
func (p *Provider) finishBrowser(ctx context.Context, spec provider.Spec) error {
	name, session := spec.Name, spec.Browser.SessionID

	unlock, err := p.lockLease(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()

	_, res, _, err := p.workspaceJail(name)
	if err != nil {
		return err
	}

	if err := judgeBrowser(res, session); err != nil {
		if errors.Is(err, errNotThisSession) {
			return fmt.Errorf("firecracker: %s: %w", name, err)
		}

		return err
	}

	// ONE RESTORED IN ANOTHER STORE THAN ITS START NAMES, OR THAT RECORDED NONE, IS NOT THIS START'S (#2397): it may
	// run its golden's memory over a namesake disk. Refused, its network not opened, its compute's teardown to end it.
	if spec.ExpectedStore != "" && res.RootStore != spec.ExpectedStore {
		return fmt.Errorf("firecracker: %s runs from the store %q, and its start is held to %s", name,
			bounded(res.RootStore), bounded(spec.ExpectedStore))
	}

	return p.openWorkspaceNetwork(ctx, name)
}

// destroyUnproved ends a fork of session only while its record, read under the same hold of
// the lease's lock as the teardown, still lacks its proof: a launch beside this one may
// have ended that fork and restored a proved, released one under the same name since.
func (p *Provider) destroyUnproved(ctx context.Context, name, session string) error {
	return p.destroyGuarded(ctx, name, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if !sessionsFork(res, session) {
			return errNotThisSession
		}

		if res.Released && res.Unique.proved() {
			return errProvedSince
		}

		return nil
	})
}

// browserConnectBound bounds the local connect to a VMM's vsock socket, which DialBrowser
// makes holding the lease's lock.
const browserConnectBound = 5 * time.Second

// DialBrowser connects to port of session's guest. The record is judged, and the VMM's own
// vsock socket connected, under the lease's lock, so the connection is to the process that
// record describes and no other: a VMM replaced afterwards under the name has a socket of
// its own, and a uid of its own claim proves nothing, since the lowest free one is handed
// out again. The guest's handshake follows with the lock let go, so a slow guest holds up
// no teardown, restore or inventory. The jail is found wherever it is, and only this
// deployment's.
func (p *Provider) DialBrowser(ctx context.Context, instance, session string, port int) (io.ReadWriteCloser,
	error,
) {
	conn, res, err := p.browserConn(ctx, instance, session)
	if err != nil {
		return nil, err
	}

	stream, err := handshakeVsock(ctx, conn, res.UID, port)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("firecracker: %s: %w", instance, err)
	}

	return stream, nil
}

// browserConn connects to instance's VMM's vsock socket under the lease's lock, when the
// record says the instance is a fork of session proved unique and released.
func (p *Provider) browserConn(ctx context.Context, instance, session string) (net.Conn, resources, error) {
	if !provider.SessionID(session) {
		return nil, resources{}, fmt.Errorf("firecracker: %w: the dial names no session", provider.ErrNotWorkspace)
	}

	unlock, err := p.lockLease(ctx, instance)
	if err != nil {
		return nil, resources{}, err
	}
	defer unlock()

	j, res, _, err := p.workspaceJail(instance)
	if err != nil {
		return nil, resources{}, err
	}

	if err := judgeBrowser(res, session); err != nil {
		if errors.Is(err, errNotThisSession) {
			return nil, resources{}, fmt.Errorf("firecracker: %w: %s runs no such browser session",
				provider.ErrNotWorkspace, instance)
		}

		return nil, resources{}, fmt.Errorf("firecracker: %w: %s is not yet recorded proved unique and released",
			provider.ErrWorkspaceNotRunning, instance)
	}

	dial, cancel := context.WithTimeout(ctx, browserConnectBound)
	defer cancel()

	connect := p.vsockConnect
	if connect == nil {
		connect = func(ctx context.Context, path string) (net.Conn, error) {
			var d net.Dialer

			return d.DialContext(ctx, "unix", path)
		}
	}

	conn, err := connect(dial, j.vsockPath())
	if err != nil {
		return nil, resources{}, fmt.Errorf("firecracker: reach %s's vsock: %w", instance, err)
	}

	return conn, res, nil
}

// namesNothing is whether res holds nothing but what a restore claims before it records what it is
// for (its uid and gid, its tap and its cpus) and, from a teardown of the same lease whose jail
// would not go, its root's release: a restore cut off before it recorded its session, or a jail
// whose record is gone. Anything else (a runner's, a golden build's, a root a guest booted) is
// another's, which a session's teardown never ends.
func namesNothing(res resources, id string) bool {
	rest := res
	rest.UID, rest.GID, rest.Tap, rest.CPUs = 0, 0, "", ""

	if rest.RootDiscarded == id {
		rest.RootDiscarded = ""
	}

	return rest.zero()
}

// sessionsFork is whether res records a fork of session, in a namespace of its own and
// given no checkout: the one record a browser session's launch, finish, end or dial acts on.
func sessionsFork(res resources, session string) bool {
	return res.Workspace != nil && res.Browser == session && res.Checkout == "" &&
		res.Workspace.WorkspaceID == session
}

// judgeBrowser is nil when res is a fork of session, with no checkout, proved unique and
// released: errNotThisSession for a record of another session, none, or a workspace's
// checkout, and errNeverReleased or errNeverProved for one not yet released.
func judgeBrowser(res resources, session string) error {
	switch {
	case !sessionsFork(res, session):
		return errNotThisSession
	case !res.Released:
		return errNeverReleased
	case !res.Unique.proved():
		return errNeverProved
	}

	return nil
}
