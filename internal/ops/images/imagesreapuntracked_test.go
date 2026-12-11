package images

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// AN UNTRACKED REAP SAYS EACH SNAPSHOT IT KEEPS AND WHY, AND EACH IT TAKES WITH ITS
// SIZE; A DRY RUN TAKES NOTHING; the reap is handed the plan it showed, says what the
// replan kept, counts what the store says it removed, and passes the store's error on
// (#1525).
func TestAnUntrackedReapSaysWhatItKeepsAndTakes(t *testing.T) {
	t.Parallel()

	failed := errors.New("rbd: lock rm timed out")
	for _, dryRun := range []bool{true, false} {
		store := &fakeReapStore{untracked: []ceph.UntrackedSnapshot{
			{Name: "g1", ID: 7, Size: 2 << 30},
			{Name: "taken-since", ID: 9, Size: 1 << 20},
			{Name: "cloned", ID: 8, Size: 1 << 30, Reason: "1 clone(s) read it, p/i among them"},
		}, removedUntracked: []string{"g1"}, untrackedErr: failed}

		var out bytes.Buffer
		err := runUntrackedReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, store, &config.Config{},
			"ubuntu-2404-x64", dryRun)

		for _, want := range []string{
			"  keep    cloned  (1 clone(s) read it, p/i among them, 1.0 GiB provisioned)",
			"  remove  g1  (no record names it, nothing clones it; 2.0 GiB provisioned)",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		if dryRun {
			if err != nil || store.called("ReapUntracked") || !strings.Contains(out.String(), "2 untracked snapshot(s) "+
				"would be removed") {
				t.Errorf("the dry run = %v, reaped %t, said:\n%s", err, store.called("ReapUntracked"), out.String())
			}

			continue
		}

		if !errors.Is(err, failed) || len(store.reapedUntracked) != 3 ||
			!strings.Contains(out.String(), "removed 1 untracked snapshot(s)") ||
			!strings.Contains(out.String(), "  kept    taken-since  (planned again under the publish lock") {
			t.Errorf("the reap = %v, was handed %+v and said:\n%s\nwant the plan shown, g1's removal counted, "+
				"taken-since said kept, and the store's error", err, store.reapedUntracked, out.String())
		}
	}
}

// GIVING UP OLD CONTRACTS NAMES EACH GENERATION IT GIVES UP, ITS CONTRACT AND ITS SIZE,
// AND SAYS A NODE SPEAKING THOSE CONTRACTS WILL HAVE NO IMAGE; what goes for any other
// reason is said plainly, and the reap is handed the contract.
func TestGivingUpOldContractsSaysWhatANodeLoses(t *testing.T) {
	t.Parallel()

	for _, dryRun := range []bool{true, false} {
		f := newReapFixture(t)
		f.store.generations = []ceph.Generation{{Name: "g20261204000000"}, {Name: "g20261203000000"},
			{Name: "g20261117000000"}, {Name: "g20261116000000"}, {Name: "g20261115000000"},
			{Name: "g20260821000000"}, {Name: "g20260818000000"}}
		f.store.verified = map[string]bool{"g20261204000000": true, "g20261203000000": true, "g20261117000000": true,
			"g20261116000000": true, "g20260821000000": true, "g20260818000000": true}
		f.store.contracts = map[string]string{"g20261204000000": "10", "g20261203000000": "10",
			"g20261117000000": "10", "g20261116000000": "10", "g20261115000000": "10", "g20260821000000": "9"}
		f.store.sizes = map[string]uint64{"g20260821000000": 4831838208}

		var out bytes.Buffer
		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
			f.kernelDir, ceph.Retention{Keep: 3, ContractsBelow: 10}, 10, "", dryRun)
		if err != nil {
			t.Fatalf("dry run %t: %v", dryRun, err)
		}

		for _, want := range []string{
			"  remove  g20260821000000  (guest contract 9, 4.5 GiB provisioned)",
			"  remove  g20260818000000  (guest contract legacy/unrecorded, size unknown)",
			// PAST --keep, AND UNVERIFIED: plainly.
			"  remove  g20261116000000\n", "  remove  g20261115000000\n",
			"this gives up every image of guest contract(s) 9, legacy/unrecorded: a node that speaks any of them, " +
				"one not yet upgraded or one downgraded, will have no image to boot",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
			}
		}

		// THIS CONFIG OPENS NO LEDGER, so what the nodes speak cannot be proved (#1555): the word
		// covers it, and the reap says so.
		if want := "covered by --no-node-runs-below 10, the operator's word and not a proof: every node"; !strings.Contains(out.String(), want) {
			t.Errorf("dry run %t said:\n%s\nwant %q", dryRun, out.String(), want)
		}

		if strings.Contains(out.String(), "(guest contract 10,") || strings.Contains(out.String(), "contract(s) 10") {
			t.Errorf("dry run %t said the current contract is given up:\n%s", dryRun, out.String())
		}

		if !dryRun && f.store.retention.ContractsBelow != 10 {
			t.Errorf("the reap was handed contracts below %d, want 10", f.store.retention.ContractsBelow)
		}
	}

	// AND AN ORDINARY REAP SAYS NOTHING OF CONTRACTS.
	f := newReapFixture(t)
	f.store.verified = map[string]bool{"g20260101000000": true}
	f.store.contracts = map[string]string{"g20260101000000": "9"}

	var out bytes.Buffer
	if err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
		f.kernelDir, ceph.Retention{Keep: 0}, 0, "", true); err != nil {
		t.Fatalf("runImagesReap: %v", err)
	}
	if strings.Contains(out.String(), "guest contract") || strings.Contains(out.String(), "gives up") {
		t.Errorf("an ordinary reap said:\n%s\nwant nothing of contracts", out.String())
	}
}

