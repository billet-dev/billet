package host

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/workspacectl"
)

type homesAnswer struct {
	report ceph.HomesReport
	err    error
}

func (a homesAnswer) Check(context.Context) (ceph.HomesReport, error) { return a.report, a.err }

// homesFSConfig is a control plane's cephfs homes block.
func homesFSConfig() config.CephFSHomesConfig {
	return config.CephFSHomesConfig{FS: "homes", Group: "billet", User: "billet-homes", Size: config.GiB}
}

// withHomesConf is cfg naming a ceph.conf of the test's own, as the control plane's check
// reads it.
func withHomesConf(t *testing.T, cfg config.CephFSHomesConfig) config.CephFSHomesConfig {
	t.Helper()

	cfg.ConfPath = filepath.Join(t.TempDir(), "ceph.conf")
	if err := os.WriteFile(cfg.ConfPath, []byte("[global]\nmon_host = 10.20.0.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	return cfg
}

// homesCephConfig is a node's ceph block that carries its guests to their homes.
func homesCephConfig() *config.CephConfig {
	return &config.CephConfig{User: "billet", ImagePool: "billet-images", CachePool: "billet-cache",
		Homes: &config.CephHomesConfig{PublicNetwork: []string{"10.20.0.0/24"}}}
}

// WHAT THE HOMES CHECK FOUND IS PRINTED EITHER WAY, AND WHAT IT COULD NOT PROVE FAILS
// `billet check`.
func TestTheHomesCheckPrintsWhatItFoundAndFailsWhatItCouldNotProve(t *testing.T) {
	t.Parallel()

	report := ceph.HomesReport{FS: "homes", Group: "billet", DataPools: []string{"cephfs.homes.data"},
		PoolQuota: map[string]int64{"cephfs.homes.data": 0},
		Monitors:  []netip.AddrPort{netip.MustParseAddrPort("10.20.0.5:3300")}}

	var out bytes.Buffer
	env := cli.Env{Stdout: &out, Stderr: &out}

	err := reportCephHomes(t.Context(), env, homesFSConfig(), homesAnswer{report: report,
		err: errors.New("the homes data pool cephfs.homes.data has no quota")})
	if err == nil || !strings.Contains(err.Error(), "no quota") {
		t.Errorf("a pool without a quota passed the check: %v", err)
	}

	for _, want := range []string{"client.billet-homes", "volume homes, group billet", "cephfs.homes.data: NO QUOTA",
		"10.20.0.5:3300"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report does not say %q:\n%s", want, out.String())
		}
	}

	out.Reset()

	report.PoolQuota["cephfs.homes.data"] = 4 << 30
	if err := reportCephHomes(t.Context(), env, homesFSConfig(), homesAnswer{report: report}); err != nil {
		t.Errorf("a proved homes setup failed the check: %v", err)
	}

	if !strings.Contains(out.String(), "quota 4GiB") {
		t.Errorf("the report does not show the quota:\n%s", out.String())
	}
}

// A HOME'S REMOVAL UNAVAILABLE WARNS AND FAILS NOTHING (#1465, #2244): an identity granted its
// caps before removal or guards were still makes and revokes homes, unguarded, and is told the
// command that adds the caps; one whose removal could not be told is said as that.
func TestTheHomesCheckWarnsOfARemovalItCannotMake(t *testing.T) {
	t.Parallel()

	report := ceph.HomesReport{FS: "homes", Group: "billet", PoolQuota: map[string]int64{},
		HostLoss: ceph.HomesHostLoss{Judged: true}}

	for name, c := range map[string]struct {
		removal    error
		says, nots string
	}{
		"available": {nil, "", "WARN"},
		"no cap":    {ceph.ErrRemovalUnavailable, "WARN home removal is unavailable", "could not tell"},
		"not told":  {errors.New("signal: killed"), "WARN could not tell whether a home can be removed", "unavailable"},
	} {
		report.Removal = c.removal

		var out bytes.Buffer

		if err := reportCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, homesFSConfig(),
			homesAnswer{report: report}); err != nil {
			t.Errorf("%s: failed the check: %v", name, err)
		}

		if c.says != "" && (!strings.Contains(out.String(), c.says) || !strings.Contains(out.String(),
			"client.billet-homes")) {
			t.Errorf("%s: the report does not say %q:\n%s", name, c.says, out.String())
		}

		if strings.Contains(out.String(), c.nots) {
			t.Errorf("%s: the report says %q:\n%s", name, c.nots, out.String())
		}

		// AN IDENTITY WITHOUT THE CAPS IS TOLD THE EXACT COMMAND THAT GRANTS THEM (#2244), its output sent nowhere.
		if errors.Is(c.removal, ceph.ErrRemovalUnavailable) {
			mon, mgr := ceph.ProvisioningCaps("homes", "billet")
			user := homesFSConfig().User

			if want := "ceph auth caps client." + user + " mon '" + mon + "' mgr '" + mgr + "' > /dev/null"; !strings.Contains(
				out.String(), want) || !strings.Contains(out.String(), "made without their guard") {
				t.Errorf("%s: the report does not name the command that grants the caps, %q:\n%s", name, want,
					out.String())
			}
		}
	}
}

