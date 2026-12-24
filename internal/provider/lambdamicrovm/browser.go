package lambdamicrovm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/egressprobe"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/microvmimage"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay/mux"
)

// BrowserReady says whether a session can start here: the gateway answers its identity, which a
// session's grant pins.
func (p *Provider) BrowserReady(ctx context.Context) error {
	if _, err := p.cfg.Gateway.Identity(ctx); err != nil {
		return fmt.Errorf("%w: the gateway does not answer: %w", provider.ErrWorkspaceNotReady, err)
	}

	// THE CONNECTOR, PROVED HERE TOO, so a refused one is said before a session asks for it; each
	// session's run proves it again.
	if _, err := p.proveConnector(ctx); err != nil {
		return fmt.Errorf("%w: %w", provider.ErrWorkspaceNotReady, err)
	}

	return nil
}

// LaunchBrowser starts spec's session in a MicroVM of snapshot, an image's ARN and version, or
// finishes the one an earlier launch began. A run is recorded before it is sent and asked again
// with its token while its answer is not had; a run that ended is followed by one of a new
// token. Once the MicroVM runs, its bridge's welcome proves its fork (the agent starts the bridge
// only after /run proved it), the session's grant is handed to its forwarder, and only then is
// it registered at the gateway, which a launch that fails after forgets.
func (p *Provider) LaunchBrowser(
	ctx context.Context, spec provider.Spec, snapshot string, want provider.SnapshotEvidence,
) (*provider.Instance, error) {
	if err := provider.CheckBrowser(spec); err != nil {
		return nil, fmt.Errorf("lambdamicrovm: %w", err)
	}

	// THE IMAGE AND ITS VERSION ARE THE GOLDEN'S EVIDENCE, its disk as its capture recorded it: the
	// snapshot is the plane's own name for the golden, never an image's.
	if snapshot == "" {
		return nil, errors.New("lambdamicrovm: a launch names no golden")
	}

	image, version, err := snapshotOf(want.Disk)
	if err != nil {
		return nil, err
	}

	if want.Fingerprint != Fingerprint {
		return nil, fmt.Errorf("lambdamicrovm: a golden of fingerprint %q is no image this backend runs", want.Fingerprint)
	}

	unlock := p.lock(spec.Name)
	defer unlock()

	if _, built, err := p.bs.get(spec.Name); err != nil || built {
		return nil, errors.Join(err, fmt.Errorf("lambdamicrovm: %s names a golden build, never a session", spec.Name))
	}

	// ITS EGRESS MEASURED BY THE GATEWAY IT LEAVES THROUGH (#1565), before a new run is sent; a
	// launch asked again, of a run already recorded, presents it again, which the edge refuses once
	// it recorded one, and the gateway's address is the same either way.
	steps := provider.NewStepTimer()

	if err := p.probeEgress(ctx, spec); err != nil {
		return nil, err
	}

	steps.Mark("egress_probe")

	r, reused, err := p.runFor(ctx, spec, image, version, steps)
	if err != nil {
		return nil, err
	}

	vm, err := p.await(ctx, r.ID, startWait, func(s awsmicrovm.State) bool {
		return s == awsmicrovm.StateRunning || s == awsmicrovm.StateTerminating || s == awsmicrovm.StateTerminated
	})
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: start %s: %w", spec.Name, err)
	}

	if vm.State != awsmicrovm.StateRunning || vm.Endpoint == "" {
		return nil, fmt.Errorf("lambdamicrovm: %s's MicroVM ended before it ran (%s)", spec.Name, vm.State)
	}

	steps.Mark("running")

	if err := p.finish(ctx, r, vm, steps); err != nil {
		return nil, err
	}

	return &provider.Instance{
		ID: spec.Name, Name: spec.Name, Running: true, LaunchSteps: steps.Steps(), Reused: reused,
	}, nil
}

