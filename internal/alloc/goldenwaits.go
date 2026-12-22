package alloc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgerdb"
	"github.com/billet-dev/billet/internal/workspace"
)

// maxGoldenDetail bounds what a golden says of its own build: its command, then why, cut from the end, so the
// command is whole whatever a node said.
const maxGoldenDetail = 1024

// refusedBuildDetail is what g, whose build its node refused for why with nothing of it left, says (#2402): what
// asks for it again before why, since a store's brief fault fails a build as a lasting one does, and a rebuild's
// record keeps only a detail's beginning.
func refusedBuildDetail(g *workspace.Golden, why string) string {
	again := "if its host or its store was only briefly at fault, "

	switch cmd := GoldenBuildCommand(g); {
	case cmd != "":
		again += "ask for it again with " + cmd

		if g.Kind != workspace.GoldenBrowser {
			again += goldenBuildCommandCaveat
		}
	default:
		again += "its next build may work: its tier's controller asks for it again"
	}

	if why == "" {
		why = "its node did not say"
	}

	return cutText("its build failed to start and was not tried again; "+again+"; why: "+why, maxGoldenDetail)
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

		if why != "" {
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

			detail = cutText(fmt.Sprintf("its host has not been able to say whether its build started, asked since "+
				"%s and again at least every %s; its builder's capacity is held meanwhile; to end it, billet "+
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
