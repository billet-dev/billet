package lambdamicrovm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/billet-dev/billet/internal/awsmicrovm"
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

	return nil
}

// LaunchBrowser starts spec's session in a MicroVM of snapshot, an image's ARN and version, or
// finishes the one an earlier launch began. A run is recorded before it is sent and asked again
// with its token while its answer is not had; a run that ended is followed by one of a new
// token. Once the MicroVM runs, its bridge's welcome proves its fork (the agent starts the bridge
// only after /run proved it), the session's grant is handed to its forwarder, and only then is
// it registered at the gateway, which a launch that fails after forgets.
func (p *Provider) LaunchBrowser(
	ctx context.Context, spec provider.Spec, snapshot string, _ provider.SnapshotEvidence,
) (*provider.Instance, error) {
	if err := provider.CheckBrowser(spec); err != nil {
		return nil, fmt.Errorf("lambdamicrovm: %w", err)
	}

	image, version, err := snapshotOf(snapshot)
	if err != nil {
		return nil, err
	}

	unlock := p.lock(spec.Name)
	defer unlock()

	r, err := p.runFor(ctx, spec, image, version)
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

	if err := p.finish(ctx, r, vm); err != nil {
		return nil, err
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

// runFor is spec's run, recorded: the one its record names while its MicroVM has not ended, or
// a new one of a new token, recorded before it is sent.
func (p *Provider) runFor(ctx context.Context, spec provider.Spec, image, version string) (*record, error) {
	r, found, err := p.rs.get(spec.Name)
	if err != nil {
		return nil, err
	}

	if found && r.Session != spec.Browser.SessionID {
		return nil, fmt.Errorf("lambdamicrovm: %s's record is another session's", spec.Name)
	}

	if found && r.ID == "" {
		if err := p.learnID(ctx, r); err != nil {
			return nil, err
		}
	}

	if found {
		vm, err := p.cfg.Lambda.Get(ctx, r.ID)
		if err != nil {
			return nil, fmt.Errorf("lambdamicrovm: read %s's MicroVM: %w", spec.Name, err)
		}

		switch {
		case vm.State == awsmicrovm.StateTerminating || vm.State == awsmicrovm.StateTerminated:
			// ITS TOKEN IS SPENT: the run ended, so it is settled, forgotten at the gateway,
			// and followed by one of a new token.
			p.dropConns(spec.Name)

			if err := p.forget(ctx, r); err != nil {
				return nil, err
			}

			if err := p.terminate(ctx, r.ID); err != nil {
				return nil, fmt.Errorf("lambdamicrovm: settle %s's ended run: %w", spec.Name, err)
			}

			if err := p.rs.remove(spec.Name); err != nil {
				return nil, err
			}
		case r.Image != image || r.ImageVersion != version:
			return nil, fmt.Errorf("lambdamicrovm: %s runs %s@%s, not the %s@%s asked", spec.Name, r.Image,
				r.ImageVersion, image, version)
		default:
			return r, nil
		}
	}

	r, err = p.newRecord(spec, image, version)
	if err != nil {
		return nil, err
	}

	// RECORDED BEFORE IT IS SENT: from here the run may exist, and only its token finds it.
	if err := p.rs.put(r); err != nil {
		return nil, err
	}

	if err := p.learnID(ctx, r); err != nil {
		return nil, err
	}

	return r, nil
}

// finish hands r's session its grant over its bridge, once, and registers it at the gateway,
// once; what was done before is recorded, and not done again. A failure after the registration
// forgets it.
func (p *Provider) finish(ctx context.Context, r *record, vm awsmicrovm.MicroVM) error {
	conn, err := p.conn(ctx, r, vm, microvmbridge.Interactive)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: reach %s's bridge: %w", r.Name, err)
	}

	if !r.Granted {
		if err := p.grant(ctx, r, conn); err != nil {
			return err
		}

		r.Granted = true
		if err := p.rs.put(r); err != nil {
			return err
		}
	}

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

	s, err := p.cfg.Dial(context.WithoutCancel(ctx), "wss://"+vm.Endpoint+microvmbridge.Path, token, class, secret)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	if p.conns[r.Name] == nil {
		p.conns[r.Name] = map[microvmbridge.Class]*mux.Session{}
	}

	if old := p.conns[r.Name][class]; old != nil && old != s {
		_ = old.Close()
	}

	p.conns[r.Name][class] = s
	p.mu.Unlock()

	return s, nil
}

// dropConns closes name's bridge connections.
func (p *Provider) dropConns(name string) {
	p.mu.Lock()
	held := p.conns[name]
	delete(p.conns, name)
	p.mu.Unlock()

	for _, s := range held {
		_ = s.Close()
	}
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
// again from its record. It forgets nothing: only a release asked does (ADR-057), and a record
// it cannot read registers nothing and is said.
func (p *Provider) Keep(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()

	for {
		if err := p.keepOnce(ctx); err != nil && ctx.Err() == nil {
			p.cfg.Log.Warn("the browser gateway could not be held to this node's sessions", "error", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// keepOnce registers again every recorded, registered session the gateway does not hold.
func (p *Provider) keepOnce(ctx context.Context) error {
	held, err := p.cfg.Gateway.Registered(ctx)
	if err != nil {
		return fmt.Errorf("ask the gateway what it holds: %w", err)
	}

	holds := map[[32]byte]bool{}
	for _, d := range held {
		holds[d] = true
	}

	names, err := p.rs.names()
	if err != nil {
		return err
	}

	var errs []error

	for _, name := range names {
		r, found, err := p.rs.get(name)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if !found || !r.Registered {
			continue
		}

		d, err := digestOf(r)
		if err != nil {
			errs = append(errs, err)

			continue
		}

		if holds[d] {
			continue
		}

		if err := p.cfg.Gateway.Register(ctx, d, r.Hosts); err != nil {
			errs = append(errs, fmt.Errorf("register %s again: %w", name, err))
		}
	}

	return errors.Join(errs...)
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