// probeEgress measures spec's session's egress as it starts (#1565, ADR-062): its gateway, which every
// one of its connections leaves through, presents the session's probe at its edge from the gateway's
// own unit, so nothing of the guest's speaks. BOUNDED, AND NEVER THE LAUNCH'S ERROR: a probe that
// fails, is slow or is refused is logged and leaves the session's address unknown, but for a strict
// context's session (#1565), whose launch it refuses before its MicroVM runs (provider.EgressRefusal).
func (p *Provider) probeEgress(ctx context.Context, spec provider.Spec) error {
	if spec.Browser == nil {
		return nil
	}

	if spec.Browser.EgressProbe == nil {
		if spec.Browser.StrictEgress {
			return &provider.EgressRefusal{Reason: provider.EgressUnmeasured}
		}

		return nil
	}

	if spec.Browser.EgressProbe.Probe == nil {
		p.cfg.Log.Warn("a browser session starts with its egress address unknown: its start's probe holds no probe",
			"session", spec.Browser.SessionID)

		if !spec.Browser.StrictEgress {
			return nil
		}

		return &provider.EgressRefusal{Reason: provider.EgressUnmeasured}
	}

	pctx, cancel := context.WithTimeout(ctx, provider.EgressProbeWithin)
	defer cancel()

	began := time.Now()

	err := p.cfg.Gateway.Probe(pctx, spec.Browser.EgressProbe.URL, spec.Browser.EgressProbe.Probe)

	took := time.Since(began).Round(time.Millisecond)

	switch {
	case err == nil:
		p.cfg.Log.Info("a browser session's egress was measured", "session", spec.Browser.SessionID, "took", took)
	case errors.Is(err, egressprobe.ErrRefused):
		p.cfg.Log.Warn("a browser session's egress probe was refused: its address is recorded already, its probe "+
			"is unknown, or the edge saw an address no session leaves from", "session", spec.Browser.SessionID,
			"took", took)
	case ctx.Err() != nil:
		p.cfg.Log.Warn("a browser session's launch ended before its egress probe was answered", "session",
			spec.Browser.SessionID, "took", took)
	case boundPassed(pctx):
		p.cfg.Log.Warn("a browser session starts with its egress address unknown: its gateway did not answer its "+
			"probe within its bound, though the edge may yet record it", "session", spec.Browser.SessionID, "took", took)
	case errors.Is(err, egressprobe.ErrMismatch):
		p.cfg.Log.Warn("a strict browser session was seen from an address that is not its context's pin",
			"session", spec.Browser.SessionID, "took", took)
	default:
		p.cfg.Log.Warn("a browser session starts with its egress address unknown: its gateway could not present "+
			"its probe", "session", spec.Browser.SessionID, "took", took, "kind", egressprobe.Kind(err), "error", err)
	}

	if !spec.Browser.StrictEgress {
		return nil
	}

	return provider.StrictRefusal(ctx, err)
}

// boundPassed is whether ctx's deadline has passed, by the clock: a read woken at a connection's
// deadline can return before the context itself says so.
func boundPassed(ctx context.Context) bool {
	d, ok := ctx.Deadline()

	return ok && !time.Now().Before(d)
}

// runFor is spec's run, recorded: the one its record names while its MicroVM has not ended, or
// a new one of a new token, recorded before it is sent; and whether it is one whose MicroVM an
// earlier launch had already learned.
func (p *Provider) runFor(ctx context.Context, spec provider.Spec, image, version string, steps *provider.StepTimer,
) (*record, bool, error) {
	r, found, err := p.rs.get(spec.Name)
	if err != nil {
		return nil, false, err
	}

	if found && r.Session != spec.Browser.SessionID {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's record is another session's", spec.Name)
	}

	// A RUN BEING RELEASED IS SETTLED BELOW, never proved again first; one refused at its replay
	// is released there, and a new run proved afresh follows it.
	replayed := found && r.ID == "" && !r.Releasing
	if replayed {
		released, err := p.replay(ctx, r)
		if err != nil {
			return nil, false, err
		}

		steps.Mark("replay")

		found = !released
	}

	if found {
		// A RUN WHOSE RELEASE WAS ASKED IS FINISHED BEING RELEASED, never handed back.
		ended := r.Ended || r.Releasing

		if !ended {
			vm, err := p.cfg.Lambda.Get(ctx, r.ID)
			if err != nil {
				return nil, false, fmt.Errorf("lambdamicrovm: read %s's MicroVM: %w", spec.Name, err)
			}

			ended = vm.State == awsmicrovm.StateTerminating || vm.State == awsmicrovm.StateTerminated
		}

		switch {
		case ended:
			// ITS TOKEN IS SPENT: the run ended, so it is settled and followed by one of a new token.
			if err := p.settle(ctx, r); err != nil {
				return nil, false, fmt.Errorf("lambdamicrovm: settle %s's ended run: %w", spec.Name, err)
			}

			steps.Mark("settle")
		case r.Image != image || r.ImageVersion != version:
			return nil, false, fmt.Errorf("lambdamicrovm: %s runs %s@%s, not the %s@%s asked", spec.Name, r.Image,
				r.ImageVersion, image, version)
		default:
			return r, !replayed, nil
		}
	}

	// THE CONNECTOR PROVED FOR THIS RUN, its version named, before the run is recorded: a record is
	// asked again as it is, so what it names is decided here once.
	egress, err := p.proveConnector(ctx)
	if err != nil {
		return nil, false, err
	}

	steps.Mark("connector")

	r, err = p.newRecord(spec, image, version, egress)
	if err != nil {
		return nil, false, err
	}

	// RECORDED BEFORE IT IS SENT: from here the run may exist, and only its token finds it.
	if err := p.rs.put(r); err != nil {
		return nil, false, err
	}

	if err := p.learnID(ctx, r); err != nil {
		// A RUN REFUSED BEFORE IT WAS SENT never was: its record goes, and nothing started.
		if errors.Is(err, awsmicrovm.ErrInvalidRun) {
			if rerr := p.rs.remove(r.Name); rerr != nil {
				return nil, false, errors.Join(err, rerr)
			}
		}

		return nil, false, err
	}

	steps.Mark("run")

	return r, false, nil
}

