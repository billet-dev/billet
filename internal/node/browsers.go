package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// The node runtime's half of an application's browser session (#1022): a restore of a
// browser golden in a namespace of its own, the same restore a workspace's fork is, and
// then its guest engine (#1021, ADR-042) started over the engine's control port, which no
// stream ever reaches. Like a workspace's VMM it has no request, no runner and no TTL:
// only the control plane's destroy ends it, and its capacity leaves only on that proof.

// Timing for reaching a session's engine, whose unit the guest's agent starts without
// waiting on it once the fork is released.
var (
	// engineWait bounds how long a launch waits for the engine to listen.
	engineWait = 90 * time.Second
	// passkeysPause is how long an engine that said its Chrome does not refuse passkeys rests before
	// it is asked again.
	passkeysPause = 5 * time.Second
	// engineRetry is how often the engine's port is asked again meanwhile.
	engineRetry = 250 * time.Millisecond
)

// errEngineBusy is an engine starting or stopping a launch already, which a launch asked
// again answers as could-not-tell.
var errEngineBusy = errors.New("the session's browser engine is starting or stopping a launch already")

// browserStart is one start a launch answered: what it asked, the engine's launch, and the
// answer it gave, timings and all.
type browserStart struct {
	asked  string
	launch string
	answer nodeapi.BrowserStarted
	// passkeysAsked is whether its engine was asked of its passkeys (#2452), so an answer saying
	// nothing of them is could-not-tell, and passkeysRound the round of its golden's it was asked in.
	passkeysAsked bool
	passkeysRound int64
}

// browserStarts are the browser sessions' starts this process answered, by compute.
type browserStarts struct {
	mu     sync.Mutex
	starts map[string]browserStart
}

func (b *browserStarts) get(compute string) (browserStart, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	s, ok := b.starts[compute]

	return s, ok
}

func (b *browserStarts) put(compute string, s browserStart) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.starts == nil {
		b.starts = map[string]browserStart{}
	}

	b.starts[compute] = s
}

func (b *browserStarts) forget(compute string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.starts, compute)
}

// askedOf is what a start asks, as one comparable value: its session, its identity as the
// engine is sent it (defaults filled, spelling aside, and a learning start's chosen fields
// alone) and whether it learns.
func askedOf(b *nodeapi.BrowserStart, id guestbrowser.Identity) (string, error) {
	if b.Learn {
		id = id.Chosen()
	}

	identity, err := json.Marshal(id)
	if err != nil {
		return "", fmt.Errorf("encode the browser session's identity: %w", err)
	}

	// AND THE PROFILE IT RESTORES: a start from another pack is another start.
	var profile string
	if b.Profile != nil {
		profile = strconv.FormatInt(b.Profile.Size, 10) + ":" + b.Profile.Digest
	}

	return b.Session + "\x00" + strconv.FormatBool(b.Learn) + "\x00" + string(identity) + "\x00" + profile, nil
}

// browserSpec is the spec a browser session's VMM is started from: its namespace, with no
// volume and no preview port, and its egress a full workspace's.
//
// REFUSED WHAT A WORKSPACE IS (#1469): every public destination as a listed policy, or its own
// list of allowed hosts (#1031), whose own chain refuses the internal ranges, the host's
// networks, this node's own public addresses and the operator's deny list, rewritten at every
// sweep and closed when they cannot be read. A start names its network so
// (VersionBrowserPublic, VersionBrowserHosts); one an older plane said Open runs every public
// destination, with no deny list, which that plane never sent. A WORKSPACE'S LIST IS REFUSED,
// not compiled: egress.Compile adds GitHub's runner endpoints to every such list, which a
// browser session's own list must not carry unseen; its hosts are compiled alone.
func browserSpec(name string, cmd nodeapi.WorkspaceCommand) (provider.Spec, error) {
	b := cmd.Browser

	policy, err := browserPolicy(b, cmd.Network)
	if err != nil {
		return provider.Spec{}, err
	}

	return provider.Spec{
		Name: name, Image: cmd.Image, VCPU: cmd.VCPU, Memory: cmd.Memory, Trust: provider.TrustTrusted,
		Workload: provider.WorkloadBrowser, Egress: policy,
		// RESTORED FROM THE STORE ITS GOLDEN IS IN OR NOT AT ALL (#2397): a node registered since on another cluster
		// may hold the golden's copy, and its disk's name there is another's.
		ExpectedStore: cmd.Store,
		Workspace:     &provider.WorkspaceSpec{WorkspaceID: b.Session},
		Browser: &provider.BrowserSpec{SessionID: b.Session, EgressProbe: egressProbeOf(b),
			StrictEgress: b.StrictEgress},
	}, nil
}