// writeReapConfig writes firecrackerNodeConfig, edited by each replacement, where a
// command can load it.
func writeReapConfig(t *testing.T, replacements ...string) string {
	t.Helper()

	body := firecrackerNodeConfig
	for i := 0; i+1 < len(replacements); i += 2 {
		edited := strings.Replace(body, replacements[i], replacements[i+1], 1)
		if edited == body {
			t.Fatalf("the config fixture has drifted: no %q", replacements[i])
		}
		body = edited
	}

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

// THE NEW REAPS ARE ASKED FOR APART, ON A CEPH NODE WHOSE CONFIG NAMES ITS TIERS, AND A
// CONTRACT TO GIVE UP IS ONE FROM 1 TO THE CURRENT: each refused before anything is
// read.
//
// Not parallel: it replaces the package's openReapStore.
func TestTheReapsFlagsAreRefusedBeforeAnythingIsRead(t *testing.T) {
	saved := openReapStore
	t.Cleanup(func() { openReapStore = saved })

	opened := false
	openReapStore = func(*config.Config) (reapStore, error) {
		opened = true

		return &fakeReapStore{}, nil
	}

	current, err := strconv.Atoi(firecracker.GuestContract)
	if err != nil {
		t.Fatalf("the guest contract %q is not a number", firecracker.GuestContract)
	}

	cfgPath := writeReapConfig(t)

	for _, tc := range []struct {
		cfg, args, want string
	}{
		{cfgPath, "--untracked --contracts-below 9", "are separate reaps"},
		{cfgPath, "--untracked --keep 5", "neither --keep nor --kernel-dir means anything to it"},
		{cfgPath, "--untracked --kernel-dir /tmp", "neither --keep nor --kernel-dir means anything to it"},
		{cfgPath, "--contracts-below " + strconv.Itoa(current+1), "is not a contract from 1 to the current " +
			firecracker.GuestContract},
		{cfgPath, "--contracts-below -1", "--contracts-below -1 is not a contract"},
		// THE OPERATOR'S WORD FOR THE SAME N, before anything is removed.
		{cfgPath, "--contracts-below 9 --no-node-runs-below 8", "--no-node-runs-below 8 is not the --contracts-below 9"},
		{cfgPath, "--no-node-runs-below 9", "--no-node-runs-below 9 says nothing without --contracts-below 9"},
		// A PROOF IS THE CONTRACTS' REAP'S (#1710).
		{cfgPath, "--proof /nonexistent/contracts.json", "--proof proves the nodes for --contracts-below"},
	} {
		var out bytes.Buffer
		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
			append([]string{"reap", "--config", tc.cfg}, strings.Fields(tc.args)...))
		if err == nil || !strings.Contains(err.Error(), tc.want) || opened {
			t.Errorf("billet images reap %s = %v (the store opened %t), want %q", tc.args, err, opened, tc.want)
		}
	}
}

