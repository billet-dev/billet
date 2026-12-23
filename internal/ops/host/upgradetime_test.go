package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/hostupgrade"
)

// timedRecovery stages a decided upgrade whose control plane was down for seconds.
func timedRecovery(t *testing.T, name string, at time.Time, seconds float64, change func(*hostupgrade.Journal)) {
	t.Helper()

	dir := stageRecovery(t, name, hostupgrade.StepCommitted, at)
	j := hostupgrade.Journal{Dir: dir, FromVersion: "v0.1.0", ToVersion: name, Step: hostupgrade.StepCommitted,
		ControlPlane: true, LedgerBytes: 700 << 20, UpdatedAt: at.Format(time.RFC3339Nano)}

	for _, part := range []hostupgrade.Part{"stopped", "imaged", "fenced", "snapshotted", "installed", "migrated", "probed"} {
		j.Took = append(j.Took, hostupgrade.PartTime{Part: part})
	}
	j.Took = append(j.Took, hostupgrade.PartTime{Part: hostupgrade.PartStarted, Seconds: seconds},
		hostupgrade.PartTime{Part: hostupgrade.PartDrained, Seconds: 9000})
	change(&j)

	body, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, hostupgrade.JournalName), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAnUpgradeSaysHowLongTheLastOneTook(t *testing.T) {
	day := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	same := func(*hostupgrade.Journal) {}
	now := hostupgrade.Journal{ControlPlane: true, LedgerBytes: 1105 << 20}

	for name, tc := range map[string]struct {
		stage   func(t *testing.T)
		journal hostupgrade.Journal
		want    []string
		not     []string
	}{
		"the newest that was timed whole": {journal: now, stage: func(t *testing.T) {
			timedRecovery(t, "upgrade-1", day, 100, same)
			timedRecovery(t, "upgrade-2", day.AddDate(0, 0, 1), 579, same)
			timedRecovery(t, "upgrade-3", day.AddDate(0, 0, 2), 7, func(j *hostupgrade.Journal) { j.Resumed = true })
		}, want: []string{"1105 MiB ledger",
			"v0.1.0 -> upgrade-2 on 2026-12-21, kept it down for 9m39s, with a ledger of 700 MiB."}},
		"none here": {journal: now, stage: func(*testing.T) {},
			want: []string{"1105 MiB ledger", "not known: no earlier upgrade kept here recorded it"}},
		"one from before this was kept": {journal: now, stage: func(t *testing.T) {
			stageRecovery(t, "upgrade-1", hostupgrade.StepCommitted, day)
		}, want: []string{"not known: no earlier upgrade kept here recorded it"}},
		"a PostgreSQL ledger": {journal: hostupgrade.Journal{ControlPlane: true}, stage: func(t *testing.T) {
			timedRecovery(t, "upgrade-1", day, 60, func(j *hostupgrade.Journal) { j.LedgerBytes = 0 })
		}, want: []string{"kept it down for 1m0s.\n"}, not: []string{"MiB"}},
		"a node alone": {stage: func(t *testing.T) { timedRecovery(t, "upgrade-1", day, 60, same) }, not: []string{"down"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := useRecoveryRoot(t)
			tc.stage(t)

			var out bytes.Buffer
			sayHowLongDown(cli.Env{Stdout: &out}, root, &tc.journal)

			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("said %q, want %q", out.String(), want)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(out.String(), not) {
					t.Errorf("said %q, which holds %q", out.String(), not)
				}
			}
		})
	}
}

// A ROOT THAT CANNOT BE LISTED IS SAID, and is not "no earlier upgrade".
func TestAnUpgradeSaysTheEarlierOnesCouldNotBeRead(t *testing.T) {
	root := useRecoveryRoot(t)
	if err := root.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}

	var out bytes.Buffer
	sayHowLongDown(cli.Env{Stdout: &out}, root, &hostupgrade.Journal{ControlPlane: true})

	if !strings.Contains(out.String(), "the earlier upgrades here could not be read") {
		t.Errorf("said %q", out.String())
	}
}

// SAID BEFORE ANYTHING STOPS, and a resume marked before the transaction runs, both of which are only in the callers.
func TestTheUpgradesTimesAreWiredWhereTheyMatter(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "hostupgrade.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	// In each function that runs the transaction, what must be a statement of its own before it does.
	before := map[string]string{
		"resumeHostUpgrade": "journal.Resumed = true",
		"":                  "sayHowLongDown(env, tx.dir, journal)",
	}
	ran := 0

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}

		var top []string
		for _, stmt := range fn.Body.List {
			switch s := stmt.(type) {
			case *ast.ExprStmt:
				top = append(top, types.ExprString(s.X))
			case *ast.AssignStmt:
				top = append(top, types.ExprString(s.Lhs[0])+" "+s.Tok.String()+" "+types.ExprString(s.Rhs[0]))
			case *ast.ReturnStmt:
				if len(s.Results) == 1 {
					top = append(top, types.ExprString(s.Results[0]))
				}
			}
		}

		runs := slices.Index(top, "finishHostUpgrade(ctx, env, tx.dir, journal, host, cfgPath)")
		if runs < 0 {
			continue
		}
		ran++

		want, named := before[fn.Name.Name]
		if !named {
			want = before[""]
		}
		if at := slices.Index(top, want); at < 0 || at > runs {
			t.Errorf("%s runs the transaction without %q before it", fn.Name.Name, want)
		}
	}

	if ran != 2 {
		t.Errorf("%d functions run the transaction, want the fresh one and the resume", ran)
	}
}