// egressProbeOf is where b's start measures its session's egress (#1565): an https URL with
// nothing of a credential in it, and a probe, or nothing, which leaves the address unknown and
// never refuses the start.
func egressProbeOf(b *nodeapi.BrowserStart) *provider.EgressProbe {
	p := b.EgressProbe
	if p == nil || p.Probe == nil || p.Probe.Reveal() == "" {
		return nil
	}

	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}

	return &provider.EgressProbe{URL: u.String(), Probe: provider.NewProbeSecret(p.Probe.Reveal())}
}

// strictUnprobed is a strict start whose probe could not be read (#1565): refused, unmeasured, since a
// strict session never runs unmeasured.
func strictUnprobed(b *nodeapi.BrowserStart) bool {
	return b.StrictEgress && egressProbeOf(b) == nil
}

// browserPolicy is a session's egress from what its start says: a network that is every
// public destination, or its list of allowed hosts (#1031), each with its deny list, or Open
// from an older plane; nothing else.
func browserPolicy(b *nodeapi.BrowserStart, network *nodeapi.WorkspaceNetwork) (*egress.Policy, error) {
	switch {
	case network == nil && b.Open:
		return egress.Public(), nil
	case network == nil || b.Open:
		return nil, errors.New("a browser session's command names its network or says its egress open, and this " +
			"one says both or neither")
	case len(network.Allow) > 0:
		return nil, errors.New("a browser session's network names a workspace's list, which a session never has")
	case len(network.PreviewPorts) > 0 || len(network.Previews) > 0:
		return nil, errors.New("a browser session's network names preview ports, which only a workspace has")
	case network.Public == (len(network.Hosts) > 0):
		return nil, errors.New("a browser session's network is every public destination or its list of allowed " +
			"hosts, and this one is both or neither")
	case network.Public:
		return withDeny(egress.Public(), network.Deny, "browser session")
	}

	// ITS OWN EXACT HOSTS, NEVER COMPILED WITH GITHUB'S ENDPOINTS (#1031): a list that does not read
	// is refused, never run open.
	policy, err := egress.CompileHosts(network.Hosts)
	if err != nil {
		return nil, fmt.Errorf("the browser session's allowed hosts: %w", err)
	}

	// AND ONE ITS ENGINE HOLDS CHROME TO, asked before anything is restored for a list it would refuse.
	if err := guestbrowser.CheckHosts(policy.Hosts()); err != nil {
		return nil, fmt.Errorf("the browser session's allowed hosts are not ones its engine takes: %w", err)
	}

	return withDeny(policy, network.Deny, "browser session")
}

// browserIdentity is the identity a session's engine starts from, read as the engine
// reads it: whole when pinned, its chosen fields alone when it learns.
func browserIdentity(b *nodeapi.BrowserStart) (guestbrowser.Identity, error) {
	decode := guestbrowser.DecodeIdentity
	if b.Learn {
		decode = guestbrowser.DecodeChosenIdentity
	}

	id, err := decode([]byte(b.Identity))
	if err != nil {
		return guestbrowser.Identity{}, fmt.Errorf("the browser session's identity: %w", err)
	}

	return id, nil
}

