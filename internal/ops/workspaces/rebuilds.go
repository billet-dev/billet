package workspaces

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/workspace"
)

// rebuildView is one repository's rebuilds as an operator reads them (#1588): its newest
// golden and what that golden's declaration opted in to, beside the ledger's row.
type rebuildView struct {
	Repository   string `json:"repository"`
	RepositoryID int64  `json:"repository_id"`
	// Golden is the repository's newest published golden built from a declaration, and
	// Declared what that declaration said of its rebuild, empty for nothing.
	Golden   string `json:"golden,omitempty"`
	Declared string `json:"declared,omitempty"`
	// Row is the ledger's record of the repository's rebuilds, absent before its first poll.
	Row *workspace.GoldenRebuild `json:"row,omitempty"`
}

// listRebuilds prints the goldens' rebuilds: the policy in force, then each repository whose
// newest golden was built from a declaration, or that holds a rebuild's record.
func listRebuilds(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet workspaces goldens rebuilds", env.Stdout)
	cfgPath := cli.AddConfigFlag(fs)
	asJSON := fs.Bool("json", false, "print each repository's rebuilds as JSON")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	var block *config.WorkspacesConfig
	if cfg.Server != nil {
		block = cfg.Server.Workspaces
	}

	// ONLY READS, so the ledger is opened to be read.
	a, closeDB, err := app.OpenReport(ctx, *cfgPath)
	if err != nil {
		return err
	}
	defer closeDB()

	published, err := a.PublishedGoldens(ctx)
	if err != nil {
		return err
	}

	rows, err := a.GoldenRebuilds(ctx)
	if err != nil {
		return err
	}

	views := rebuildViews(published, rows)

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")

		return enc.Encode(map[string]any{"policy": block.GoldenSettings(), "repositories": views})
	}

	printRebuilds(env.Stdout, block.GoldenSettings(), views)

	return nil
}

// rebuildViews is each repository whose newest published golden was built from a declaration,
// or that holds a rebuild's record, by name.
func rebuildViews(published []workspace.Golden, rows []workspace.GoldenRebuild) []rebuildView {
	// THE NEWEST AS A CREATE READS IT: the latest publication, the earlier-made of two
	// published at once, the list being in the order they were made.
	newest := map[int64]*workspace.Golden{}

	for i := range published {
		g := &published[i]
		if g.Kind != workspace.GoldenRepository || g.RepositoryID <= 0 {
			continue
		}

		if n := newest[g.RepositoryID]; n == nil || g.PublishedAt > n.PublishedAt {
			newest[g.RepositoryID] = g
		}
	}

	byID := map[int64]*rebuildView{}

	for id, g := range newest {
		// A GOLDEN OF ITS IMAGE ALONE IS NOT WATCHED: it was built from no declaration.
		if g.Application == "" {
			continue
		}

		byID[id] = &rebuildView{Repository: g.Scope, RepositoryID: id, Golden: g.ID, Declared: g.Rebuild}
	}

	for i := range rows {
		r := rows[i]

		v := byID[r.RepositoryID]
		if v == nil {
			v = &rebuildView{Repository: r.Scope, RepositoryID: r.RepositoryID}
			byID[r.RepositoryID] = v
		}

		v.Row = &r
	}

	out := make([]rebuildView, 0, len(byID))

	for _, v := range byID {
		if v.Golden != "" || v.Row != nil {
			out = append(out, *v)
		}
	}

	slices.SortFunc(out, func(a, b rebuildView) int {
		if c := strings.Compare(strings.ToLower(a.Repository), strings.ToLower(b.Repository)); c != 0 {
			return c
		}

		return int(a.RepositoryID - b.RepositoryID)
	})

	return out
}

func printRebuilds(out io.Writer, settings config.GoldenSettings, views []rebuildView) {
	if settings.Rebuild {
		fmt.Fprintf(out, "Rebuilds are on: each repository below is asked every %s, its rebuilds at least %s apart, "+
			"at most %d building at once.\n", settings.Poll, settings.MinInterval, settings.MaxConcurrentBuilds)
	} else {
		fmt.Fprintln(out, "Rebuilds are off (server.workspaces.goldens.rebuild): no repository is asked, and a "+
			"golden whose declaration opts in is not rebuilt.")
	}

	if len(views) == 0 {
		fmt.Fprintln(out, "No golden built from a repository's declaration.")

		return
	}

	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "REPOSITORY\tGOLDEN\tDECLARED\tHEAD\tOWED\tBUILDING\tLAST")

	for i := range views {
		v := &views[i]

		head, owed, building, last := "-", "-", "-", "-"

		if r := v.Row; r != nil {
			head = short(r.Head)
			if r.PollDetail != "" {
				head += " (" + printable(r.PollDetail) + ")"
			}

			if r.QueuedCommit != "" {
				owed = fmt.Sprintf("at %s (%s) since %s", short(r.QueuedCommit), r.QueuedReason, r.QueuedAt)
			}

			if r.BuildingGolden != "" {
				building = fmt.Sprintf("%s, replacing %s", r.BuildingGolden, dash(r.Replaces))
			}

			if r.LastOutcome != "" {
				last = fmt.Sprintf("%s %s at %s: %s", r.LastOutcome, dash(r.LastGolden), r.LastAt,
					printable(r.LastDetail))
			}
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.Repository, dash(v.Golden),
			describeRebuild(v.Declared, settings.Rebuild), head, owed, building, last)
	}

	_ = w.Flush()
}

// describeRebuild is a golden's recorded rebuild in words, and whether policy acts on it.
func describeRebuild(raw string, on bool) string {
	if raw == "" {
		return "no rebuild (its declaration is still watched for one)"
	}

	r, err := goldenspec.DecodeRebuild([]byte(raw))
	if err != nil {
		return "a rebuild that does not read"
	}

	words := "watches " + strings.Join(append([]string{goldenspec.Path}, r.WhenChanged...), ", ")
	if r.Every > 0 {
		words += fmt.Sprintf("; every %dd", int(r.Every.Hours()/24))
	}

	if !on {
		words += "; off by policy"
	}

	return words
}

// printable is a recorded detail as written, or quoted when it holds a control character: a
// refusal may quote what a repository's declaration wrote, and an escape never reaches the
// operator's terminal bare.
func printable(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) && r != ' ' }) {
		return strconv.Quote(s)
	}

	return s
}

// short is a commit's first twelve digits, or a dash for none.
func short(commit string) string {
	switch {
	case commit == "":
		return "-"
	case len(commit) > 12:
		return commit[:12]
	default:
		return commit
	}
}
