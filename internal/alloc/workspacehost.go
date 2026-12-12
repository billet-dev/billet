package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
)

// HostRefusal is why a create that asked for a host was not placed there (#519, ADR-017's
// amendment of 2026-12-11), a closed set.
type HostRefusal string

const (
	// HostFull is a host that could run the workspace's golden but has no room for it now, its
	// floors and the deployment's ceiling held back.
	HostFull HostRefusal = "host_full"
	// HostNoGolden is a host that runs workspaces but cannot restore this golden: another store
	// or provider, no copy of a golden its store does not share, or a fingerprint it was asked
	// under its current registration that is another.
	HostNoGolden HostRefusal = "host_no_golden"
	// HostUnavailable is every other host, and a name that is no host's: not in contact, out of
	// placement (cordoned or drained), running no workspaces or not this kind (a fork's), below
	// the wire the workspace needs, refusing its guest's network, or not asked its fingerprint yet.
	// One answer for all of them, so a create says nothing of a host the choices do not show.
	HostUnavailable HostRefusal = "host_unavailable"
)

// ErrHostRefused is a create placed on the host it asked for refused there; its HostRefusedError
// says which HostRefusal.
var ErrHostRefused = errors.New("alloc: the host asked for cannot take this workspace")

// HostRefusedError is a create refused on the host it asked for, and why.
type HostRefusedError struct {
	Reason HostRefusal
}

func (e *HostRefusedError) Error() string {
	return ErrHostRefused.Error() + ": " + string(e.Reason)
}

// Is makes a HostRefusedError ErrHostRefused.
func (e *HostRefusedError) Is(target error) bool { return target == ErrHostRefused }

// choiceOf is what a golden's placement read of the hosts' fingerprints and copies: the hosts
// whose fingerprint, asked under their current registration, is the golden's, those whose is
// another, and those holding a present copy.
type choiceOf struct {
	matching, other, present map[string]bool
}

// readGoldenChoice reads what placing golden needs of the hosts: whose fingerprint for it,
// asked under their current registration, is its or another's, and who holds a present copy.
func readGoldenChoice(ctx context.Context, q state.ReadOps, golden workspace.Golden) (choiceOf, error) {
	matching, other, err := goldenFingerprintHosts(ctx, q, golden)
	if err != nil {
		return choiceOf{}, err
	}

	// A GOLDEN NOT SHARED THROUGH ITS STORE IS RESTORED ONLY WHERE A COPY IS: a host
	// of the same store that cannot fetch it would hold the workspace's charge in
	// creating for good.
	copies, err := q.ListGoldenCopies(ctx, golden.ID)
	if err != nil {
		return choiceOf{}, fmt.Errorf("alloc: list golden %s's copies: %w", golden.ID, err)
	}

	present := map[string]bool{}
	for _, cp := range copies {
		present[cp.Node] = workspace.CopyState(cp.State) == workspace.CopyPresent
	}

	return choiceOf{matching: matching, other: other, present: present}, nil
}

// goldenFitsAs says a host whose fingerprint fingerprinted admits may run a workspace compute of
// golden at minWire or later, one that forks where fork, room aside.
func (a *Allocator) goldenFitsAs(golden workspace.Golden, ch choiceOf, minWire int, fork bool,
	fingerprinted func(node string) bool,
) func(n nodeRow, c workspaceCaps) bool {
	return func(n nodeRow, c workspaceCaps) bool {
		return c.runs && n.wire >= max(WorkspaceWireVersion, minWire) &&
			n.provider == golden.Provider &&
			c.store == golden.StoreID && fingerprinted(n.name) && (golden.Shared || ch.present[n.name]) &&
			(!fork || c.forks) && a.guestAdmits(c)
	}
}

// goldenFits is goldenFitsAs of the hosts whose fingerprint is golden's.
func (a *Allocator) goldenFits(golden workspace.Golden, ch choiceOf, minWire int, fork bool,
) func(n nodeRow, c workspaceCaps) bool {
	return a.goldenFitsAs(golden, ch, minWire, fork, func(node string) bool { return ch.matching[node] })
}

// HostChoice is one host a create of a golden may name (#519): its node name, why a create naming it
// would be refused (empty for one with room: never HostUnavailable, which is not shown), and its free
// vCPU and memory, which only the people who see the deployment's fleet are shown.
type HostChoice struct {
	Name       string
	Refusal    HostRefusal
	FreeVCPU   int
	FreeMemory config.ByteSize
}