func (r *Runner) browserLaunch(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	// AN ID THAT NAMES NO INSTANCE PROVES NOTHING: no instance can be asked about it, so the
	// launch answers neither started nor absent.
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	// REFUSED BEFORE ANYTHING IS ASKED, and answered nothing started only where nothing is
	// there: a launch asked again may find what the first one started.
	refuse := func(err error) error {
		out.NothingStarted = r.nothingStarted(ctx, name)

		if out.NothingStarted {
			r.forgetProfiles(cmd.Compute)
		}

		return err
	}

	if cmd.Browser == nil {
		return refuse(errors.New("a browser session's launch names no session"))
	}

	if err := workspace.CheckID(cmd.Browser.Session); err != nil {
		return refuse(fmt.Errorf("the command's session: %w", err))
	}

	id, err := browserIdentity(cmd.Browser)
	if err != nil {
		return refuse(err)
	}

	spec, err := browserSpec(name, cmd)
	if err != nil {
		return refuse(err)
	}

	if cmd.Golden == nil {
		return refuse(errors.New("a browser session starts from a golden, and the command names none"))
	}

	host, err := capability[provider.BrowserHost](r.provider, "run a browser session")
	if err != nil {
		return refuse(err)
	}

	if cmd.Browser.Launch != "" {
		return refuse(errors.New("a browser session's start names a launch, which only a save stops"))
	}

	if strictUnprobed(cmd.Browser) {
		err := refuse(&provider.EgressRefusal{Reason: provider.EgressUnmeasured})

		// SAID ONLY BESIDE NOTHING STARTED: a start asked again may find what the first one started.
		if out.NothingStarted {
			out.EgressRefused = provider.EgressUnmeasured
		}

		return err
	}

	// A PROFILE THE START RESTORES IS HERE, VERIFIED, BEFORE ANYTHING IS ASKED (#1023),
	// whenever its spool holds it. One absent is said so, nothing done, for the plane to
	// push again, unless this process answered the start already, which it answers again
	// without it while its engine runs that launch.
	var pack *os.File

	took := &startTimes{began: time.Now()}

	if p := cmd.Browser.Profile; p != nil {
		pack, err = r.loadedProfile(ctx, cmd.Compute, cmd.Browser.Session, *p)

		_, answered := r.browsers.get(cmd.Compute)

		switch {
		case errors.Is(err, errProfileAbsent) && !answered:
			out.ProfileAbsent, out.NotAttempted = true, true

			return err
		case err != nil && !errors.Is(err, errProfileAbsent):
			return err
		case pack != nil:
			defer func() { _ = pack.Close() }()
		}
	}

	checked := time.Now()
	took.profile = checked.Sub(took.began)

	inst, found, err := r.provider.Find(ctx, name)
	if err != nil {
		return fmt.Errorf("find %s: %w", name, err)
	}

	// READ ONCE, BEFORE THE BACKEND IS ASKED (#1511): a node may learn its address while a refused
	// restore unwinds, and only what it said before decides what a failure proves.
	learning := ownAddressLearned(r.provider) != nil

	if !found {
		if err := host.BrowserReady(ctx); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}

		if err := ownAddressLearned(r.provider); err != nil {
			out.NothingStarted, out.NotAttempted = true, true

			return err
		}
	} else if learning && (inst == nil || !inst.Running) {
		// A FORK THERE AND NOT RUNNING IS ENDED AND RESTORED AFRESH BY THE BACKEND, which its egress
		// would refuse: could-not-tell, and asked again. THE ERROR OF THE READ ALREADY MADE, never a
		// second read, which a node that learned meanwhile would answer nil, a start answered as done.
		return egress.ErrOwnAddressUnlearned
	}

	if r.power != nil {
		r.power.RestoreBeforeLaunch(ctx, cmd.Compute)
	}

	running := found && inst != nil && inst.Running

	// NOTED BEFORE THE BACKEND IS ASKED, whatever becomes of the launch: one that fails may have
	// loaded the image.
	if took.lastStarted, took.keptSince, err = r.imageStarts.note(cmd.Golden.Disk, cmd.Compute, running,
		time.Now); err != nil {
		r.log.Warn("could not keep when a browser image last started", "session", cmd.Browser.Session, "error", err)
	}

	began := time.Now()
	took.ready = began.Sub(checked)

	launched, err := host.LaunchBrowser(ctx, spec, cmd.Snapshot, providerSnapshotEvidence(*cmd.Golden))
	restored := time.Now()
	took.launch = restored.Sub(began)
	took.resumed = launched != nil && launched.Reused

	// A GUEST FOUND RUNNING MAY BE ENDED AND ITS IMAGE LOADED AGAIN by its backend, which alone
	// says it did not; one whose launch failed may have been. NOTED AS OF BEFORE THE LAUNCH, as any is.
	if running && !took.resumed {
		var kept error
		if took.lastStarted, took.keptSince, kept = r.imageStarts.note(cmd.Golden.Disk, cmd.Compute, false,
			func() time.Time { return began }); kept != nil {
			r.log.Warn("could not keep when a browser image last started", "session", cmd.Browser.Session, "error", kept)
		}
	}

	if err != nil {
		out.Absent = errors.Is(err, provider.ErrGoldenAbsent)
		// A NODE STILL LEARNING ITS OWN ADDRESS SAYS NOTHING OF IT (#1511): the backend may have
		// ended a session's fork an earlier process left and restored it afresh, which its egress
		// refused, and the start is asked again, its profile kept.
		// AND ONE THAT CAN NO LONGER VOUCH FOR IT (#1509): its answer goes stale with the clock, so a start
		// begun fresh can be refused for it, and a refusal for it says so whatever is read after, since
		// a probe can answer between the two.
		learning = learning || errors.Is(err, egress.ErrOwnAddressUnlearned) || ownAddressLearned(r.provider) != nil
		out.NothingStarted = !learning && r.nothingStarted(ctx, name)

		// A STRICT SESSION REFUSED FOR ITS EGRESS SAYS WHY (#1565), only beside nothing started.
		if refusal, ok := errors.AsType[*provider.EgressRefusal](err); ok && out.NothingStarted {
			out.EgressRefused = refusal.Reason
		}

		// A START THAT PROVED NOTHING STARTED IS ENDED, and no destroy follows it: its
		// profile goes now, never left on the node.
		if out.NothingStarted {
			r.forgetProfiles(cmd.Compute)
		}

		return fmt.Errorf("start browser session %s: %w", cmd.Browser.Session, err)
	}

	if launched != nil {
		took.backend = launched.LaunchSteps
	}

	asked, err := askedOf(cmd.Browser, id)
	if err != nil {
		return err
	}

	// A START THIS PROCESS ANSWERED IS ANSWERED AGAIN, its own timings and all, while the
	// engine runs that launch.
	if known, ok := r.browsers.get(cmd.Compute); ok {
		if again, err := r.answeredAgain(ctx, host, name, cmd.Browser.Session, asked, known); err != nil || again {
			if err == nil {
				answer := r.passkeysAnswered(ctx, host, name, cmd, known, spec.Egress.Hosts() != nil)
				out.Browser = &answer
			}

			return err
		}
	}

	// A START ASKED AGAIN AFTER THIS PROCESS ANSWERED IT, whose engine no longer runs it,
	// needs its profile again, which the plane pushes before it asks again.
	if cmd.Browser.Profile != nil && pack == nil {
		out.ProfileAbsent = true

		return errProfileAbsent
	}

	// CHROME HELD TO THE LIST ITS NETWORK HOLDS IT TO (#1031), the same hosts compiled: nil for a
	// session with none.
	started, recorded, err := r.startEngine(ctx, host, cmd.Compute, name, cmd.Browser.Session, id, cmd.Browser.Learn,
		spec.Egress.Hosts(), cmd.Browser.RecordHosts, pack, profileSize(cmd.Browser.Profile), took)
	if err != nil {
		// AN ENGINE THAT WILL NEVER START IS ENDED WITH ITS FORK, which holds nothing of
		// anyone's: the session fails rather than being asked again for ever. Anything
		// else is could-not-tell, and the launch is asked again, finding its fork.
		if engineWillNeverStart(err) {
			r.endBrowserFork(ctx, name, out)

			// ITS PROFILE GOES WITH IT once nothing started is proved, since no destroy follows
			// that proof.
			if out.NothingStarted {
				r.forgetProfiles(cmd.Compute)
			}
		}

		return fmt.Errorf("start the browser of session %s: %w", cmd.Browser.Session, err)
	}

	identity, err := json.Marshal(started.Identity)
	if err != nil {
		return fmt.Errorf("encode the browser session's identity: %w", err)
	}

	answer := nodeapi.BrowserStarted{
		Launch: started.Launch, Product: started.Product, Identity: string(identity),
		RestoreMillis: restored.Sub(began).Milliseconds(), StartMillis: time.Since(restored).Milliseconds(),
	}

	if cmd.Browser.RecordHosts && !recorded {
		answer.HostsUnrecorded = nodeapi.HostsUnrecordedEngineTooOld
	}

	made := browserStart{asked: asked, launch: started.Launch, answer: answer}
	r.browsers.put(cmd.Compute, made)

	asking := time.Now()
	answer = r.passkeysAnswered(ctx, host, name, cmd, made, spec.Egress.Hosts() != nil)
	took.passkeys = time.Since(asking)
	out.Browser = &answer

	r.logStart(ctx, host, name, cmd.Browser.Session, cmd.Snapshot, started.Launch, took)
	r.logLaunchMode(ctx, host, name, cmd.Browser.Session)

	// THE PROFILE IS THE ENGINE'S NOW: its spool is removed, and a start asked again is
	// answered by the launch it made.
	if cmd.Browser.Profile != nil {
		if path, err := r.profilePath(cmd.Compute, cmd.Browser.Session, profileLoaded); err == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				r.log.Warn("could not remove a restored browser profile", "compute", cmd.Compute, "error", err)
			}
		}
	}

	return nil
}

