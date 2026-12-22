package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// maxGoldenDetail bounds what a golden says of its own build: its command, then why, cut from the end, so the
// command is whole whatever a node said.
const maxGoldenDetail = 1024

// refusedBuildDetail is what g, whose build its node refused for why with nothing of it left, says (#2402): what
// asks for it again before why, since a store's brief fault fails a build as a lasting one does, and short, since a
// rebuild's record keeps only a detail's beginning.
func refusedBuildDetail(g *workspace.Golden, why string) string {
	if why = oneLine(why); why == "" {
		why = "its node did not say why"
	}

	return cutText("its build did not start, perhaps for a brief fault of its host or store; "+asksAgain(g)+": "+why,
		maxGoldenDetail)
}

// asksAgain is what asks for g's build again, with the flags its command cannot repeat named.
func asksAgain(g *workspace.Golden) string {
	cmd := GoldenBuildCommand(g)

	switch {
	case g.Provider == config.ProviderDevDocker:
		// A DEVELOPER'S OWN DEPLOYMENT READS NO CONFIGURATION a command could name.
		return "start billet dev browsers again"
	case cmd == "":
		return "its tier's controller asks for another"
	case g.Kind == workspace.GoldenBrowser:
		return "ask again with " + cmd
	case g.Application != "":
		return "ask again with " + cmd + " and any --ref and network flags it had"
	default:
		return "ask again with " + cmd + " and any network flags it had"
	}
}

// requesterDetail is what the person who asked for g is told of its failed build: its detail, but for one whose
// builder was refused, never having started, which names its host's or its store's own and an operator's command
// (#2402). By the builder's phase and never its words, which another release may spell otherwise.
func requesterDetail(g *workspace.Golden, builder *workspace.Compute) string {
	if builder.Phase == workspace.PhaseRefused {
		return "its build did not start; an operator can see why and ask for it again"
	}

	return g.Detail
}

// oneLine is s, another program's words, on one line: every run of space or control characters one space.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
}

// cutText is s kept to its first limit bytes, on a character's boundary.
func cutText(s string, limit int) string {
	if len(s) <= limit {
		return s
	}

	return strings.ToValidUTF8(s[:limit], "")
}

// NoteGoldenWaiting records on golden id, still being built, that its host could not say what became of its
// build's launch, last for why, and is asked again at most every apart (#2402): since when, how an operator ends
// it, and why. An empty why records that it waits no more. It fails nothing and moves no state.
func (a *Allocator) NoteGoldenWaiting(ctx context.Context, id, why string, apart time.Duration) error {
	return a.db.Tx(ctx, func(tx *sql.Tx) error {
		q := state.WriteQueries(tx)
		detail := ""

		if why = oneLine(why); why != "" {
			golden, err := readGoldenTx(ctx, q, id)
			if err != nil {
				return err
			}

			// SINCE IT WAS ASKED FOR, which stays: a launch's time is another at each start not attempted.
			detail = cutText(fmt.Sprintf("its host has given no final answer on whether its build started, asked for at "+
				"%s and again at least every %s since; its builder's capacity is held meanwhile; to end it, billet "+
				"workspaces goldens cancel %s; last answer: %s", golden.CreatedAt, apart, id, why), maxGoldenDetail)
		}

		if _, err := q.NoteGoldenBuilding(ctx, ledgerdb.NoteGoldenBuildingParams{ID: id, Detail: detail}); err != nil {
			return fmt.Errorf("alloc: note what golden %s waits for: %w", id, err)
		}

		return nil
	})
}

// WaitingGolden is a golden whose host could not say what became of its build's launch, and what its builder holds
// meanwhile (#2402).
type WaitingGolden struct {
	ID, Scope, Node string
	VCPU            int
	Memory          config.ByteSize
	// Since is when its build was asked for, zero where the ledger's time does not read.
	Since time.Time
	// Detail is what it says of itself: how to end it and its host's last answer.
	Detail string
}

// WaitingGoldens is every golden whose build's launch its host could not say of, oldest first.
func (a *Allocator) WaitingGoldens(ctx context.Context) ([]WaitingGolden, error) {
	var out []WaitingGolden

	err := a.db.View(ctx, func(tx querier) error {
		out = nil

		q := state.ReadQueries(tx)

		rows, err := q.ListUnsettledGoldens(ctx)
		if err != nil {
			return fmt.Errorf("alloc: list the goldens being built: %w", err)
		}

		for i := range rows {
			g := goldenFrom(rows[i])
			if g.State != workspace.GoldenBuilding || g.Detail == "" {
				continue
			}

			builder, err := q.ReadWorkspaceCompute(ctx, g.BuilderCompute)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}

			if err != nil {
				return fmt.Errorf("alloc: read golden %s's builder: %w", g.ID, err)
			}

			// ONE THAT RUNS, OR HAS ENDED, WAITS FOR NOTHING.
			if p := workspace.Phase(builder.Phase); p != workspace.PhasePlaced && p != workspace.PhaseLaunching {
				continue
			}

			since, err := time.Parse(time.RFC3339Nano, g.CreatedAt)
			if err != nil {
				since = time.Time{}
			}

			out = append(out, WaitingGolden{ID: g.ID, Scope: g.Scope, Node: g.Node, VCPU: g.VCPU, Memory: g.Memory,
				Since: since, Detail: g.Detail})
		}

		return nil
	})

	return out, err
}