// replay asks r's run again, its MicroVM not yet learned, once the connector version it names is
// proved again: its groups and its VPC's DNS are no version's own, and the run may be sent only
// now. A version refused now is a run that may already exist (its first send's answer was lost):
// it is released, never resumed, through settle, which records it releasing before anything else,
// learns its MicroVM by its token and ends it, so a later launch settles it again rather than
// finishing it; once it is settled, replay answers it released, and the launch proves a new run.
// A proof that could not tell sends nothing.
func (p *Provider) replay(ctx context.Context, r *record) (bool, error) {
	var proof error

	if len(r.Egress) != 1 {
		proof = fmt.Errorf("%w: %s's run names %d egress connectors", ErrConnectorRefused, r.Name, len(r.Egress))
	} else {
		proof = p.proveVersion(ctx, r.Egress[0])
	}

	switch {
	case proof == nil:
		return false, p.learnID(ctx, r)
	case !errors.Is(proof, ErrConnectorRefused):
		return false, proof
	}

	if err := p.settle(ctx, r); err != nil {
		return false, errors.Join(proof,
			fmt.Errorf("lambdamicrovm: release %s's run on a refused connector: %w", r.Name, err))
	}

	return true, nil
}

// finish hands r's session its grant over its bridge, once, and registers it at the gateway,
// once; what was done before is recorded, and not done again. A failure after the registration
// forgets it.
func (p *Provider) finish(ctx context.Context, r *record, vm awsmicrovm.MicroVM, steps *provider.StepTimer) error {
	conn, err := p.conn(ctx, r, vm, microvmbridge.Interactive)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: reach %s's bridge: %w", r.Name, err)
	}

	steps.Mark("bridge")

	if !r.Granted {
		if err := p.grant(ctx, r, conn); err != nil {
			return err
		}

		r.Granted = true
		if err := p.rs.put(r); err != nil {
			return err
		}
	}

	steps.Mark("grant")

	if !r.Registered {
		d, err := digestOf(r)
		if err != nil {
			return err
		}

		if err := p.cfg.Gateway.Register(ctx, d, r.Hosts); err != nil {
			return fmt.Errorf("lambdamicrovm: register %s at the gateway: %w", r.Name, err)
		}

		r.Registered = true
		if err := p.rs.put(r); err != nil {
			if ferr := p.forget(context.WithoutCancel(ctx), r); ferr != nil {
				return errors.Join(err, ferr)
			}

			return err
		}
	}

	steps.Mark("register")

	return nil
}