// profileSize is the size of the profile a start restores, zero for none.
func profileSize(p *nodeapi.BrowserProfile) int64 {
	if p == nil {
		return 0
	}

	return p.Size
}

// answeredAgain says whether the start known is still the one the engine runs, so its answer
// is the launch's answer: a different start asked of it is refused, ending nothing.
func (r *Runner) answeredAgain(ctx context.Context, host provider.BrowserHost, name, session, asked string,
	known browserStart,
) (bool, error) {
	report, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return false, fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	if report.State != guestbrowser.StateRunning || report.Launch != known.launch {
		return false, nil
	}

	if known.asked != asked {
		return false, errors.New("the session's browser runs a start that is not this one")
	}

	return true, nil
}

// engineWillNeverStart says a start's refusal is one no asking again changes: an image
// whose engine cannot learn or carries no Chrome it may run, an identity the guest cannot
// apply, or a fork the engine does not find unique.
func engineWillNeverStart(err error) bool {
	for _, never := range []error{guestbrowser.ErrEngineTooOld, guestbrowser.ErrChromeAbsent,
		guestbrowser.ErrIdentityInvalid, guestbrowser.ErrIdentityMismatch, guestbrowser.ErrNotUnique,
		guestbrowser.ErrHostsRefused, guestbrowser.ErrHostsInvalid} {
		if errors.Is(err, never) {
			return true
		}
	}

	return false
}