// A HOMES BLOCK THE CLIENT CANNOT USE FAILS THE CHECK, naming the block; and a keyring this
// account cannot read is said as that, not as a cluster's refusal.
func TestTheHomesCheckRefusesABlockItCannotUse(t *testing.T) {
	stubCluster(t, "mimic")

	cfg := homesFSConfig()
	cfg.User = "admin"

	var out bytes.Buffer

	err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "never the administrator") {
		t.Errorf("an administrator's identity passed: %v", err)
	}

	cfg = withHomesConf(t, homesFSConfig())
	cfg.KeyringPath = filepath.Join(t.TempDir(), "absent.keyring")

	err = checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "keyring cannot be read by this account") {
		t.Errorf("a keyring that is not there passed: %v", err)
	}

	// THE CONF THE CONTROL PLANE WOULD PIN, read as it reads it: one this account cannot read
	// would stop the controller's start, so the check fails on it before asking the cluster.
	cfg = homesFSConfig()
	cfg.ConfPath = filepath.Join(t.TempDir(), "absent.conf")

	err = checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg)
	if err == nil || !strings.Contains(err.Error(), "ceph.conf cannot be read by this account") {
		t.Errorf("a conf that is not there passed: %v", err)
	}
}

// THE CONTROL PLANE'S CHECK ASKS THE CLUSTER, THROUGH THE REAL CLIENT AND THE REPORT: the
// stub cluster answers no CephFS volume, which the homes check reports and fails on.
func TestTheControlPlanesHomesCheckAsksTheCluster(t *testing.T) {
	stubCluster(t, "mimic")

	var out bytes.Buffer

	err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, withHomesConf(t, homesFSConfig()))
	if err == nil || !strings.Contains(err.Error(), "cannot prove a credential home") {
		t.Fatalf("the homes check passed a cluster with no homes volume: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "homes    client.billet-homes -> volume homes, group billet") {
		t.Errorf("the homes report was not printed:\n%s", out.String())
	}
}

