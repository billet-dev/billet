package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/goldenspec"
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

// ErrNoChoiceGolden is a repository with no golden a create could start from, or a golden named
// that is not one of the repository's, for the host choices.
var ErrNoChoiceGolden = errors.New("alloc: no golden a create of the repository could start from")

// ChoiceRequest is what the host choices of a create are asked for (#519): its repository by name, the
// golden it names or the size it asks for (both empty for the one it would start from), the
// deployment's base image, and whether it gives its agent a task.
type ChoiceRequest struct {
	Repository string
	Golden     string
	Size       string
	BaseImage  string
	Task       bool
}

// HostChoiceSet is the host choices and the sizes they are judged among (#519): the hosts, by name; the
// size of the golden they were judged for, empty where its repository declares none; and every size
// its repository declares that has a published golden, in the declaration's order, which a create
// may ask for instead.
type HostChoiceSet struct {
	Hosts []HostChoice
	Size  string
	Sizes goldenspec.Sizes
}

// HostChoices is every host a create of req would be placed on or refused full or without its
// golden, by the judgement a create naming it makes, a host such a create would find unavailable
// left out, by name. The golden is chosen and the fleet measured in one snapshot of the ledger, so
// the hosts are judged for the golden a create would have chosen at that instant.
//
// THE GOLDEN IS CHOSEN AS A CREATE CHOOSES IT, BUT BY THE REPOSITORY'S NAME, which is all the list
// knows: GitHub's id for the repository is read only by a create's proof. So it is the newest
// published golden built for the repository with that id recorded, else the newest base golden of
// the configured image that may be used; a golden named only when it is a published golden of the
// repository by its name. A repository whose name another took is judged by the old one's goldens
// until the new one publishes its own: its hosts' states, never a golden's id or anything of the
// repository, and a create judges again by its own proof. A publication time that does not read is
// the ledger's fault, and refuses the read rather than choose another golden than a create would.
func (a *Allocator) HostChoices(ctx context.Context, req ChoiceRequest) (HostChoiceSet, error) {
	var out []HostChoice

	var set HostChoiceSet

	err := a.db.ViewSnapshot(ctx, func(tx querier) error {
		q := state.ReadQueries(tx)

		chosen, err := choiceGoldenTx(ctx, q, req)
		if err != nil {
			return err
		}

		golden, minWire := chosen.golden, chosen.minWire
		set.Size, set.Sizes = chosen.size, chosen.sizes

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
		return HostChoiceSet{}, err
	}

	slices.SortFunc(out, func(x, y HostChoice) int { return strings.Compare(x.Name, y.Name) })
	set.Hosts = out

	return set, nil
}

// choiceGolden is the golden a create of a ChoiceRequest would start from, the oldest wire a host must
// speak to take it, and the sizes it is chosen among.
type choiceGolden struct {
	golden  workspace.Golden
	minWire int
	size    string
	sizes   goldenspec.Sizes
}

// choiceGoldenTx is the golden req's create would start from, read in the caller's snapshot, and the
// oldest wire a host must speak to take it: a base golden's, and a task's, raise it. A size asked for
// is chosen by the rule a create chooses it by (RepositoryGoldens), and one the repository has no
// golden of is ErrNoChoiceGolden, as a create of it would be refused.
func choiceGoldenTx(ctx context.Context, q state.ReadOps, req ChoiceRequest) (choiceGolden, error) {
	// A GOLDEN NAMED IS READ ITSELF, as a create naming it reads it, and taken only when it is a
	// published golden of the repository, recorded with GitHub's id: no other golden's record decides
	// it.
	if req.Golden != "" {
		if req.Size != "" {
			return choiceGolden{}, ErrNoChoiceGolden
		}

		g, err := readGoldenTx(ctx, q, req.Golden)
		switch {
		case errors.Is(err, ErrGoldenNotFound):
			return choiceGolden{}, ErrNoChoiceGolden
		case err != nil:
			return choiceGolden{}, err
		case g.State != workspace.GoldenPublished || g.Kind != workspace.GoldenRepository ||
			g.RepositoryID <= 0 || !strings.EqualFold(g.Scope, req.Repository):
			return choiceGolden{}, ErrNoChoiceGolden
		}

		// ITS OWN SIZE, NAMED BY NOTHING: a create naming a golden names no size, and the golden is
		// read itself, so nothing else of its repository decides its answer.
		return choiceGolden{golden: g, minWire: choiceWire(WorkspaceWireVersion, req)}, nil
	}

	rows, err := q.ListPublishedGoldens(ctx)
	if err != nil {
		return choiceGolden{}, fmt.Errorf("alloc: list published goldens: %w", err)
	}

	// ONE REPOSITORY'S GOLDENS, BY GITHUB'S ID, never two repositories' mixed (#519): of the
	// repositories the name has named, the one whose newest golden was published last, the name's
	// newest holder as far as the ledger knows. Its sizes are what the answer says.
	var (
		byID = map[int64]*RepositoryGoldens{}
		base newestGolden
	)

	for i := range rows {
		g := goldenFrom(rows[i])

		switch {
		// RECORDED WITHOUT GITHUB'S ID, a golden is none a create could start from.
		case g.Kind == workspace.GoldenRepository && g.RepositoryID > 0 &&
			strings.EqualFold(g.Scope, req.Repository):
			if byID[g.RepositoryID] == nil {
				byID[g.RepositoryID] = &RepositoryGoldens{}
			}

			err = byID[g.RepositoryID].Offer(g)
		case g.Kind == workspace.GoldenBase && req.BaseImage != "" && g.Image == req.BaseImage &&
			g.Scope == workspace.BaseScope(g.Image) && g.RepositoryID == 0:
			err = base.offer(g)
		}

		if err != nil {
			return choiceGolden{}, err
		}
	}

	own, err := latestHolder(byID)
	if err != nil {
		return choiceGolden{}, err
	}

	chosen, err := own.Choose(req.Repository, GoldenSize{Name: req.Size})

	switch {
	case errors.Is(err, ErrNoGoldenOfSize):
		return choiceGolden{}, ErrNoChoiceGolden
	case err != nil:
		return choiceGolden{}, err
	case chosen != nil:
		_, sizes, err := own.Starting()
		if err != nil {
			return choiceGolden{}, err
		}

		size, err := own.NameOf(*chosen)
		if err != nil {
			return choiceGolden{}, err
		}

		return choiceGolden{golden: *chosen, minWire: choiceWire(WorkspaceWireVersion, req), size: size,
			sizes: sizes}, nil
	case req.Size != "":
		return choiceGolden{}, ErrNoChoiceGolden
	case base.golden != nil:
		// A WORKSPACE FROM THE BASE GOLDEN asks its guest to run its repository's setup, which only
		// a host at its wire carries (#1588).
		return choiceGolden{golden: *base.golden, minWire: choiceWire(BaseWorkspaceWireVersion, req)}, nil
	}

	return choiceGolden{}, ErrNoChoiceGolden
}

// latestHolder is the goldens of the repository of byID whose newest golden was published last, an
// empty one where there is none. A publication time that does not read is the ledger's fault.
func latestHolder(byID map[int64]*RepositoryGoldens) (*RepositoryGoldens, error) {
	var (
		latest *RepositoryGoldens
		at     time.Time
	)

	for _, id := range slices.Sorted(maps.Keys(byID)) {
		own := byID[id]

		when, err := time.Parse(time.RFC3339Nano, own.Newest().PublishedAt)
		if err != nil {
			return nil, fmt.Errorf("alloc: golden %s's publication time %q: %w", own.Newest().ID,
				own.Newest().PublishedAt, err)
		}

		if latest == nil || when.After(at) {
			latest, at = own, when
		}
	}

	if latest == nil {
		return &RepositoryGoldens{}, nil
	}

	return latest, nil
}

// choiceWire is floor, raised to a task's where req gives one: a task rides its first launch, which
// only a host at its wire carries (#519, #1321).
func choiceWire(floor int, req ChoiceRequest) int {
	if req.Task {
		return max(floor, TaskWireVersion)
	}

	return floor
}

// newestGolden keeps the most recently published golden offered. A publication time that does not
// read is the ledger's fault, so it is an error, never skipped: skipping could choose another golden
// than a create would.
type newestGolden struct {
	golden *workspace.Golden
	at     time.Time
}

func (n *newestGolden) offer(g workspace.Golden) error {
	when, err := time.Parse(time.RFC3339Nano, g.PublishedAt)
	if err != nil {
		return fmt.Errorf("alloc: golden %s's publication time %q: %w", g.ID, g.PublishedAt, err)
	}

	if n.golden == nil || when.After(n.at) {
		n.golden, n.at = &g, when
	}

	return nil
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