// A DOCKER NODE, AND A CONFIG NAMING NO TIER, REFUSE BOTH NEW REAPS, and the ordinary
// reap is let through.
func TestTheNewReapsNeedACephNodeAndItsTiers(t *testing.T) {
	t.Parallel()

	tiers := []config.Tier{{Label: "small"}}
	for name, tc := range map[string]struct {
		cfg            *config.Config
		untracked      bool
		contractsBelow int
		want           string
	}{
		"docker, untracked": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}, Tiers: tiers},
			true, 0, "this is a docker node"},
		"docker, contracts": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}, Tiers: tiers},
			false, 9, "this is a docker node"},
		"no tier": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}, true, 0,
			"this config names no tier"},
		"the ordinary reap": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderDocker}}, false, 0, ""},
		"the current contract": {&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker},
			Tiers: tiers}, false, mustAtoi(t, firecracker.GuestContract), ""},
	} {
		err := checkReapFlags(flag.NewFlagSet("reap", flag.ContinueOnError), tc.cfg, reapFlags{untracked: tc.untracked,
			contractsBelow: tc.contractsBelow, noNodeRunsBelow: tc.contractsBelow})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: checkReapFlags = %v, want %q", name, err, tc.want)
		}
	}
}

// mustAtoi is s as a number, or the test's end.
func mustAtoi(t *testing.T, s string) int {
	t.Helper()

	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("%q is not a number", s)
	}

	return n
}

// THE COMMAND CARRIES ITS FLAGS THROUGH: a dry run of --untracked plans and takes
// nothing and reaps no generation, an --untracked reap is handed the deployment's pins,
// and --contracts-below reaches the reap, at the current contract too.
//
// Not parallel: it replaces the package's openReapStore.
func TestTheReapCommandCarriesItsFlagsThrough(t *testing.T) {
	saved := openReapStore
	t.Cleanup(func() { openReapStore = saved })

	cfgPath := writeReapConfig(t, "image: ubuntu-2404-x64@verified", "image: ubuntu-2404-x64@g1")

	run := func(args ...string) (*fakeReapStore, string, error) {
		store := &fakeReapStore{generations: []ceph.Generation{{Name: "g20260101000000"}}, verified: map[string]bool{},
			contracts: map[string]string{}, kernels: map[string]bool{}, images: []string{"ubuntu-2404-x64"},
			untracked: []ceph.UntrackedSnapshot{{Name: "g1", ID: 7}}, removedUntracked: []string{"g1"}}
		openReapStore = func(*config.Config) (reapStore, error) { return store, nil }

		var out bytes.Buffer
		err := Run(t.Context(), cli.Env{Stdout: &out, Stderr: &out},
			append([]string{"reap", "--config", cfgPath}, args...))

		return store, out.String(), err
	}

	store, out, err := run("--untracked", "--dry-run")
	if err != nil || !store.called("PlanUntracked") || store.called("ReapUntracked") || store.called("Generations") {
		t.Errorf("--untracked --dry-run = %v, calls %v, said:\n%s\nwant a plan alone", err, store.calls, out)
	}

	store, out, err = run("--untracked")
	if err != nil || !store.called("ReapUntracked") || store.called("Generations") ||
		!slices.ContainsFunc(store.pinned, func(p []string) bool { return slices.Contains(p, "ubuntu-2404-x64@g1") }) {
		t.Errorf("--untracked = %v, calls %v, pins %v, said:\n%s\nwant the reap handed the tier's pin", err,
			store.calls, store.pinned, out)
	}

	// A DRY RUN NEEDS NO WORD, AND TAKES NOTHING.
	store, out, err = run("--contracts-below", firecracker.GuestContract, "--dry-run")
	if err != nil || store.called("Reap") {
		t.Errorf("--contracts-below --dry-run = %v, reaped %t, said:\n%s", err, store.called("Reap"), out)
	}

	store, out, err = run("--contracts-below", firecracker.GuestContract, "--no-node-runs-below",
		firecracker.GuestContract, "--kernel-dir", t.TempDir())
	if err != nil || store.retention.ContractsBelow == 0 || strconv.Itoa(store.retention.ContractsBelow) !=
		firecracker.GuestContract {
		t.Errorf("--contracts-below %s = %v, the reap handed %+v, said:\n%s", firecracker.GuestContract, err,
			store.retention, out)
	}
}