// A NODE'S CLUSTER CHECK SAYS ITS HOMES' REACH AND PROVES NO PROVISIONING (#1157): the
// node holds no identity that provisions a home.
func TestTheNodesClusterCheckSaysItsHomesReachAlone(t *testing.T) {
	stubCluster(t, "mimic")

	cfg := homesCephConfig()
	cfg.User = config.DefaultCephUser

	var out bytes.Buffer

	env := cli.Env{Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

	if err := checkCephCluster(t.Context(), env, cfg, 0); err != nil {
		t.Fatalf("a node carrying homes failed its cluster check: %v\n%s", err, out.String())
	}

	if !strings.Contains(out.String(), "reaches [10.20.0.0/24]; the control plane provisions every home") {
		t.Errorf("the node's homes reach was not printed:\n%s", out.String())
	}

	if strings.Contains(out.String(), "client.billet-homes") {
		t.Errorf("a node's check asked about a provisioning identity:\n%s", out.String())
	}
}

type owedAnswer struct {
	n   int64
	err error
}

func (a owedAnswer) OwedComputeHomes(context.Context) (int64, error) { return a.n, a.err }

// THE KEYS OWED THEIR REVOCATION ARE SAID, AND A LEDGER THAT CANNOT SAY IS SAID TOO; none
// owed says nothing.
func TestTheCheckSaysTheHomeKeysOwedTheirRevocation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		a    owedAnswer
		want string
	}{
		{"two owed", owedAnswer{n: 2}, "2 home keys owed their revocation"},
		{"a ledger that cannot say", owedAnswer{err: errors.New("locked")}, "could not read the home keys owed"},
		{"none owed", owedAnswer{}, ""},
	} {
		var out bytes.Buffer

		reportOwedHomeKeys(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, tc.a, false)

		if (tc.want == "" && out.Len() != 0) || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), tc.want)
		}

		// ON CEPHFS NONE IS SAID, and only when the ledger said none.
		out.Reset()
		reportOwedHomeKeys(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, tc.a, true)

		if !strings.Contains(out.String(), tc.want) ||
			strings.Contains(out.String(), "no home key is owed its revocation") != (tc.want == "") {
			t.Errorf("%s: on cephfs the check said %q", tc.name, out.String())
		}
	}
}

// THE CONTROL PLANE'S CHECK ASKS THE HOMES' CLUSTER AND SAYS THE KEYS OWED (#1157, #1214):
// neither call can be driven from a check that opens a ledger and reaches a cluster, so the
// call sites are held here, the cluster's skipped on a maintenance probe.
func TestTheControlPlanesCheckAsksAboutCephFSHomes(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatalf("read check.go: %v", err)
	}

	for _, call := range []string{
		"case skipNetworkProbes:\n\t\t\tfmt.Fprintln(env.Stdout, \"homes    the cephfs homes' cluster is not asked during maintenance\")",
		"if err := checkCephHomes(ctx, env, *cfg.Server.Workspaces.Homes.CephFS); err != nil {\n\t\t\t\treturn report, err",
		"reportOwedHomeKeys(ctx, env, a, cfg.HomesBackend() == config.HomesCephFS)",
		"keys, err := app.ReportHomeKeys(ctx, cfg, a, db)\n\t\t\treportHomeKeys(env, cfg.Server.Workspaces.Homes.CephFS, keys, err)\n\n" +
			"\t\t\t// BUT ANOTHER DEPLOYMENT'S MARKER PUT THERE SINCE IS NOT.\n" +
			"\t\t\tif errors.Is(err, workspacectl.ErrAnotherDeployment) {\n" +
			"\t\t\t\treturn report, fmt.Errorf(\"server.workspaces.homes.cephfs: %w\", err)",
		"marked, err := app.HomesVolumeMarked(ctx, cfg)\n\t\t\tif err != nil {\n\t\t\t\treturn report, ",
		"reportHomesVolume(env, cfg.Server.Workspaces.Homes.CephFS, marked)",
	} {
		if strings.Count(string(body), call) != 1 {
			t.Errorf("check.go does not hold exactly once:\n%s", call)
		}
	}

	// THE OWED KEYS ARE SAID BEFORE EITHER STORE IS ASKED, each of which returns early on what
	// it could not prove: a store this host cannot reach is when the count matters most.
	owed := bytes.Index(body, []byte("reportOwedHomeKeys(ctx, env, a, cfg.HomesBackend() == config.HomesCephFS)"))
	for _, probe := range []string{"checkEFSHomes(ctx, env, cfg, a, skipNetworkProbes)", "checkCephHomes(ctx, env, "} {
		if at := bytes.Index(body, []byte(probe)); owed < 0 || at < 0 || owed > at {
			t.Errorf("check.go says the owed keys at %d, after %s at %d", owed, probe, at)
		}
	}
}