// endBrowserFork destroys a session's fork whose engine will never start, and says nothing
// started only once Find positively finds no instance: a destroy that could not be proved
// leaves the start to be asked again, and the plane's destroy to end it.
func (r *Runner) endBrowserFork(ctx context.Context, name string, out *nodeapi.WorkspaceResult) {
	ctx = context.WithoutCancel(ctx)

	inst, found, err := r.provider.Find(ctx, name)
	if err == nil && found {
		_, err = r.provider.Destroy(ctx, inst.ID)
	}

	if err != nil {
		r.log.Warn("a browser session's fork whose engine will never start could not be ended", "instance", name,
			"error", err)

		return
	}

	out.NothingStarted = r.nothingStarted(ctx, name)
}

// startEngine starts session's engine, over its control port, from id: learning the guest's
// fields when the start says so. The engine's unit starts once the fork is released, so its
// port is asked again until it listens.
//
// A RUNNING LAUNCH THIS PROCESS HOLDS NO ANSWER FOR (a process since replaced) was never
// recorded running, since the plane asks again only for a start it recorded no answer to,
// so no client was given it: it is ended before another starts, which a session's fresh
// profile loses nothing by. One this process answered is answered again before this
// (answeredAgain), never ended.
func (r *Runner) startEngine(ctx context.Context, host provider.BrowserHost, compute, name, session string,
	id guestbrowser.Identity, learn bool, hosts []string, record bool, pack *os.File, size int64, took *startTimes,
) (guestbrowser.Started, bool, error) {
	started, err := r.startEngineOnce(ctx, host, compute, name, session, id, learn, hosts, record, pack, size, took)

	// AN ENGINE TOO OLD TO RECORD (#1587) is started again without: a recording never fails a
	// session, and the start's answer says it records nothing.
	if record && errors.Is(err, guestbrowser.ErrEngineTooOld) {
		started, err = r.startEngineOnce(ctx, host, compute, name, session, id, learn, hosts, false, pack, size, took)

		return started, false, err
	}

	return started, record && err == nil, err
}