// grant hands r's forwarder its grant on the agent's egress stream and reads its one-line answer.
func (p *Provider) grant(ctx context.Context, r *record, conn *mux.Session) error {
	identity, err := p.cfg.Gateway.Identity(ctx)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: the gateway's identity: %w", err)
	}

	cred, err := r.credential()
	if err != nil {
		return err
	}

	encoded, err := microvmegress.AppendGrant(nil, microvmegress.Grant{
		Credential: cred, Gateway: p.cfg.GatewayAddress, Identity: identity,
	})
	if err != nil {
		return fmt.Errorf("lambdamicrovm: %s's grant: %w", r.Name, err)
	}

	gctx, cancel := context.WithTimeout(ctx, grantWait)
	defer cancel()

	stream, err := conn.Open(gctx, []byte(microvmbridge.StreamEgress))
	if err != nil {
		return fmt.Errorf("lambdamicrovm: open %s's egress stream: %w", r.Name, err)
	}

	defer func() { _ = stream.Close() }()

	stop := context.AfterFunc(gctx, func() { _ = stream.Close() })
	defer stop()

	if _, err := stream.Write(encoded); err != nil {
		return fmt.Errorf("lambdamicrovm: hand %s its grant: %w", r.Name, err)
	}

	line, err := bufio.NewReader(io.LimitReader(stream, 64)).ReadString('\n')
	if err != nil {
		return fmt.Errorf("lambdamicrovm: %s's agent did not answer its grant: %w", r.Name, err)
	}

	// THE AGENT'S ONE WORD, never quoted: ok, or anything else a refusal.
	if line != "ok\n" {
		return fmt.Errorf("lambdamicrovm: %s's agent refused its grant", r.Name)
	}

	return nil
}

// conn is name's live bridge connection of class, dialled afresh when it has none: a newer
// connection of a class replaces the older at the bridge, so one is held and every stream of
// the class opened on it.
func (p *Provider) conn(ctx context.Context, r *record, vm awsmicrovm.MicroVM, class microvmbridge.Class,
) (*mux.Session, error) {
	// ONE DIAL OF A CLASS AT A TIME: a newer connection replaces the older at the bridge, ending
	// every stream on it, so two dials at once would end each other's.
	unlock := p.dialLock(r.Name, class)
	defer unlock()

	p.mu.Lock()
	held := p.conns[r.Name][class]
	p.mu.Unlock()

	if held != nil {
		select {
		case <-held.Done():
		default:
			return held, nil
		}
	}

	secret, err := r.secret()
	if err != nil {
		return nil, err
	}

	token, err := p.cfg.Lambda.AuthToken(ctx, vm.ID, microvmBridgePort, tokenTTL)
	if err != nil {
		return nil, fmt.Errorf("a token for its bridge: %w", err)
	}

	// BOUNDED BY THE CALLER UNTIL IT IS OPEN, AND ITS OWN AFTER: the connection outlives the call
	// that opened it, so its context is detached, and ended by the caller's end only while it dials.
	live, end := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, end)

	s, err := p.cfg.Dial(live, "wss://"+vm.Endpoint+microvmbridge.Path, token, class, secret)
	if !stop() || err != nil {
		end()

		switch {
		case err == nil:
			_ = s.Close()
			err = ctx.Err()
		case ctx.Err() != nil:
			// THE CALLER'S END, said as its own: the dial's context ended because it did.
			err = fmt.Errorf("%w: %w", ctx.Err(), err)
		}

		return nil, err
	}

	p.mu.Lock()
	if p.conns[r.Name] == nil {
		p.conns[r.Name] = map[microvmbridge.Class]*mux.Session{}
	}

	if old := p.conns[r.Name][class]; old != nil && old != s {
		_ = old.Close()

		if oldEnd := p.ends[old]; oldEnd != nil {
			oldEnd()
		}

		delete(p.ends, old)
	}

	p.conns[r.Name][class] = s
	p.ends[s] = end
	p.mu.Unlock()

	return s, nil
}

// dropConns closes name's bridge connections, and ends their contexts.
func (p *Provider) dropConns(name string) {
	p.mu.Lock()
	held := p.conns[name]
	delete(p.conns, name)

	ends := make([]context.CancelFunc, 0, len(held))
	for _, s := range held {
		ends = append(ends, p.ends[s])
		delete(p.ends, s)
	}
	p.mu.Unlock()

	for _, s := range held {
		_ = s.Close()
	}

	for _, end := range ends {
		if end != nil {
			end()
		}
	}
}

// dialLock holds name's dials of class against each other.
func (p *Provider) dialLock(name string, class microvmbridge.Class) func() {
	key := fmt.Sprintf("%s/%d", name, class)

	p.mu.Lock()
	m, ok := p.dialing[key]
	if !ok {
		m = &sync.Mutex{}
		p.dialing[key] = m
	}
	p.mu.Unlock()

	m.Lock()

	return m.Unlock
}