// THE CONTROL PLANE'S HOMES CHECK ASKS THE CLUSTER THROUGH ONE SNAPSHOT OF ITS CONF, as the
// controller does: every command names the same private copy, never the operator's file, so a
// conf replaced while the check runs cannot join two clusters' answers in one report.
func TestTheHomesCheckAsksThroughOneSnapshotOfTheConf(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "confs")

	// THE STUB NOTES THE CONF EACH COMMAND NAMES, AND WHAT IT HOLDS, and answers every command
	// with the homes volume, so the check goes on asking past its first question and fails
	// only on what the rest could not prove.
	stub := "#!/bin/sh\nnext=\nfor a in \"$@\"; do\n" +
		"  if [ \"$next\" = 1 ]; then printf '%s %s\\n' \"$a\" \"$(/usr/bin/head -n 1 \"$a\")\" >> " + log + "; next=; fi\n" +
		"  if [ \"$a\" = --conf ]; then next=1; fi\n" +
		"done\n" +
		// THE MONITOR MAP AN OPERATION IS BOUND TO ONE CLUSTER BY (#2369), answered whole.
		"case \"$*\" in *\"mon dump\"*) echo '{\"fsid\":\"3ca15a40-d93c-4e23-8289-ff75d0d39b85\",\"mons\":" +
		"[{\"name\":\"a\",\"public_addrs\":{\"addrvec\":[{\"type\":\"v2\",\"addr\":\"10.20.0.5:3300\"}]}}]}'; exit 0 ;; esac\n" +
		"echo '[{\"name\":\"homes\",\"metadata_pool\":\"homes.meta\",\"data_pools\":[\"homes.data\"]}]'\n"
	if err := forkSafeWriteFile(filepath.Join(dir, "ceph"), []byte(stub), 0o700); err != nil {
		t.Fatalf("write the ceph stub: %v", err)
	}

	t.Setenv("PATH", dir)

	cfg := withHomesConf(t, homesFSConfig())

	var out bytes.Buffer
	if err := checkCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, cfg); err == nil {
		t.Fatalf("a cluster that answers every question with a volume list passed:\n%s", out.String())
	} else if !strings.Contains(err.Error(), "cannot prove a credential home") {
		t.Fatalf("the check failed before the cluster's answers were judged: %v", err)
	}

	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("no command named a conf: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("the check asked %d commands, want several to compare: %q", len(lines), raw)
	}

	first := strings.Fields(lines[0])[0]

	for _, line := range lines {
		path, held, _ := strings.Cut(line, " ")
		if path != first || path == cfg.ConfPath || held != "[global]" {
			t.Errorf("a command named %s holding %q; want every command to name one copy, not %s, of the conf",
				path, held, cfg.ConfPath)
		}
	}

	if _, err := os.Stat(first); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the check left its copy of the conf at %s: %v", first, err)
	}
}

// THE KEYS THE LEDGER DOES NOT ACCOUNT FOR ARE NAMED, EACH KIND WITH WHAT BECOMES OF IT (#1279): a home not
// proved this deployment's by its name and count, with the page that revokes by hand.
func TestTheHomesCheckNamesTheKeysTheLedgerDoesNotHold(t *testing.T) {
	t.Parallel()

	cfg := homesFSConfig()

	for _, tc := range []struct {
		name string
		r    app.HomeKeysReport
		err  error
		want []string
	}{
		{"unproved", app.HomeKeysReport{Unproved: []app.UnprovedHome{{Name: "habc", Keys: 3}}}, nil,
			[]string{"1 homes with keys are not proved this deployment's", "habc: 3 keys", "After a ledger restore",
				"billet revokes none"}},
		{"forgotten", app.HomeKeysReport{Forgotten: []string{"e1"}}, nil, []string{"a restored ledger forgot", "e1"}},
		{"uncertain", app.HomeKeysReport{Uncertain: []string{"e2"}}, nil, []string{"none is revoked", "e2"}},
		{"foreign", app.HomeKeysReport{Foreign: []string{"admin-made"}}, nil,
			[]string{"made outside billet", "admin-made"}},
		{"unread", app.HomeKeysReport{Unread: []string{"hx: timed out"}, Unasked: 4}, nil,
			[]string{"hx: timed out", "4 homes' keys were not asked for"}},
		{"many", app.HomeKeysReport{Foreign: make([]string, maxHomeKeysNamed+2)}, nil, []string{"and 2 more"}},
		{"no caps", app.HomeKeysReport{}, workspacectl.ErrHomeKeysUnlistable,
			[]string{"fs subvolume authorized_list", "> /dev/null"}},
		{"no answer", app.HomeKeysReport{}, errors.New("timed out"), []string{"could not tell", "timed out"}},
		{"nothing", app.HomeKeysReport{}, nil, nil},
	} {
		var out bytes.Buffer

		reportHomeKeys(cli.Env{Stdout: &out, Stderr: &out}, &cfg, tc.r, tc.err)

		if len(tc.want) == 0 && out.Len() != 0 {
			t.Errorf("%s: the check said %q, want nothing", tc.name, out.String())
		}

		for _, want := range tc.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), want)
			}
		}
	}
}

