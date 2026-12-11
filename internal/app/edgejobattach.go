package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/sshattach"
	"github.com/billet-dev/billet/internal/webauth"
)

// A TERMINAL IN A JOB'S VM FROM A BROWSER (#533, ADR-038): who may open one is the SSH
// gateway's authority's decision, asked by the API (api.API.JobTerminal) by the person's
// GitHub id rather than a key their account lists, and the stream is the one the operator's
// and the gateway's terminals reach, counted in the same book.

// jobTerminalsPerVM bounds the terminals one job's VM holds open in the book, of every kind,
// as the SSH gateway bounds its own.
const jobTerminalsPerVM = 4

// jobTerminals is the API's JobTerminals over the gateway's authority: its noes in the
// API's closed set, and anything else could-not-tell.
type jobTerminals struct {
	authority *gatewayAuthority
}

var _ api.JobTerminals = jobTerminals{}

// Triggered answers the authority's Triggered in the API's words, keeping the authority's
// for whoever logs it.
func (t jobTerminals) Triggered(ctx context.Context, lease string, id int64) error {
	err := t.authority.Triggered(ctx, lease, id)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, errTierNoTerminal):
		return fmt.Errorf("%w: %w", api.ErrTerminalNotOffered, err)
	case errors.Is(err, errVMNotRunning):
		return fmt.Errorf("%w: %w", api.ErrTerminalNotRunning, err)
	case errors.Is(err, sshattach.ErrRefused):
		return fmt.Errorf("%w: %w", api.ErrTerminalRefused, err)
	default:
		return err
	}
}

// newJobTerminals is the authority a browser's terminals are decided by, whose reads end with
// stop, and which reads no account's keys; nil when no tier offers a terminal.
func newJobTerminals(stop <-chan struct{}, cfg *config.Config, jobs gatewayLedger, targets []server.Target,
) *gatewayAuthority {
	if !anyTierAttachesOverSSH(cfg) {
		return nil
	}

	return newGatewayAuthority(stop, cfg, jobs, targets, nil)
}

// anyTierAttachesOverSSH says some tier lets its jobs' triggering users into their VMs.
func anyTierAttachesOverSSH(cfg *config.Config) bool {
	for i := range cfg.Tiers {
		if cfg.Tiers[i].SSHAttachable() {
			return true
		}
	}

	return false
}

// edgeJobAttach opens the terminals the edge serves at /api/v1/jobs/{lease}/attach.
type edgeJobAttach struct {
	decide func(ctx context.Context, g *webauth.Grant, lease string) *api.Refusal
	cfg    *config.Config
	jobs   gatewayLedger
	plane  guestStreams
	book   *attachSessions
	log    *slog.Logger
	// base is the edge's life, which a terminal's binding derives from and its book's count
	// out is asked under: a stopping edge ends no hold.
	base context.Context //nolint:containedctx // the edge's own life, which every terminal derives from
}

// guestStreams opens a stream to a job's guest's terminal server (*nodeplane.Plane).
type guestStreams interface {
	OpenGuestStream(ctx context.Context, nodeName, leaseID string) (io.ReadWriteCloser, error)
}

var _ edge.AttachSource = (*edgeJobAttach)(nil)

// The refusals a job's terminal answers with besides the API's decision: billet's words,
// never GitHub's, the node's or the guest's.
var (
	refuseJobAttachNoWire = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this control plane serves no node wire, so it reaches no job's VM"}
	refuseJobAttachFull = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "this job's VM holds as many terminals open as it may; close one first"}
	refuseJobAttachNotRunning = &api.Refusal{Status: http.StatusConflict, Code: api.CodeConflict,
		Message: "this job's VM is not running"}
	refuseJobAttachNoTerminal = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this job's guest serves no terminal"}
	refuseJobAttachUnreached = &api.Refusal{Status: http.StatusServiceUnavailable, Code: api.CodeUnavailable,
		Message: "the job's node could not be reached just now; try again"}
	refuseJobAttachTierNone = &api.Refusal{Status: http.StatusNotImplemented, Code: api.CodeNotOffered,
		Message: "this job's tier offers no terminal in its VM"}
)

// Open is a terminal in the VM of the job on lease for g, once the API decided g is the person
// who triggered its run, with write access now. It is counted in the book before its guest is
// reached, and out again if it is not, so a hold never ends between the two (ADR-038).
func (e *edgeJobAttach) Open(ctx context.Context, g *webauth.Grant, lease string) (*edge.Attachment, *api.Refusal) {
	if refused := e.decide(ctx, g, lease); refused != nil {
		return nil, refused
	}

	if e.plane == nil || e.book == nil {
		return nil, refuseJobAttachNoWire
	}

	if !e.book.BeganWithin(lease, jobTerminalsPerVM) {
		return nil, refuseJobAttachFull
	}

	opened := false

	defer func() {
		if !opened {
			e.book.Ended(e.base, lease, false)
		}
	}()

	// READ AGAIN AT THE MOMENT OF OPENING, as the gateway's terminals are.
	held, _, err := attachableLease(ctx, e.cfg, e.jobs, lease)

	switch {
	case errors.Is(err, errVMNotRunning):
		return nil, refuseJobAttachNotRunning
	case errors.Is(err, errTierNoTerminal):
		return nil, refuseJobAttachTierNone
	case err != nil:
		return nil, refuseJobAttachUnreached
	}

	open, cancel := context.WithTimeout(ctx, attachOpenWait)
	defer cancel()

	stream, err := e.plane.OpenGuestStream(open, held.Node, lease)
	if err != nil {
		return nil, jobStreamRefusal(err)
	}

	opened = true

	life, endLife := context.WithCancel(e.base)
	began := time.Now()
	id, _ := g.Principal.GitHubID()
	login, _ := g.Principal.GitHubLogin()

	var exited atomic.Bool

	var once sync.Once

	e.log.Info("a terminal opened in a job's VM from the edge", "lease", lease, "node", held.Node,
		"tier", held.Tier, "github_login", login, "github_id", id, "source", application.SourceFrom(ctx))

	return &edge.Attachment{Stream: stream, Life: life, Abort: abortOf(stream),
		Exited: func() { exited.Store(true) },
		End: func() {
			once.Do(func() {
				endLife()
				e.book.Ended(e.base, lease, exited.Load())
				e.log.Info("a terminal in a job's VM from the edge ended", "lease", lease, "github_id", id,
					"duration", time.Since(began).Round(time.Second), "shell_exited", exited.Load())
			})
		}}, nil
}

// Recheck asks the API's decision again of an open terminal: nil while it stands, 409 once
// the job's VM is no longer running.
func (e *edgeJobAttach) Recheck(ctx context.Context, g *webauth.Grant, lease string) *api.Refusal {
	return e.decide(ctx, g, lease)
}

// jobStreamRefusal is the node's answer to a job's terminal's open, in billet's words.
func jobStreamRefusal(err error) *api.Refusal {
	switch {
	case errors.Is(err, nodeplane.ErrStreamNoListener), errors.Is(err, nodeplane.ErrStreamUnknownKind),
		errors.Is(err, nodeplane.ErrChannelTooOld):
		return refuseJobAttachNoTerminal
	case errors.Is(err, nodeplane.ErrStreamNotFound):
		return refuseJobAttachNotRunning
	default:
		return refuseJobAttachUnreached
	}
}
