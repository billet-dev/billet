package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// A CEPHFS HOME'S REMOVAL IS CONFIRMED BY THE ACTIVE CONTROLLER (#2295), through the operator socket. The command
// decides from the ledger its DSN reaches that nothing holds the home, and a writable copy of the deployment's
// ledger carries the same binding, so the command asks the controller on its own host whether the ledger THAT one
// claimed holds the same removal, held by the same run, just before each step the cluster cannot undo. Without its
// yes nothing is asked of the cluster: there is no offline removal, since a copy's claim is free while the live
// controller holds the original's, and no lock of this host's says none runs on another.

// operatorRemovalPath answers the socket's removals: GET whether a controller holds its claim, POST whether its
// ledger holds a removal as a run read it.
const operatorRemovalPath = "/v1/homes/removal"

// operatorRemovals is the socket's CephFS removals: the ledger the controller claimed, at its claim's epoch, for
// its deployment.
type operatorRemovals struct {
	ledger interface {
		HoldsControllerClaim(ctx context.Context, epoch int64) error
		ConfirmHomeRemovalRun(ctx context.Context, epoch int64, want alloc.HomeRemoval) error
	}
	epoch      int64
	deployment string
}

// removalConfirmed is the controller's yes: its deployment, and the removal and run it confirmed, "" for a question
// that named none.
type removalConfirmed struct {
	Deployment string `json:"deployment"`
	Removal    string `json:"removal,omitempty"`
	Run        string `json:"run,omitempty"`
}

// removalReady answers whether this controller still holds its claim.
func (s *operatorServer) removalReady(w http.ResponseWriter, r *http.Request) {
	s.answerRemoval(w, r, removalConfirmed{}, func(ctx context.Context, o *operatorRemovals) error {
		return o.ledger.HoldsControllerClaim(ctx, o.epoch)
	})
}

// confirmRemoval answers whether this controller's ledger holds the removal asked, as it was asked.
func (s *operatorServer) confirmRemoval(w http.ResponseWriter, r *http.Request) {
	want, err := decodeOne[alloc.HomeRemoval](http.MaxBytesReader(w, r.Body, operatorReadLimit))
	if err != nil {
		http.Error(w, "not a removal", http.StatusBadRequest)

		return
	}

	yes := removalConfirmed{Removal: want.ID, Run: want.Run}

	s.answerRemoval(w, r, yes, func(ctx context.Context, o *operatorRemovals) error {
		return o.ledger.ConfirmHomeRemovalRun(ctx, o.epoch, want)
	})
}

// answerRemoval answers yes only on judge's nil: a removal its ledger does not hold is 410 (404 is an older control
// plane without the route), any other refusal 409, and anything that could not be told, a claim
// lost included, 503.
func (s *operatorServer) answerRemoval(w http.ResponseWriter, r *http.Request, yes removalConfirmed,
	judge func(context.Context, *operatorRemovals) error,
) {
	if s.removals == nil {
		http.Error(w, "this control plane's homes are not cephfs", http.StatusServiceUnavailable)

		return
	}

	switch err := judge(r.Context(), s.removals); {
	case errors.Is(err, alloc.ErrRemovalNotTheControllers):
		http.Error(w, err.Error(), http.StatusGone)

		return
	case errors.Is(err, alloc.ErrHomeRemovalRefused):
		http.Error(w, err.Error(), http.StatusConflict)

		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusServiceUnavailable)

		return
	}

	yes.Deployment = s.removals.deployment

	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(yes); err != nil {
		s.log.Warn("could not answer a removal on the operator socket", "error", err)
	}
}

// removalController is the active controller as a CephFS removal asks it (#2295).
type removalController interface {
	// Ready is nil only where a controller holding its claim answers on this host, asked before a removal is
	// admitted, since one admitted holds the owner's workspaces.
	Ready(ctx context.Context) error
	// Holds is nil only where that controller's own ledger holds r as the run read it.
	Holds(ctx context.Context, r alloc.HomeRemoval) error
}

// socketController is removalController over this host's operator socket.
type socketController struct {
	cfg        *config.Config
	deployment string
	// holder names who the command's ledger says holds the controller claim, "" where it cannot say.
	holder func(ctx context.Context) string
}

func (c socketController) Ready(ctx context.Context) error {
	return c.ask(ctx, http.MethodGet, nil, removalConfirmed{Deployment: c.deployment})
}

func (c socketController) Holds(ctx context.Context, r alloc.HomeRemoval) error {
	if r.ID == "" || r.Run == "" {
		return errors.New("a removal is confirmed by its id and its run")
	}

	body, err := json.Marshal(r)
	if err != nil {
		return err
	}

	return c.ask(ctx, http.MethodPost, body, removalConfirmed{Deployment: c.deployment, Removal: r.ID, Run: r.Run})
}

// ask is nil only on an answer that is exactly want.
func (c socketController) ask(ctx context.Context, method string, body []byte, want removalConfirmed) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://operator"+operatorRemovalPath, bytes.NewReader(body))
	if err != nil {
		return err
	}

	resp, err := operatorClient(c.cfg).Do(req)
	if err != nil {
		return c.untold(ctx, fmt.Errorf("%w: %w", ErrNoController, err))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, operatorReadLimit+1))

	switch {
	case err != nil:
		return c.untold(ctx, fmt.Errorf("its answer could not be read: %w", err))
	case len(raw) > operatorReadLimit:
		return c.untold(ctx, errors.New("its answer is longer than any it gives"))
	}

	said := strings.TrimSpace(string(raw[:min(len(raw), 1<<10)]))

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		return fmt.Errorf("%w: the active controller on this host refused it, so nothing more was asked of the "+
			"cluster: %s", alloc.ErrHomeRemovalRefused, said)
	case http.StatusGone:
		return fmt.Errorf("%w, so nothing more was asked of the cluster: %s", alloc.ErrRemovalNotTheControllers, said)
	case http.StatusNotFound:
		return c.untold(ctx, errors.New("the control plane running here is older than this command and cannot "+
			"confirm a removal; upgrade it, or restart it on the installed billet"))
	default:
		return c.untold(ctx, fmt.Errorf("the control plane here answered %s: %s", resp.Status, said))
	}

	got, err := decodeOne[removalConfirmed](bytes.NewReader(raw))

	switch {
	case err != nil:
		return c.untold(ctx, fmt.Errorf("its answer does not read: %w", err))
	case got != want:
		return c.untold(ctx, errors.New("it answered for another deployment, removal or run"))
	}

	return nil
}

// untold is why the controller's word could not be had, and what its operator does about it.
func (c socketController) untold(ctx context.Context, why error) error {
	where := "the active controller's host"
	if name := c.holder(ctx); name != "" {
		where += " (the ledger names " + name + ")"
	}

	return fmt.Errorf("%w: the active controller did not confirm it, so nothing more was asked of the cluster: %w. A CephFS "+
		"home is removed only while the control plane runs: start it here, or run this command on %s",
		ErrHomeRemovalUnavailable, why, where)
}