// A REMOVAL OF OLD CONTRACTS IS PROVED FROM THE LEDGER (#1555): a Firecracker node still in the
// fleet that said a contract below the one given up refuses it, whatever the operator says;
// one that said none, one not registered now, one decommissioned without proof, one of an
// unknown backend, a ledger listing no Firecracker node and a ledger that cannot be read
// each need the operator's word for that N, and the word for another N covers none; every
// other node is proved, and a node decommissioned on proof or one of a known other backend
// is not asked. A dry run says what a removal would meet and refuses nothing.
func TestARemovalOfOldContractsIsProvedFromTheLedger(t *testing.T) {
	t.Parallel()

	fc, docker := config.ProviderFirecracker, config.ProviderDocker
	proved := []alloc.NodeGuestContract{{Name: "a", Provider: fc, Contract: "10", Live: true},
		{Name: "b", Provider: fc, Contract: "11", Live: true},
		{Name: "gone", Provider: fc, Contract: "3", Decommissioned: true, Released: true},
		{Name: "d", Provider: docker, Live: true}}
	with := func(n alloc.NodeGuestContract) []alloc.NodeGuestContract { return append(slices.Clone(proved), n) }
	unsaid := with(alloc.NodeGuestContract{Name: "old", Provider: fc, Live: true})
	harmed := with(alloc.NodeGuestContract{Name: "late", Provider: fc, Contract: "9"})

	for _, tc := range []struct {
		name    string
		nodes   []alloc.NodeGuestContract
		readErr error
		word    int
		refused string
		said    []string
	}{
		{"every node proved", proved, nil, 0, "", []string{"  proved  a speaks guest contract 10",
			"  proved  b speaks guest contract 11", "every Firecracker node still in the fleet speaks guest contract 10"}},
		{"a node that has not said, without the word", unsaid, nil, 0, "the ledger cannot prove what old speak(s)",
			[]string{"  unsaid  old has not said the guest contract it speaks"}},
		{"a node that has not said, with the word", unsaid, nil, 10, "",
			[]string{"covered by --no-node-runs-below 10, the operator's word and not a proof: old"}},
		{"a node below, with the word", harmed, nil, 10, "late still speak(s) a guest contract below 10",
			[]string{"  below   late speaks guest contract 9"}},
		{"no ledger, without the word", nil, errors.New("no ledger here"), 0, "the ledger cannot prove what every node",
			[]string{"could not read the nodes' guest contracts: no ledger here"}},
		{"no ledger, with the word", nil, errors.New("no ledger here"), 10, "",
			[]string{"covered by --no-node-runs-below 10, the operator's word and not a proof: every node"}},
		{"the word for another N", unsaid, nil, 9, "the ledger cannot prove what old speak(s)", nil},
		{"a node not registered now", with(alloc.NodeGuestContract{Name: "away", Provider: fc, Contract: "10"}), nil, 0,
			"the ledger cannot prove what away speak(s)",
			[]string{"  unsure  away last said guest contract 10 and is not registered now"}},
		{"a node decommissioned by force, below", with(alloc.NodeGuestContract{Name: "forced", Provider: fc,
			Contract: "9", Decommissioned: true}), nil, 0, "the ledger cannot prove what forced speak(s)",
			[]string{"  unsure  forced is decommissioned, and would rejoin at whatever it speaks"}},
		{"a node decommissioned on proof", with(alloc.NodeGuestContract{Name: "retired", Provider: fc,
			Contract: "10", Decommissioned: true}), nil, 0,
			"the ledger cannot prove what retired speak(s)",
			[]string{"  unsure  retired is decommissioned, and would rejoin at whatever it speaks"}},
		{"a ledger whose only Firecracker node was released", proved[2:3], nil, 0,
			"the ledger cannot prove what no Firecracker node listed speak(s)",
			[]string{"  unsure  the ledger lists no Firecracker node still in the fleet"}},
		{"a node of an unknown backend", with(alloc.NodeGuestContract{Name: "odd", Provider: "zfs", Live: true}), nil, 0,
			"the ledger cannot prove what odd speak(s)", []string{"  unsure  odd has a backend billet does not know"}},
		{"a ledger listing no Firecracker node", []alloc.NodeGuestContract{{Name: "d", Provider: docker, Live: true}}, nil,
			0, "the ledger cannot prove what no Firecracker node listed speak(s)",
			[]string{"  unsure  the ledger lists no Firecracker node still in the fleet"}},
	} {
		for _, dryRun := range []bool{false, true} {
			var out bytes.Buffer

			_, err := judgeNodeContracts(cli.Env{Stdout: &out}, tc.nodes, tc.readErr, 10, tc.word, dryRun)

			switch {
			case dryRun && err != nil:
				t.Errorf("%s, dry run: refused %v, want a dry run to refuse nothing", tc.name, err)
			case dryRun && tc.refused != "" && !strings.Contains(out.String(), "a removal would be refused: "+tc.refused):
				t.Errorf("%s, dry run: said\n%s\nwant what a removal would meet", tc.name, out.String())
			case !dryRun && tc.refused == "" && err != nil:
				t.Errorf("%s: refused %v, want the removal let through", tc.name, err)
			case !dryRun && tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Errorf("%s: answered %v, want a refusal saying %q", tc.name, err, tc.refused)
			}

			for _, want := range tc.said {
				if !strings.Contains(out.String(), want) {
					t.Errorf("%s, dry run %t: said\n%s\nwant %q", tc.name, dryRun, out.String(), want)
				}
			}

			if slices.ContainsFunc(tc.nodes, func(n alloc.NodeGuestContract) bool { return n.Name == "gone" }) &&
				!strings.Contains(out.String(), "  gone    gone is a pool host whose order is sealed, released or closed") {
				t.Errorf("%s: said\n%s\nwant the released node said gone", tc.name, out.String())
			}

			if strings.Contains(out.String(), " d ") {
				t.Errorf("%s: asked a docker node:\n%s", tc.name, out.String())
			}
		}
	}
}

