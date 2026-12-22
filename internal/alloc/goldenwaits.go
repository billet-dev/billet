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
	again := "its tier's controller asks for another"

	if cmd := GoldenBuildCommand(g); cmd != "" {
		again = "ask again with " + cmd

		if g.Kind != workspace.GoldenBrowser {
			again += " and any --ref and network flags it had"
		}
	}

	if why = oneLine(why); why == "" {
		why = "its node did not say why"
	}

	return cutText("its build did not start, perhaps for a brief fault of its host or store; "+again+": "+why,
		maxGoldenDetail)
}

// requesterDetail is what the person who asked for g is told of its failed build: its detail, but for one its node
// refused, whose cause names its host's own and whose command is an operator's (#2402).
func requesterDetail(g *workspace.Golden, builder *workspace.Compute) string {
	if builder.Phase == workspace.PhaseRefused && g.Detail == refusedBuildDetail(g, builder.Detail) {
		return "its build did not start on its host, perhaps for a brief fault; an operator can see why and ask again"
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

			since := golden.CreatedAt

			builder, err := readComputeTx(ctx, q, golden.BuilderCompute)
			if err != nil {
				return err
			}

			if builder.LaunchedAt != "" {
				since = builder.LaunchedAt
			}

			detail = cutText(fmt.Sprintf("its host has not been able to say that its build started or that nothing "+
				"of it is left, asked since %s and again at least every %s; its builder's capacity is held meanwhile; to end it, billet "+
				"workspaces goldens cancel %s; last answer: %s", since, apart, id, why), maxGoldenDetail)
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
	// Since is when its launch was first asked, zero where the ledger's time does not read.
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

			at := builder.LaunchedAt
			if at == "" {
				at = g.CreatedAt
			}

			since, err := time.Parse(time.RFC3339Nano, at)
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
