package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
	"github.com/billet-dev/billet/internal/guestagentstate"
	"github.com/billet-dev/billet/internal/guestattach"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/relay/mux"
	"github.com/billet-dev/billet/internal/workspace"
)

// OpenStream reaches what a relay stream's open names (#511): a job's terminal, a
// workspace's terminal or a workspace's preview port. AN OPEN IS THE PLANE'S ASKING,
// and this node answers it only for an instance it holds, of the kind the open says.
//
// A REFUSAL IS BILLET'S OWN WORDS: a code from nodeapi's closed vocabulary and a fixed
// reason, never the provider's error, which can carry a path or an address the plane has
// no business with. What went wrong is logged here. What comes back carries the guest's
// bytes, which this process never reads.
func (r *Runner) OpenStream(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	switch open.Kind {
	case nodeapi.StreamJobTerminal:
		return r.openJobTerminal(ctx, open)
	case nodeapi.StreamWorkspaceTerminal:
		return r.openWorkspaceTerminal(ctx, open)
	case nodeapi.StreamWorkspacePort:
		return r.openWorkspacePort(ctx, open)
	case nodeapi.StreamWorkspaceCheckout:
		return r.openWorkspaceCheckout(ctx, open)
	case nodeapi.StreamWorkspaceAgent:
		return r.openWorkspaceAgent(ctx, open, guestagentstate.Ask, "its agent's state")
	case nodeapi.StreamWorkspaceSetup:
		return r.openWorkspaceAgent(ctx, open, guestagentstate.AskSetup, "its setup's outcome")
	case nodeapi.StreamWorkspaceStack:
		return r.openWorkspaceAgent(ctx, open, guestagentstate.AskStack, "its stack's state")
	case nodeapi.StreamWorkspaceHome:
		return r.openWorkspaceAgent(ctx, open, guestagentstate.AskHome, "its home's state")
	case nodeapi.StreamWorkspaceAgentStart, nodeapi.StreamWorkspaceAgentRestart, nodeapi.StreamWorkspaceAgentTask:
		return r.openWorkspaceAgentStart(ctx, open)
	case nodeapi.StreamWorkspacePublish:
		return r.openWorkspacePublish(ctx, open)
	case nodeapi.StreamBrowserCDP, nodeapi.StreamBrowserView, nodeapi.StreamBrowserInput:
		return r.openBrowserStream(ctx, open)
	case nodeapi.StreamBrowserProfile:
		return r.openBrowserProfile(ctx, open)
	default:
		return nil, &mux.Refusal{Code: nodeapi.StreamUnknownKind, Reason: "this node does not open that kind of stream"}
	}
}

func refuse(code, reason string) error { return &mux.Refusal{Code: code, Reason: reason} }

// openJobTerminal reaches the terminal server in a job's guest: only for an id shaped as a
// lease's, so nothing it names is a path, and never for a compute the ledger charges this
// node as a workspace's or a golden build's, whose terminals a job's tier says nothing
// about. A ledger that cannot say is could-not-tell.
func (r *Runner) openJobTerminal(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	if err := workspace.CheckID(open.Lease); err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no lease")
	}

	computes, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a job here", "lease", open.Lease, "error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if _, isCompute := computes[open.Lease]; isCompute {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such job")
	}

	stream, err := r.OpenGuestTerminal(ctx, open.Lease)
	if err == nil {
		return stream, nil
	}

	r.log.Info("could not open a job's terminal for a relay stream", "lease", open.Lease, "error", err)

	if errors.Is(err, provider.ErrNoGuestListener) {
		return nil, refuse(nodeapi.StreamNoListener, "nothing in this job's VM is serving a terminal")
	}

	return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the job's VM")
}

// openWorkspaceTerminal reaches the terminal server in a workspace's guest, only for a
// compute the ledger charges to this node as a workspace: the open's kind is a promise
// about what it reaches, and a job's terminal is offered only where its tier says so.
func (r *Runner) openWorkspaceTerminal(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	computes, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a workspace here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if computes[open.Compute] != workspace.KindWorkspace {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	}

	dialer, ok := r.provider.(provider.GuestDialer)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend cannot reach a guest's terminal")
	}

	stream, err := dialer.DialGuest(ctx, instance, guestattach.Port)
	if err == nil {
		return stream, nil
	}

	r.log.Info("could not open a workspace's terminal for a relay stream", "compute", open.Compute, "error", err)

	if errors.Is(err, provider.ErrNoGuestListener) {
		return nil, refuse(nodeapi.StreamNoListener, "nothing in the workspace is serving a terminal")
	}

	return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
}