// THE REAP ASKS THE LEDGER BEFORE IT REMOVES ANYTHING (#1555): a node still speaking a contract
// below the one given up stops the removal before the store is asked, even with the
// operator's word; a fleet every node of which is proved lets it through without the word;
// and an ordinary reap, which gives no contract up, never reads the ledger.
//
// Not parallel: it replaces the package's nodeContracts.
func TestTheReapAsksTheLedgerBeforeItRemovesAContract(t *testing.T) {
	saved := nodeContracts
	t.Cleanup(func() { nodeContracts = saved })

	var asked int

	reap := func(nodes []alloc.NodeGuestContract, retention ceph.Retention, word int) (*fakeReapStore, string, error) {
		nodeContracts = func(context.Context, *config.Config) ([]alloc.NodeGuestContract, error) {
			asked++

			return nodes, nil
		}

		f := newReapFixture(t)
		f.store.generations = []ceph.Generation{{Name: "g20261204000000"}, {Name: "g20260821000000"}}
		f.store.verified = map[string]bool{"g20261204000000": true, "g20260821000000": true}
		f.store.contracts = map[string]string{"g20261204000000": "10", "g20260821000000": "9"}

		var out bytes.Buffer
		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, f.store, f.cfg, "ubuntu-2404-x64",
			f.kernelDir, retention, word, "", false)

		return f.store, out.String(), err
	}

	fc := config.ProviderFirecracker

	store, out, err := reap([]alloc.NodeGuestContract{{Name: "a", Provider: fc, Contract: "10", Live: true},
		{Name: "late", Provider: fc, Contract: "9"}}, ceph.Retention{Keep: 3, ContractsBelow: 10}, 10)
	if err == nil || !strings.Contains(err.Error(), "late still speak(s) a guest contract below 10") ||
		store.called("Reap") {
		t.Errorf("a reap with a node below = %v, the store reaped %t, said:\n%s\nwant refused before the store "+
			"is asked", err, store.called("Reap"), out)
	}

	store, out, err = reap([]alloc.NodeGuestContract{{Name: "a", Provider: fc, Contract: "10", Live: true}},
		ceph.Retention{Keep: 3, ContractsBelow: 10}, 0)
	if err != nil || !store.called("Reap") || store.retention.ContractsBelow != 10 ||
		!strings.Contains(out, "  proved  a speaks guest contract 10") {
		t.Errorf("a reap with every node proved = %v, the store reaped %t with %+v, said:\n%s\nwant the "+
			"removal without the word", err, store.called("Reap"), store.retention, out)
	}

	before := asked

	if _, out, err = reap(nil, ceph.Retention{Keep: 3}, 0); err != nil || asked != before {
		t.Errorf("an ordinary reap = %v and read the ledger %d times, said:\n%s\nwant no read", err,
			asked-before, out)
	}
}

