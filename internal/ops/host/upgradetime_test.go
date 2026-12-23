package host

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostupgrade"
	"github.com/billet-dev/billet/internal/state/ledgertest"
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
	now := hostupgrade.Journal{ControlPlane: true, LedgerBytes: 1105 << 20}

	// earlier is an upgrade this many days after day, whose services took this long.
	type earlier struct {
		days    int
		seconds float64
		change  func(*hostupgrade.Journal)
	}

	for name, tc := range map[string]struct {
		kept    []earlier
		journal hostupgrade.Journal
		want    []string
		not     []string
	}{
		"the newest that was timed whole": {journal: now, kept: []earlier{
			{seconds: 100}, {days: 1, seconds: 579}, {days: 2, seconds: 7, change: func(j *hostupgrade.Journal) { j.Resumed = true }},
		}, want: []string{"1105 MiB ledger",
			"v0.1.0 -> upgrade-2 on 2026-12-21, took 9m39s from that stop to its services being started, with a ledger of 700 MiB."}},
		"none here": {journal: now,
			want: []string{"1105 MiB ledger", "not known: no earlier upgrade kept here recorded it"}},
		"one from before this was kept": {journal: now, kept: []earlier{{change: func(j *hostupgrade.Journal) { j.Took = nil }}},
			want: []string{"not known: no earlier upgrade kept here recorded it"}},
		"a PostgreSQL ledger": {journal: hostupgrade.Journal{ControlPlane: true},
			kept: []earlier{{seconds: 60, change: func(j *hostupgrade.Journal) { j.LedgerBytes = 0 }}},
			want: []string{"took 1m0s from that stop to its services being started.\n", "control plane then stops while the new release"},
			not:  []string{"MiB", "could not be read"}},
		"one that cannot be read": {journal: now, kept: []earlier{
			{seconds: 60}, {days: 1, seconds: 60, change: func(j *hostupgrade.Journal) { j.Step = "later" }},
		}, want: []string{"1 earlier upgrade(s) here could not be read", "took 1m0s"}},
		"one whose date cannot be read": {journal: now, kept: []earlier{
			{seconds: 60, change: func(j *hostupgrade.Journal) { j.UpdatedAt = "yesterday" }},
		}, want: []string{"1 earlier upgrade(s) here could not be read",
			"not known: none of the earlier upgrades that could be read recorded it"}},
		"a node alone": {kept: []earlier{{seconds: 60}}, not: []string{"control plane", "took"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := useRecoveryRoot(t)
			for i, u := range tc.kept {
				change := u.change
				if change == nil {
					change = func(*hostupgrade.Journal) {}
				}
				timedRecovery(t, fmt.Sprintf("upgrade-%d", i+1), day.AddDate(0, 0, u.days), u.seconds, change)
			}

			var out bytes.Buffer
			sayHowLong(cli.Env{Stdout: &out}, root, &tc.journal)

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

// WHAT IS NO EARLIER UPGRADE IS NEITHER UNREAD NOR THE LAST ONE: what an interrupted
// removal left, a converge's own transaction, a name that is no directory, and the one
// under way.
func TestWhatIsNoEarlierUpgradeIsNotCounted(t *testing.T) {
	root := useRecoveryRoot(t)

	for _, name := range []string{"upgrade-1", "upgrade-2"} {
		if err := os.Mkdir(filepath.Join(upgradeRoot, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(upgradeRoot, "upgrade-2", roleJournalName), []byte("a: b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upgradeRoot, "upgrade-3"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	timedRecovery(t, "upgrade-4", time.Now(), 60, func(*hostupgrade.Journal) {})
	for link, to := range map[string]string{"upgrade-5": "upgrade-4", activePointer: "upgrade-4"} {
		if err := os.Symlink(filepath.Join(upgradeRoot, to), filepath.Join(upgradeRoot, link)); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer
	sayHowLong(cli.Env{Stdout: &out}, root, &hostupgrade.Journal{ControlPlane: true})

	if said := out.String(); strings.Contains(said, "could not be read") || strings.Contains(said, "took") ||
		!strings.Contains(said, "no earlier upgrade kept here recorded it") {
		t.Errorf("said %q", said)
	}
}

func TestAnUpgradeWhoseDirectoryCannotBeOpenedIsUnread(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a directory whatever its mode")
	}

	root := useRecoveryRoot(t)
	dir := filepath.Join(upgradeRoot, "upgrade-1")
	timedRecovery(t, "upgrade-1", time.Now(), 60, func(*hostupgrade.Journal) {})
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	var out bytes.Buffer
	sayHowLong(cli.Env{Stdout: &out}, root, &hostupgrade.Journal{ControlPlane: true})

	if !strings.Contains(out.String(), "1 earlier upgrade(s) here could not be read") {
		t.Errorf("said %q", out.String())
	}
}

// A ROOT THAT CANNOT BE LISTED IS SAID, and is not "no earlier upgrade".
func TestAnUpgradeSaysTheEarlierOnesCouldNotBeRead(t *testing.T) {
	root := useRecoveryRoot(t)
	if err := root.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}

	var out bytes.Buffer
	sayHowLong(cli.Env{Stdout: &out}, root, &hostupgrade.Journal{ControlPlane: true})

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
		"":                  "sayHowLong(env, tx.dir, journal)",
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

// WHAT A REAL UPGRADE WRITES of its host, read while its archive is asked for.
func TestAnUpgradesJournalSaysWhatItsHostRuns(t *testing.T) {
	dir := t.TempDir()
	ledgertest.Seed(t, dir)
	controller := &config.Config{Server: &config.ServerConfig{IdentityDir: dir}}

	size, err := sqliteLedgerBytes(controller)
	if err != nil || size == 0 {
		t.Fatalf("the ledger's size read %d, %v", size, err)
	}

	for name, tc := range map[string]struct {
		cfg    *config.Config
		plane  bool
		ledger int64
	}{
		"a controller": {cfg: controller, plane: true, ledger: size},
		"a node alone": {cfg: &config.Config{}},
	} {
		t.Run(name, func(t *testing.T) {
			withUpgradeRoot(t)

			prev := runningRelease
			runningRelease = func() string { return "v0.16.0" }
			t.Cleanup(func() { runningRelease = prev })

			client, manifest := publishedArchive(t)
			served := client.HTTP.Transport

			var wrote *hostupgrade.Journal
			client.HTTP.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				claimed, err := os.Readlink(activePath())
				if err != nil {
					return nil, err
				}
				if wrote, err = hostupgrade.ReadJournal(claimed); err != nil {
					return nil, err
				}

				return served.RoundTrip(req)
			})

			// NOBODY LISTENS for the acceptance, so nothing is stopped.
			ack := newUpgradeAck(filepath.Join(t.TempDir(), "nobody-listens"))
			if err := actOnResolved(t.Context(), processEnv(), tc.cfg, "", hostUpgradeTarget{generation: 10},
				ack, client, manifest, strings.Repeat("b", 64), heldTxLock(t)); !errors.Is(err, errAcceptanceLost) {
				t.Fatalf("answered %v, want errAcceptanceLost", err)
			}

			if wrote == nil || wrote.ControlPlane != tc.plane || wrote.LedgerBytes != tc.ledger {
				t.Errorf("wrote %+v, want a control plane %v and a ledger of %d", wrote, tc.plane, tc.ledger)
			}
		})
	}
}

// THE CONTROL PLANE'S OWN UNIT IS WHAT StopServer STOPS, once.
func TestTheSystemdHostStopsItsServer(t *testing.T) {
	t.Parallel()

	h := newStopProofHost(t, cleanAfter)
	h.host.cfg = &config.Config{Server: &config.ServerConfig{IdentityDir: t.TempDir()}}
	var said bytes.Buffer
	h.host.env.Stdout = &said

	if err := h.host.StopServer(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.verbs(t); got != "stop" || !strings.Contains(said.String(), "stopped "+serverUnit) {
		t.Errorf("systemctl was asked %q, and it said %q; want one stop of %s", got, said.String(), serverUnit)
	}
}