// startEngineOnce is one start of session's engine, recording its hostnames with record.
func (r *Runner) startEngineOnce(ctx context.Context, host provider.BrowserHost, compute, name, session string,
	id guestbrowser.Identity, learn bool, hosts []string, record bool, pack *os.File, size int64, took *startTimes,
) (guestbrowser.Started, error) {
	asking := time.Now()

	report, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Report, error) {
		return guestbrowser.Status(ctx, conn)
	})
	if err != nil {
		return guestbrowser.Started{}, fmt.Errorf("ask the browser engine what it runs: %w", err)
	}

	took.listening += time.Since(asking)

	switch report.State {
	case guestbrowser.StateIdle:
	case guestbrowser.StateRunning, guestbrowser.StateExited, guestbrowser.StateUnsaved:
		if known, ok := r.browsers.get(compute); ok && known.launch == report.Launch &&
			report.State == guestbrowser.StateRunning {
			return guestbrowser.Started{}, errors.New("the session's browser runs a start that is not this one")
		}

		if err := r.endLaunch(ctx, host, name, session, report.Launch); err != nil {
			return guestbrowser.Started{}, err
		}
	default:
		return guestbrowser.Started{}, errEngineBusy
	}

	r.browsers.forget(compute)

	starting := time.Now()
	defer func() { took.engine += time.Since(starting) }()

	// A PROFILE IS RESTORED FROM ITS VERIFIED SPOOL, read from its start each time the
	// engine is asked; none is a fresh one.
	return engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.Started, error) {
		if pack == nil {
			return guestbrowser.StartHeld(ctx, conn, id, learn, hosts, record, nil, 0)
		}

		return guestbrowser.StartHeld(ctx, conn, id, learn, hosts, record, io.NewSectionReader(pack, 0, size), size)
	})
}

// launchModeBound bounds the node's question of how a session's engine ends its launches.
const launchModeBound = 5 * time.Second

// logLaunchMode logs how session's engine ends its launches (#2156): in leaves of their own or by
// its sweep, the engine's word, which nothing decides from; an engine older than the question says
// not, and a session is never failed for it.
func (r *Runner) logLaunchMode(ctx context.Context, host provider.BrowserHost, name, session string) {
	ctx, cancel := context.WithTimeout(ctx, launchModeBound)
	defer cancel()

	mode, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.LaunchMode, error) {
		return guestbrowser.LaunchesOn(ctx, conn)
	})

	switch {
	case errors.Is(err, guestbrowser.ErrEngineTooOld):
		r.log.Info("a browser session's engine does not say how it ends its launches", "session", session)
	case err != nil:
		r.log.Info("could not tell how a browser session's engine ends its launches", "session", session,
			"error", err)
	default:
		r.log.Info("a browser session's engine ends its launches", "session", session, "by", string(mode))
	}
}

// passkeysAnswered is start's answer with what cmd asks of its passkeys (#2452): asked of its engine
// once a round of its golden's, before the plane records the start and so while nobody reaches the
// session, and kept with the start; nothing where cmd does not ask, since its plane may not read it.
func (r *Runner) passkeysAnswered(ctx context.Context, host provider.BrowserHost, name string,
	cmd nodeapi.WorkspaceCommand, start browserStart, listed bool,
) nodeapi.BrowserStarted {
	if !cmd.Browser.Passkeys {
		start.answer.Passkeys = ""

		return start.answer
	}

	// AN ANSWER FROM BEFORE AN OPERATOR'S RECHECK IS NOT THE RECHECK'S: the plane would record it as one.
	if !start.passkeysAsked || start.passkeysRound != cmd.Browser.PasskeysRound {
		start.answer.Passkeys = r.passkeysOf(ctx, host, name, cmd.Browser.Session, start.launch, listed)
		start.passkeysAsked, start.passkeysRound = true, cmd.Browser.PasskeysRound
		r.browsers.put(cmd.Compute, start)
	}

	return start.answer
}