// openWorkspaceAgent reaches a workspace's guest's coding agent's state service (#1324),
// only for a compute the ledger charges to this node as a workspace, and writes the one
// request ask makes of it (its agent's state, or its setup's outcome, #1588), so the plane
// only ever reads: what comes back is the guest's word, which this process never reads.
// what names the request in the node's log.
func (r *Runner) openWorkspaceAgent(ctx context.Context, open nodeapi.StreamOpen, ask func(io.Writer) error,
	what string,
) (io.ReadWriteCloser, error) {
	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	computes, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a workspace here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if computes[open.Compute] != workspace.KindWorkspace {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	}

	dialer, ok := r.provider.(provider.GuestDialer)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend cannot reach a workspace's guest")
	}

	stream, err := dialer.DialGuest(ctx, instance, guestagentstate.Port)
	if err != nil {
		r.log.Info("could not ask a workspace's guest", "what", what, "compute", open.Compute, "error", err)

		switch {
		case errors.Is(err, provider.ErrNoGuestListener):
			return nil, refuse(nodeapi.StreamNoListener, "nothing in the workspace is serving "+what)
		case errors.Is(err, provider.ErrWorkspaceNotRunning):
			return nil, refuse(nodeapi.StreamNotRunning, "the workspace could not be proved running yet")
		case errors.Is(err, provider.ErrNotWorkspace):
			return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
		default:
			return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
		}
	}

	if err := askGuest(ctx, stream, ask); err != nil {
		_ = stream.Close()

		r.log.Info("could not ask a workspace's guest", "what", what, "compute", open.Compute, "error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
	}

	// THE PLANE ONLY READS: the guest's one request is this node's, and anything the plane
	// sent would end the stream rather than reach the guest.
	return readOnlyStream{stream}, nil
}

// agentAskBound bounds the node's write of the one request.
const agentAskBound = 5 * time.Second

// askAgentState writes the agent's state's request on stream, as askGuest does.
func askAgentState(ctx context.Context, stream io.ReadWriteCloser) error {
	return askGuest(ctx, stream, guestagentstate.Ask)
}

// askGuest writes the one request ask makes on stream, within agentAskBound and the open's
// own context: a write that does not finish closes the stream, which the caller then refuses.
func askGuest(ctx context.Context, stream io.ReadWriteCloser, ask func(io.Writer) error) error {
	ctx, cancel := context.WithTimeout(ctx, agentAskBound)
	defer cancel()

	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()

	if err := ask(stream); err != nil {
		return err
	}

	// A WRITE THAT FINISHED AT OR PAST ITS DEADLINE IS NOT ONE IN TIME, whether or not the
	// close its deadline asks for has begun: the stream is closed, and the open refused.
	by, _ := ctx.Deadline()

	if stopped := stop(); !stopped || ctx.Err() != nil || !time.Now().Before(by) {
		_ = stream.Close()

		// THE OPEN'S OWN REASON when it ended, and the deadline's when only the clock says so.
		why := context.Cause(ctx)
		if why == nil {
			why = context.DeadlineExceeded
		}

		return fmt.Errorf("the request was written as the open ended: %w", why)
	}

	return nil
}

// readOnlyStream is a guest's stream the plane may read and close and never write to.
type readOnlyStream struct{ io.ReadWriteCloser }

// errReadOnly is a write to a stream the plane only reads.
var errReadOnly = errors.New("node: the plane only reads this stream")

func (readOnlyStream) Write([]byte) (int, error) { return 0, errReadOnly }

// openWorkspacePort reaches one of a workspace's preview ports, from inside its own
// network namespace: the provider refuses any port the workspace does not permit, and
// the namespace's rules refuse it again whatever asks.
func (r *Runner) openWorkspacePort(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	if open.Port == 0 {
		return nil, refuse(nodeapi.StreamNotPermitted, "the open names no port")
	}

	dialer, ok := r.provider.(provider.WorkspaceDialer)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend runs no workspace")
	}

	// A COMPUTE THE LEDGER CHARGES HERE AS A WORKSPACE, as a workspace's terminal is: the
	// provider's dial reaches any jail with a workspace network, a golden build's among
	// them.
	computes, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a workspace here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which workspaces it runs")
	}

	if computes[open.Compute] != workspace.KindWorkspace {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	}

	conn, err := dialer.DialWorkspace(ctx, instance, open.Port)
	if err == nil {
		return conn, nil
	}

	r.log.Info("could not open a workspace's preview port for a relay stream", "compute", open.Compute,
		"port", open.Port, "error", err)

	switch {
	case errors.Is(err, provider.ErrPortNotPermitted):
		return nil, refuse(nodeapi.StreamNotPermitted, "the workspace does not permit that port")
	case errors.Is(err, provider.ErrNotWorkspace):
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such workspace")
	case errors.Is(err, provider.ErrWorkspaceNotRunning):
		// NOT A NO: the provider could not prove the guest running behind its rules yet,
		// and is asked again later.
		return nil, refuse(nodeapi.StreamNotRunning, "the workspace could not be proved running yet")
	case errors.Is(err, syscall.ECONNREFUSED):
		return nil, refuse(nodeapi.StreamNoListener, "nothing in the workspace is serving on that port")
	default:
		return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the workspace")
	}
}