// A REMOVAL UNDER THE OPERATOR'S WORD SAYS SO ON STANDARD ERROR TOO, at warning (#1555): by hand
// a warning line, and in a unit's journal a line journald records at priority 4; a removal
// every node of which is proved says nothing there.
func TestAWordThatCoveredANodeIsAWarning(t *testing.T) {
	t.Parallel()

	fc := config.ProviderFirecracker
	unsaid := []alloc.NodeGuestContract{{Name: "a", Provider: fc, Contract: "10", Live: true},
		{Name: "old", Provider: fc, Live: true}}
	want := "covered by --no-node-runs-below 10, the operator's word and not a proof: old\n"

	for _, tc := range []struct {
		name, journal, prefix string
	}{
		{"by hand", "", "warning: "},
		{"in a unit", "10:90785504", "<4>billet images reap: "},
	} {
		var out, errs bytes.Buffer

		env := cli.Env{Stdout: &out, Stderr: &errs, Getenv: func(k string) string {
			if k == "JOURNAL_STREAM" {
				return tc.journal
			}

			return ""
		}}
		if _, err := judgeNodeContracts(env, unsaid, nil, 10, 10, false); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if errs.String() != tc.prefix+want {
			t.Errorf("%s: standard error said %q, want %q", tc.name, errs.String(), tc.prefix+want)
		}
	}

	var out, errs bytes.Buffer
	if _, err := judgeNodeContracts(cli.Env{Stdout: &out, Stderr: &errs}, unsaid[:1], nil, 10, 10, false); err != nil ||
		errs.Len() != 0 {
		t.Errorf("a removal every node of which is proved = %v and said on standard error %q, want nothing", err,
			errs.String())
	}

	// A DRY RUN REMOVES NOTHING, SO IT RECORDS NO WORD.
	out.Reset()
	if _, err := judgeNodeContracts(cli.Env{Stdout: &out, Stderr: &errs}, unsaid, nil, 10, 10, true); err != nil ||
		errs.Len() != 0 || !strings.Contains(out.String(), want) {
		t.Errorf("a dry run under the word = %v, said on standard error %q and on its output:\n%s\nwant the word "+
			"said on its output alone", err, errs.String(), out.String())
	}
}