// passkeysOf asks session's engine whether launch's Chrome refuses passkeys (#2452), empty for
// could-not-tell, which never fails the session. The engine bounds the question; it is not left
// sooner, since its page would stay open in the session's browser.
//
// A LISTED LAUNCH'S REFUSAL OF THE QUESTION SAYS NOTHING OF ITS GOLDEN: its engine may answer a
// launch with no list, whose policy does not block the check's page.
func (r *Runner) passkeysOf(ctx context.Context, host provider.BrowserHost, name, session, launch string,
	listed bool,
) string {
	ask := func() (guestbrowser.PasskeyAnswer, error) {
		return engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.PasskeyAnswer, error) {
			return guestbrowser.PasskeysOn(ctx, conn, launch, listed)
		})
	}

	answer, err := ask()

	// SAID TWICE, APART, BEFORE IT IS BELIEVED: the engine judges by how soon Chrome answers, a stalled
	// guest is slow too, and the golden keeps this answer for good. The second answer is the one
	// taken, whatever it is.
	if err == nil && answer == guestbrowser.PasskeysNotRefused {
		pause := time.NewTimer(passkeysPause)
		defer pause.Stop()

		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-pause.C:
			answer, err = ask()
		}

		if err != nil || answer != guestbrowser.PasskeysNotRefused {
			r.log.Warn("a browser session's engine said once that its Chrome does not refuse passkeys, and not when "+
				"asked again", "session", session)
		}
	}

	switch {
	case errors.Is(err, guestbrowser.ErrEngineTooOld) && !listed:
		r.log.Warn("a browser session's engine is too old to say whether its Chrome refuses passkeys", "session",
			session)

		return nodeapi.BrowserPasskeysEngineTooOld
	case err != nil:
		r.log.Warn("could not tell whether a browser session's Chrome refuses passkeys", "session", session,
			"error", err)

		return ""
	case answer == guestbrowser.PasskeysRefused:
		return nodeapi.BrowserPasskeysRefused
	default:
		r.log.Warn("a browser session's Chrome does not refuse passkeys", "session", session)

		return nodeapi.BrowserPasskeysNotRefused
	}
}

// endLaunch stops a launch an earlier start left, keeping nothing of it.
func (r *Runner) endLaunch(ctx context.Context, host provider.BrowserHost, name, session, launch string) error {
	if _, err := engineCall(ctx, host, name, session, func(conn net.Conn) (int64, error) {
		return guestbrowser.Stop(ctx, conn, launch, false, nil)
	}); err != nil && !errors.Is(err, guestbrowser.ErrNotRunning) {
		return fmt.Errorf("end the browser an earlier start left: %w", err)
	}

	return nil
}

// engineCall runs one request on a connection of its own to the session's engine's
// control port, through the backend's browser dial (which reaches only a session proved
// unique and released), asking again while nothing listens there, within engineWait. A
// connection that cannot carry the engine's deadlines is refused.
func engineCall[T any](ctx context.Context, host provider.BrowserHost, name, session string,
	call func(net.Conn) (T, error),
) (T, error) {
	var zero T

	wait, cancel := context.WithTimeout(ctx, engineWait)
	defer cancel()

	for {
		stream, err := host.DialBrowser(wait, name, session, guestbrowser.ControlPort)
		if err == nil {
			return callOn(stream, call)
		}

		if !errors.Is(err, provider.ErrNoGuestListener) {
			return zero, fmt.Errorf("reach the browser engine: %w", err)
		}

		retry := time.NewTimer(engineRetry)

		select {
		case <-wait.Done():
			retry.Stop()

			return zero, fmt.Errorf("the browser engine did not listen within %s: %w", engineWait, err)
		case <-retry.C:
		}
	}
}

// callOn runs call on stream, which it closes.
func callOn[T any](stream io.ReadWriteCloser, call func(net.Conn) (T, error)) (T, error) {
	defer stream.Close()

	conn, ok := stream.(net.Conn)
	if !ok {
		var zero T

		return zero, errors.New("the guest's connection cannot carry the engine's deadlines")
	}

	return call(conn)
}