// microvmBridgePort is the port the image's agent serves its bridge on.
const microvmBridgePort = microvmimage.BridgePort

// portHeader names the endpoint's port a request is for (measured 2026-12-05).
const portHeader = "X-Aws-Proxy-Port"

// streams names each engine port's stream on the bridge.
var streams = map[int]microvmbridge.Stream{
	guestbrowser.ControlPort: microvmbridge.StreamControl,
	guestbrowser.CDPPort:     microvmbridge.StreamCDP,
	guestbrowser.ViewPort:    microvmbridge.StreamView,
	guestbrowser.InputPort:   microvmbridge.StreamInput,
}

// DialBrowser opens a stream to session's engine port in instance's MicroVM, on the bridge
// connection of its class: a session's record names it, and nothing else is reached.
func (p *Provider) DialBrowser(ctx context.Context, instance, session string, port int) (io.ReadWriteCloser, error) {
	s, ok := streams[port]
	if !ok {
		return nil, fmt.Errorf("lambdamicrovm: %d is no port of a browser's engine", port)
	}

	stream, err := p.open(ctx, instance, session, s)
	if err != nil {
		return nil, err
	}

	// A NET.CONN WITH DEADLINES, which the node's engine calls refuse to run without.
	return newStreamConn(stream), nil
}

// GuestLog reads the last of the agent's and its engine's output in instance's MicroVM, at most
// microvmbridge.MaxLog bytes: what its run writes nowhere else a node can read. It is the guest's
// word, never logged or quoted by the node, and is answered only to a reader that asked.
func (p *Provider) GuestLog(ctx context.Context, instance, session string) ([]byte, error) {
	stream, err := p.open(ctx, instance, session, microvmbridge.StreamLog)
	if err != nil {
		return nil, err
	}

	conn := newStreamConn(stream)
	defer func() { _ = conn.Close() }()

	// ctx ENDS THE READ, whether or not it has a deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return nil, fmt.Errorf("lambdamicrovm: %s's log: %w", instance, err)
		}
	}

	got, err := io.ReadAll(io.LimitReader(conn, microvmbridge.MaxLog+1))

	switch {
	case err != nil:
		return nil, fmt.Errorf("lambdamicrovm: read %s's log: %w", instance, err)
	case len(got) > microvmbridge.MaxLog:
		return nil, fmt.Errorf("lambdamicrovm: %s's log is longer than %d bytes", instance, microvmbridge.MaxLog)
	}

	return got, nil
}

// open opens stream s to session's MicroVM, on the bridge connection of its class: a session's
// record names it, and nothing else is reached.
func (p *Provider) open(ctx context.Context, instance, session string, s microvmbridge.Stream) (*mux.Stream, error) {
	r, found, err := p.rs.get(instance)
	if err != nil {
		return nil, err
	}

	if !found || r.Session != session || r.ID == "" || !r.Registered {
		return nil, fmt.Errorf("lambdamicrovm: %s runs no session %s that started", instance, session)
	}

	vm, err := p.cfg.Lambda.Get(ctx, r.ID)
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: read %s's MicroVM: %w", instance, err)
	}

	if vm.State != awsmicrovm.StateRunning || vm.Endpoint == "" {
		return nil, fmt.Errorf("lambdamicrovm: %s's MicroVM is %s", instance, vm.State)
	}

	class := microvmbridge.Interactive
	if microvmbridge.Bulk.Carries(s) {
		class = microvmbridge.Bulk
	}

	conn, err := p.conn(ctx, r, vm, class)
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: reach %s's bridge: %w", instance, err)
	}

	stream, err := conn.Open(ctx, []byte(s))
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: open %s's %s stream: %w", instance, s, err)
	}

	return stream, nil
}