// WHAT LOSING A HOST WOULD DO TO THE HOMES WARNS AND FAILS NOTHING (#1156), and a judgement that was never made
// is said as that, never as homes that outlive a host.
func TestTheHomesCheckWarnsOfWhatLosingAHostWouldDo(t *testing.T) {
	t.Parallel()

	pools := []ceph.HomesPoolCopies{{Name: "cephfs.homes.data", Size: 3, MinSize: 2, Apart: "host"}}

	for name, c := range map[string]struct {
		loss ceph.HomesHostLoss
		says []string
		nots []string
	}{
		"outlived": {ceph.HomesHostLoss{Judged: true, Pools: pools},
			[]string{"pool cephfs.homes.data: size 3, min_size 2, copies each on another host",
				"no copy of a home outside this cluster"}, []string{"WARN"}},
		"lost": {ceph.HomesHostLoss{Judged: true, Pools: pools, Lost: []string{"the pool x keeps one copy"}},
			[]string{"WARN losing one host could lose homes for good: the pool x keeps one copy"}, []string{"stop homes"}},
		"stopped": {ceph.HomesHostLoss{Judged: true, Pools: pools, Stopped: []string{"h1 runs the only manager"}},
			[]string{"WARN losing one host could stop homes until it is back: h1 runs the only manager"},
			[]string{"for good"}},
		"unread": {ceph.HomesHostLoss{Judged: true, Unread: errors.New("EACCES")},
			[]string{"WARN could not tell all of what losing a host would do to the homes: EACCES"}, []string{"for good"}},
		"not judged": {ceph.HomesHostLoss{}, []string{"WARN could not tell what losing a host would do"}, []string{"for good"}},
	} {
		var out bytes.Buffer

		if err := reportCephHomes(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, homesFSConfig(),
			homesAnswer{report: ceph.HomesReport{FS: "homes", Group: "billet", HostLoss: c.loss}}); err != nil {
			t.Errorf("%s: failed the check: %v", name, err)
		}

		for _, want := range c.says {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: the report does not say %q:\n%s", name, want, out.String())
			}
		}

		for _, not := range c.nots {
			if strings.Contains(out.String(), not) {
				t.Errorf("%s: the report says %q:\n%s", name, not, out.String())
			}
		}
	}
}

// A VOLUME NO DEPLOYMENT HAS MARKED IS SAID, and a marked one is not (#2436).
func TestTheHomesCheckSaysAVolumeIsNotMarked(t *testing.T) {
	t.Parallel()

	cfg := homesFSConfig()

	for marked, want := range map[bool]string{true: "", false: "volume homes, group billet is not marked"} {
		var out bytes.Buffer

		reportHomesVolume(cli.Env{Stdout: &out, Stderr: &out}, &cfg, marked)

		if (want == "" && out.Len() != 0) || !strings.Contains(out.String(), want) {
			t.Errorf("marked %v: the check said %q, want %q", marked, out.String(), want)
		}
	}
}
