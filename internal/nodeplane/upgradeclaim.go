package nodeplane

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/upgradeclaim"
)

// upgradeClaims is the claim the plane last wrote to the ledger for each node,
// with the registration epoch it was written under, so a report that changes
// nothing writes nothing (#1256). In memory: a plane that restarted writes each
// node's next report once.
type upgradeClaims struct {
	mu      sync.Mutex
	written map[string]writtenClaim
	// turns holds each node's turn: one report of a node at a time, from its
	// cache's reading to its update, and a wait for it that its request's
	// context ends, so a slow write holds back that node's reports alone.
	turns map[string]chan struct{}
}

// turn waits for node's turn, or for ctx to end, and answers the release.
func (u *upgradeClaims) turn(ctx context.Context, node string) (func(), error) {
	u.mu.Lock()

	if u.turns == nil {
		u.turns = make(map[string]chan struct{})
	}

	t, ok := u.turns[node]
	if !ok {
		t = make(chan struct{}, 1)
		u.turns[node] = t
	}

	u.mu.Unlock()

	select {
	case t <- struct{}{}:
		return func() { <-t }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (u *upgradeClaims) cached(node string) writtenClaim {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.written[node]
}

// remember keeps what the ledger now holds for node, or forgets it when that
// is not known.
func (u *upgradeClaims) remember(node string, w *writtenClaim) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if w == nil {
		delete(u.written, node)

		return
	}

	if u.written == nil {
		u.written = make(map[string]writtenClaim)
	}

	u.written[node] = *w
}

type writtenClaim struct {
	epoch int64
	claim string
}

// claimQuestion is what an idle stop asks of a node's upgrade claim (#2346): that it be read again
// now. A claim that carries a question was read after the node was given it, so after the stop's
// cordon, however late the report arrives and whatever any clock says.
//
// ONE NEW QUESTION A PROOF, so of two reports that cross, the one read for an earlier proof answers
// nothing asked since. AND ONE REFUSAL A STOP: a claim held, or unreadable, that carries any question
// of the stop ends it for good, whichever arrives first.
type claimQuestion struct {
	// stop is the idle stop asking, issued every question it asked, and current the newest, made at
	// asked.
	stop    string
	issued  map[string]bool
	current string
	asked   time.Time
	// answered says a claim of none carrying current was kept, and refused that one carrying any of
	// issued was not none.
	answered, refused bool
}

// AskClaim asks name's present process, for the idle stop named stop, to read its host's upgrade
// claim again, and answers the question, which its next reports are answered with for
// nodeapi.ClaimQuestionFor. False where nothing can be asked: a node the plane does not hold at epoch,
// one below nodeapi.VersionClaimQuestion, a plane whose lock is held (ContactOf), or a stop already
// refused. A stop's first question voids every other stop's.
//
// WHAT IT PROVES IS THAT THE CLAIM WAS NONE WHEN IT WAS READ, never that it still is: a converge that
// takes the host's guard after the read is kept out by the host's own record of the stop, which the
// guard reads once its claim is published (internal/idlestopmark, #2329). Neither is enough alone.
func (p *Plane) AskClaim(name, stop string, epoch int64) (string, bool) {
	if !p.mu.TryLock() {
		return "", false
	}
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok || stop == "" || n.ledgerEpoch != epoch || n.wireVersion < nodeapi.VersionClaimQuestion {
		return "", false
	}

	if n.question.stop != stop {
		n.question = claimQuestion{stop: stop, issued: map[string]bool{}}
	}

	if n.question.refused {
		return "", false
	}

	question := rand.Text()
	n.question.issued[question] = true
	n.question.current, n.question.asked, n.question.answered = question, p.now(), false

	return question, true
}

// questionFor is what the plane asks of the next report of name's process incarnation, "" for nothing.
func (p *Plane) questionFor(name, incarnation string) string {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok || n.incarnation != incarnation || n.question.current == "" ||
		p.now().Sub(n.question.asked) >= nodeapi.ClaimQuestionFor {
		return ""
	}

	return n.question.current
}

// RecordUpgradeClaim keeps what node's current process reported about its host's
// upgrade claim, under the registration epoch the plane holds for it, so a
// rollout can show the claim and refuse a retry the host would refuse. A
// superseded process's report is refused, and so is one from a registration
// whose wire does not carry the report; one the ledger's fence says came from a
// registration since replaced is not kept, and the node's next report is.
//
// ONE REPORT OF A NODE AT A TIME, from the cache's reading to its update, so the
// cache never holds a claim the ledger does not: two reports' writes and their
// cache updates cannot cross, and a write whose outcome is not known forgets
// what the cache held, so the next report reaches the ledger.
//
// A PROCESS THAT NAMES ITSELF, and the one the plane holds: a claim decides a
// retry, so no report is taken from a process the plane cannot tell apart.
//
// answers is the question the claim was read after, "" for none (AskClaim).
func (p *Plane) RecordUpgradeClaim(ctx context.Context, name, incarnation string, claim upgradeclaim.Claim,
	answers string,
) error {
	encoded, err := upgradeclaim.Encode(claim)
	if err != nil {
		return err
	}

	p.mu.Lock()

	n, ok := p.nodes[name]
	if !ok {
		p.mu.Unlock()

		return fmt.Errorf("%w: %s", ErrUnregistered, name)
	}

	if incarnation == "" || n.incarnation == "" {
		p.mu.Unlock()

		return fmt.Errorf("%w: node %q's upgrade claim names no process the plane holds", ErrRefused, name)
	}

	if err := supersededLocked(n, name, incarnation); err != nil {
		p.mu.Unlock()

		return err
	}

	epoch, wire := n.ledgerEpoch, n.wireVersion

	none := claim.State == upgradeclaim.StateNone

	// A REFUSAL COUNTS AS IT ARRIVES, before anything that can end its request: whether its own
	// write ends, fails or never starts, the host said its claim is not none.
	if !none && n.question.issued[answers] {
		n.question.refused, n.question.answered = true, false
	}

	p.mu.Unlock()

	if wire < nodeapi.VersionUpgradeClaim {
		return fmt.Errorf("%w: node %q registered at wire %d, which does not carry an upgrade claim (%d)",
			ErrRefused, name, wire, nodeapi.VersionUpgradeClaim)
	}

	if p.registrar == nil {
		return nil
	}

	release, err := p.claims.turn(ctx, name)
	if err != nil {
		return err
	}

	defer release()

	// A WAITER WHOSE REQUEST ENDED is answered as one, never from the cache.
	if err := ctx.Err(); err != nil {
		return err
	}

	want := writtenClaim{epoch: epoch, claim: encoded}
	if p.claims.cached(name) == want {
		p.claimKept(ctx, name, incarnation, epoch, answers, none)

		return nil
	}

	// FORGOTTEN BEFORE THE WRITE, and remembered only once it is known to have
	// landed: a write that fails, or never returns, leaves no claim in the cache
	// the ledger may not hold. A fence that did not match is a registration that
	// moved, this process's own as often as another's, so the answer is to report
	// again, not superseded.
	p.claims.remember(name, nil)

	if err := p.registrar.RecordUpgradeClaim(ctx, name, epoch, encoded); err != nil {
		return fmt.Errorf("nodeplane: could not keep node %q's upgrade claim: %w", name, err)
	}

	p.claims.remember(name, &want)
	p.claimKept(ctx, name, incarnation, epoch, answers, none)

	return nil
}

// claimKept answers the plane's newest question with a claim of none the ledger now holds, for the
// process and registration that reported it: one that carries an earlier question, or none, answers
// nothing, and neither does one whose request ended meanwhile.
func (p *Plane) claimKept(ctx context.Context, name, incarnation string, epoch int64, answers string, none bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	n, ok := p.nodes[name]
	if !ok || n.incarnation != incarnation || n.ledgerEpoch != epoch || ctx.Err() != nil {
		return
	}

	if none && answers != "" && answers == n.question.current && !n.question.refused {
		n.question.answered = true
	}
}

// upgradeClaim keeps one report of a node's host's upgrade claim
// (VersionUpgradeClaim).
func (h *handler) upgradeClaim(w http.ResponseWriter, r *http.Request) {
	var req nodeapi.UpgradeClaimRequest
	if !decode(w, r, &req) {
		return
	}

	claim := upgradeclaim.Claim{
		State: upgradeclaim.State(req.State), Kind: upgradeclaim.Kind(req.Kind), Dir: req.Dir,
		Step: req.Step, Failure: req.Failure, RolloutID: req.RolloutID,
		FromVersion: req.FromVersion, ToVersion: req.ToVersion, Reason: req.Reason,
	}

	// A REPORT SAYS SOMETHING: Valid refuses the unknown claim, which is what the
	// ledger holds for a node that has not reported, never what one reports.
	if err := claim.Valid(); err != nil {
		writeErr(w, http.StatusBadRequest, nodeapi.CodeRefused, err.Error())

		return
	}

	node, incarnation := r.PathValue("node"), r.Header.Get(nodeapi.HeaderIncarnation)

	switch err := h.plane.RecordUpgradeClaim(r.Context(), node, incarnation, claim, req.Answers); {
	case errors.Is(err, ErrSuperseded), errors.Is(err, ErrUnregistered), errors.Is(err, ErrRefused):
		writeStoreErr(w, err)

		return
	case err != nil:
		h.log.Warn("could not keep a node's upgrade claim; its next report is kept instead",
			"node", node, "error", err)

		writeErr(w, http.StatusServiceUnavailable, nodeapi.CodeUnavailable, err.Error())

		return
	}

	if question := h.plane.questionFor(node, incarnation); question != "" {
		writeJSON(w, http.StatusOK, nodeapi.UpgradeClaimResponse{Question: question})

		return
	}

	w.WriteHeader(http.StatusNoContent)
}