// Keep holds the gateway to every session the node registered, until ctx ends: the gateway keeps
// its registrations in memory, so after its restart (an upgrade's, among them) each is registered
// again from its record. It has the gateway forget only what this process released (ADR-057): a
// releasing session's registration, and one that landed after its destroy's forget; a record it
// cannot read registers nothing and is said.
func (p *Provider) Keep(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()

	said := ""

	for {
		// SAID ON A CHANGE, never every tick: a gateway down for an hour is one warning, and its
		// return one line.
		err := p.keepOnce(ctx)

		switch {
		case ctx.Err() != nil:
		case err != nil && err.Error() != said:
			p.cfg.Log.Warn("the browser gateway could not be held to this node's sessions", "error", err)
			said = err.Error()
		case err == nil && said != "":
			p.cfg.Log.Info("the browser gateway is held to this node's sessions again")
			said = ""
		}

		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// releasedFor is how long the keeper holds a released session's digest, within which a registration
// a cancelled launch sent before its destroy's forget has landed long since.
const releasedFor = time.Hour

// keepOnce registers again every recorded, registered session the gateway does not hold, and has it
// forget every session it holds that this process released (Provider.released): never one merely
// absent from the records, which a lost directory or a restart could make of a live session. Each
// recorded one is read again under its name's lock, taken only if free, and registered there, so a
// destroy, which forgets under the same lock before it removes the record, is never followed by a
// registration of what it forgot.
func (p *Provider) keepOnce(ctx context.Context) error {
	held, err := p.cfg.Gateway.Registered(ctx)
	if err != nil {
		return fmt.Errorf("ask the gateway what it holds: %w", err)
	}

	holds := map[[32]byte]bool{}
	for _, d := range held {
		holds[d] = true
	}

	var errs []error

	// RELEASED, AND HELD AGAIN: a registration that landed after this process's forget.
	p.mu.Lock()
	var again [][32]byte

	for d, at := range p.released {
		switch {
		case holds[d]:
			again = append(again, d)
		case p.cfg.Now().Sub(at) > releasedFor:
			delete(p.released, d)
		}
	}
	p.mu.Unlock()

	for _, d := range again {
		// ASKED ONCE THIS PASS, whatever its answer: a releasing record naming it asks nothing more, and
		// a forget that failed is asked again at the next pass.
		delete(holds, d)

		if err := p.cfg.Gateway.Forget(ctx, d); err != nil {
			errs = append(errs, fmt.Errorf("forget a released session held again: %w", err))

			continue
		}

		p.cfg.Log.Info("had the gateway forget a released session it held again")
	}

	names, err := p.rs.names()
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	for _, name := range names {
		if err := p.keepName(ctx, name, holds); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// keepName registers name's session again, under its lock, if its record still says it was
// registered and has not ended, and the gateway did not hold it.
func (p *Provider) keepName(ctx context.Context, name string, holds map[[32]byte]bool) error {
	// A NAME A LAUNCH OR A DESTROY HOLDS IS LEFT TO THE NEXT PASS: a launch registers its own, a
	// destroy forgets it, and neither keeps the keeper from every other session meanwhile.
	unlock, ok := p.tryLock(name)
	if !ok {
		return nil
	}

	defer unlock()

	r, found, err := p.rs.get(name)
	if err != nil {
		return err
	}

	if !found {
		return nil
	}

	d, err := digestOf(r)
	if err != nil {
		return err
	}

	// RELEASING, ITS REGISTRATION IS ONE TO FORGET: a cancelled registration that landed after its
	// destroy's forget, its MicroVM not yet proved ended, would let it reach out again.
	if r.Releasing {
		if holds[d] {
			if err := p.cfg.Gateway.Forget(ctx, d); err != nil {
				return fmt.Errorf("forget releasing %s: %w", name, err)
			}
		}

		return nil
	}

	if !r.Registered || r.Ended || holds[d] {
		return nil
	}

	if err := p.cfg.Gateway.Register(ctx, d, r.Hosts); err != nil {
		return fmt.Errorf("register %s again: %w", name, err)
	}

	return nil
}

// BridgeDialer is microvmbridge.Dial through client, the token in the endpoint's header and the
// bridge's port named.
func BridgeDialer(client *http.Client) Dialer {
	return func(ctx context.Context, url string, token awsmicrovm.Token, class microvmbridge.Class,
		secret [microvmbridge.SecretSize]byte,
	) (*mux.Session, error) {
		h := http.Header{}
		h.Set(token.Header(), token.Reveal())
		h.Set(portHeader, fmt.Sprint(microvmBridgePort))

		return microvmbridge.Dial(ctx, url, h, client, class, secret, microvmbridge.Options{})
	}
}

// keepEvery is how often the gateway is held to the node's sessions: a gateway that restarted
// carries no session for at most this long.
const keepEvery = 10 * time.Second

// KeepEvery is keepEvery, for the node's assembly.
func KeepEvery() time.Duration { return keepEvery }