// HostChoices is every host a create of the published golden id at minWire would be placed on or
// refused full or without its golden, by the judgement a create naming it makes, read from one
// measurement of the fleet; a host such a create would find unavailable is left out. By name.
func (a *Allocator) HostChoices(ctx context.Context, id string, minWire int) ([]HostChoice, error) {
	var out []HostChoice

	// ONE SNAPSHOT OF THE LEDGER on either engine: a host's fingerprint and its registration's room
	// read from one instant, never a host that qualified at none.
	err := a.db.ViewSnapshot(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		golden, err := readGoldenTx(ctx, q, id)
		if err != nil {
			return err
		}
		if golden.State != workspace.GoldenPublished {
			return fmt.Errorf("%w: golden %s is %s, and a workspace starts only from a published one",
				ErrWorkspaceRefused, golden.ID, golden.State)
		}

		ch, err := readGoldenChoice(ctx, q, golden)
		if err != nil {
			return err
		}

		wp, err := a.workspacePlacer(ctx, tx, golden.VCPU, golden.Memory,
			func(nodeRow, workspaceCaps) bool { return true })
		if err != nil {
			return err
		}

		fits := a.goldenFits(golden, ch, minWire, false)
		for _, n := range wp.p.order {
			refusal := a.judgeChoice(wp, golden, minWire, false, n.name, fits, ch)
			if refusal == HostUnavailable {
				continue
			}
			out = append(out, HostChoice{Name: n.name, Refusal: refusal, FreeVCPU: max(wp.p.freeVCPU[n.name], 0),
				FreeMemory: max(wp.p.freeMemory[n.name], 0)})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(out, func(x, y HostChoice) int { return strings.Compare(x.Name, y.Name) })

	return out, nil
}

// placeOnHost places a workspace compute of golden on host or refuses it there with a
// HostRefusedError, by the same placer, fleet and room a placement anywhere reads. fits is the
// rule a placement anywhere admits a host by, which a host must pass here too.
func (a *Allocator) placeOnHost(ctx context.Context, tx *sql.Tx, golden workspace.Golden, minWire int, fork bool,
	host string, fits func(n nodeRow, c workspaceCaps) bool, ch choiceOf,
) (string, string, placementCost, error) {
	wp, err := a.workspacePlacer(ctx, tx, golden.VCPU, golden.Memory,
		func(n nodeRow, _ workspaceCaps) bool { return n.name == host })
	if err != nil {
		return "", "", placementCost{}, err
	}

	if reason := a.judgeChoice(wp, golden, minWire, fork, host, fits, ch); reason != "" {
		return "", "", placementCost{}, &HostRefusedError{Reason: reason}
	}

	// A PLACER THAT DISAGREES WITH THE JUDGEMENT IT WAS MADE FROM could not tell: never full,
	// which says the host would take it.
	target, cost, ok := wp.p.next(wp.shape)
	if !ok || target != host {
		return "", "", placementCost{}, &HostRefusedError{Reason: HostUnavailable}
	}

	return target, wp.p.siteOf(target), cost, nil
}

// judgeChoice is host's HostRefusal for a workspace of golden among the hosts wp admitted, or
// empty for one with room: unavailable for anything of the host itself or could-not-tell, no
// golden for a host that runs workspaces and cannot restore this one, and full for one that
// could but has no room. Every refusal comes before room, so a full host is one that would
// take it.
func (a *Allocator) judgeChoice(wp *preparedPlacement, golden workspace.Golden, minWire int, fork bool,
	host string, fits func(n nodeRow, c workspaceCaps) bool, ch choiceOf,
) HostRefusal {
	n, found := wp.rows[host]
	c := wp.caps[host]

	switch {
	case !found, !c.runs, n.wire < max(WorkspaceWireVersion, minWire), fork && !c.forks, !a.guestAdmits(c):
		return HostUnavailable
	// NOT ASKED ITS FINGERPRINT YET is could-not-tell, never a host without the golden, whatever
	// else it lacks: it answers as a name that is none would.
	case !ch.matching[host] && !ch.other[host]:
		return HostUnavailable
	case n.provider != golden.Provider, c.store != golden.StoreID, !golden.Shared && !ch.present[host],
		ch.other[host]:
		return HostNoGolden
	// THE RULE A PLACEMENT ANYWHERE READS, held here too, so this judgement admits nothing it
	// refuses.
	case !fits(n, c):
		return HostUnavailable
	case !wp.roomOn(host):
		return HostFull
	}

	return ""
}