// browserPorts are the guest engine's ports each browser stream reaches (ADR-042). The
// engine's control port is the node's alone, and no stream kind reaches it.
var browserPorts = map[nodeapi.StreamKind]int{
	nodeapi.StreamBrowserCDP:   guestbrowser.CDPPort,
	nodeapi.StreamBrowserView:  guestbrowser.ViewPort,
	nodeapi.StreamBrowserInput: guestbrowser.InputPort,
}

// holdInput tells the engine behind stream to give the input to nobody before the edge's word (#2506).
// BEFORE THE OPEN IS ANSWERED, so no relay's delay comes between the engine and it. The bound's end closes
// a stream the engine is not reading, and one that could not be told in time is closed.
//
// THE BOUND IS THE WRITE'S OWN (nodeapi.BrowserInputHoldWithin), and never past the engine's wait counted
// from dialled, when its dial began: the engine's wait began somewhere in the dial, so a dial and a write
// that took longer together may have told it too late, which cannot be told from here and is refused.
func holdInput(ctx context.Context, stream io.ReadWriteCloser, dialled time.Time) error {
	by := time.Now().Add(nodeapi.BrowserInputHoldWithin)
	if engine := dialled.Add(guestbrowser.AdmitWait); engine.Before(by) {
		by = engine
	}

	ctx, cancel := context.WithDeadline(ctx, by)
	defer cancel()

	var once sync.Once

	end := func() { once.Do(func() { _ = stream.Close() }) }
	stop := context.AfterFunc(ctx, end)
	_, err := stream.Write([]byte(nodeapi.BrowserInputHold))

	stop()

	// A BOUND THAT ENDED IT IS THE REASON, never the close it made; a write done past it was too late.
	if passed := deadline.Passed(ctx, time.Now()); passed != nil {
		err = passed
	}

	if err == nil {
		return nil
	}

	end()

	return fmt.Errorf("hold the browser session's input: %w", err)
}

// openBrowserStream reaches a browser session's engine on the port its kind names (#1022),
// only for a compute the ledger charges to this node as a browser session: a workspace's
// guest serves no engine a stream may reach, and a job's never does. The provider refuses
// every port but the hold's until the fork is recorded proved unique and released (#938),
// which is not a no: the stream is asked again later.
func (r *Runner) openBrowserStream(ctx context.Context, open nodeapi.StreamOpen) (io.ReadWriteCloser, error) {
	port, ok := browserPorts[open.Kind]
	if !ok {
		return nil, refuse(nodeapi.StreamUnknownKind, "this node does not open that kind of stream")
	}

	instance, err := instanceOf(open.Compute)
	if err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no compute")
	}

	computes, err := r.workspaceComputes(ctx)
	if err != nil {
		r.log.Warn("could not tell whether a relay stream names a browser session here", "compute", open.Compute,
			"error", err)

		return nil, refuse(nodeapi.StreamUnavailable, "this node could not tell which browser sessions it runs")
	}

	if computes[open.Compute] != workspace.KindBrowserSession {
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such browser session")
	}

	// THE BACKEND'S BROWSER DIAL, which reaches a fork only once it is recorded a browser
	// session's, proved unique and released, judged under the instance's own hold.
	host, ok := r.provider.(provider.BrowserHost)
	if !ok {
		return nil, refuse(nodeapi.StreamUnavailable, "this node's backend cannot reach a browser session's engine")
	}

	if err := workspace.CheckID(open.Session); err != nil {
		return nil, refuse(nodeapi.StreamNotFound, "the open names no session")
	}

	dialled := time.Now()

	stream, err := host.DialBrowser(ctx, instance, open.Session, port)
	if err == nil && open.Hold && open.Kind == nodeapi.StreamBrowserInput {
		// JUDGED APART FROM THE DIAL'S REFUSALS below, which say what the provider proved: a hold that did
		// not go says only that this node could not tell the engine.
		if err := holdInput(ctx, stream, dialled); err != nil {
			r.log.Info("could not hold a browser session's input for a relay stream", "compute", open.Compute,
				"error", err)

			return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the browser session")
		}
	}

	if err == nil {
		return stream, nil
	}

	r.log.Info("could not open a browser session's engine for a relay stream", "compute", open.Compute,
		"kind", string(open.Kind), "error", err)

	switch {
	case errors.Is(err, provider.ErrNoGuestListener):
		return nil, refuse(nodeapi.StreamNoListener, "nothing in the browser session is serving that stream")
	case errors.Is(err, provider.ErrWorkspaceNotRunning):
		return nil, refuse(nodeapi.StreamNotRunning, "the browser session could not be proved running yet")
	case errors.Is(err, provider.ErrNotWorkspace):
		return nil, refuse(nodeapi.StreamNotFound, "this node runs no such browser session")
	default:
		return nil, refuse(nodeapi.StreamUnavailable, "this node could not reach the browser session")
	}
}
