package realsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

const (
	prodFSID      = "1a2b3c4d-5e6f-4a1b-8c2d-3e4f5a6b7c8d"
	throwawayFSID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
)

// writeConf writes a ceph.conf at path naming fsid in [global] ("" for none).
func writeConf(t *testing.T, path, fsid string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	body := "[global]\n\tmon_host = 10.0.0.1\n"
	if fsid != "" {
		body = "# minimal ceph.conf\n[global]\n\tfsid = " + fsid + "\n\tmon_host = 10.0.0.1\n"
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A REAL TEST NEVER WRITES TO PRODUCTION'S CEPH (#1701): a pool billet's deployments name or
// this host's node names, on any cluster; this host's node's ceph.conf or Ceph's default, by
// any path; and a cluster whose fsid a production ceph.conf names, or whose fsid could not be
// told, are refused. A throwaway cluster's own pools are answered.
func TestARealTestIsRefusedProductionsCeph(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	defaultConf := filepath.Join(dir, "etc", "ceph.conf")
	hostConf := filepath.Join(dir, "prod", "ceph.conf")
	throwaway := filepath.Join(dir, "r4", "ceph.conf")
	copied := filepath.Join(dir, "copied.conf")
	linked := filepath.Join(dir, "linked.conf")
	noFSID := filepath.Join(dir, "nofsid.conf")
	absent := filepath.Join(dir, "absent.conf")
	gone := filepath.Join(dir, "gone.conf")
	unreadable := filepath.Join(dir, "unreadable.conf")

	writeConf(t, defaultConf, prodFSID)
	writeConf(t, hostConf, prodFSID)
	writeConf(t, throwaway, throwawayFSID)
	writeConf(t, copied, strings.ToUpper(prodFSID))
	writeConf(t, noFSID, "")

	if err := os.Symlink(hostConf, linked); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}

	host := hostCeph{node: &config.CephConfig{ConfPath: hostConf, ImagePool: "site-images", CachePool: "site-cache"}}
	withHost, noHost := productionOf(host, defaultConf), productionOf(hostCeph{}, defaultConf)

	pools := func(conf, images, cache string) config.CephConfig {
		return config.CephConfig{ConfPath: conf, ImagePool: images, CachePool: cache}
	}

	for _, tc := range []struct {
		name string
		cfg  config.CephConfig
		prod production
		says string
	}{
		{name: "a throwaway cluster's own pools", cfg: pools(throwaway, "r4images", "r4cache"), prod: withHost},
		{name: "a throwaway cluster's own pools on a host with no node",
			cfg: pools(throwaway, "r4images", "r4cache"), prod: noHost},
		{name: "billet's image pool's name on a throwaway cluster", cfg: pools(throwaway, "billet-images", "r4cache"),
			prod: noHost, says: "BILLET_TEST_IMAGE_POOL=billet-images is a production pool's name"},
		{name: "billet's cache pool's name", cfg: pools(throwaway, "r4images", "billet-cache"), prod: noHost,
			says: "BILLET_TEST_CACHE_POOL=billet-cache is a production pool's name"},
		{name: "the host's node's cache pool", cfg: pools(throwaway, "r4images", "site-cache"), prod: withHost,
			says: "BILLET_TEST_CACHE_POOL=site-cache is a production pool's name"},
		{name: "the host's node's image pool", cfg: pools(throwaway, "site-images", "r4cache"), prod: withHost,
			says: "BILLET_TEST_IMAGE_POOL=site-images is a production pool's name"},
		{name: "Ceph's default cluster, unnamed", cfg: pools("", "r4images", "r4cache"), prod: noHost,
			says: "BILLET_TEST_CEPH_CONF is not set, so Ceph's default ceph.conf (/etc/ceph/ceph.conf)"},
		{name: "the host's node's cluster", cfg: pools(hostConf, "r4images", "r4cache"), prod: withHost,
			says: "reaches this host's production Ceph cluster (" + hostConf + ")"},
		{name: "the host's node's cluster by a link", cfg: pools(linked, "r4images", "r4cache"), prod: withHost,
			says: "reaches this host's production Ceph cluster (" + hostConf + ")"},
		{name: "production's cluster by a copied conf", cfg: pools(copied, "r4images", "r4cache"), prod: withHost,
			says: "names the fsid " + prodFSID + ", the production cluster"},
		{name: "production's cluster by a copied conf, the host's node naming none", cfg: pools(copied, "r4images",
			"r4cache"), prod: noHost, says: "names the fsid " + prodFSID + ", the production cluster " + defaultConf},
		{name: "a relative conf", cfg: pools("r4/ceph.conf", "r4images", "r4cache"), prod: noHost,
			says: `BILLET_TEST_CEPH_CONF="r4/ceph.conf" is not an absolute path`},
		{name: "a conf naming no fsid", cfg: pools(noFSID, "r4images", "r4cache"), prod: noHost,
			says: "names no fsid in its [global] section"},
		{name: "a conf that is not there", cfg: pools(absent, "r4images", "r4cache"), prod: noHost,
			says: `BILLET_TEST_CEPH_CONF="` + absent + `": which cluster it reaches could not be told: open`},
		{name: "a production conf naming no fsid", cfg: pools(throwaway, "r4images", "r4cache"),
			prod: production{confs: []string{noFSID}}, says: "the production ceph.conf " + noFSID + " names no fsid"},
		{name: "a production conf that is not there", cfg: pools(throwaway, "r4images", "r4cache"),
			prod: production{confs: []string{gone}}},
		{name: "production's cluster by a copied conf, the first production conf not there",
			cfg: pools(copied, "r4images", "r4cache"), prod: production{confs: []string{gone, hostConf}},
			says: "names the fsid " + prodFSID + ", the production cluster " + hostConf},
		{name: "a production conf that cannot be read", cfg: pools(throwaway, "r4images", "r4cache"),
			prod: production{confs: []string{gone, unreadable}},
			says: "the production ceph.conf " + unreadable + " could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := refuseProduction(tc.cfg, TestCeph, tc.prod, os.Stat, confFSID)

			switch {
			case tc.says == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.says != "" && err == nil:
				t.Errorf("answered, want it refused saying %q", tc.says)
			case tc.says != "" && !strings.Contains(err.Error(), tc.says):
				t.Errorf("refused %q, want it saying %q", err, tc.says)
			}
		})
	}
}

// THE PRODUCTION'S POOLS AND CONFS are billet's own names and Ceph's default, with what the
// host's node names when it names any.
func TestProductionIsBilletsNamesAndTheHostsNode(t *testing.T) {
	t.Parallel()

	p := productionOf(hostCeph{node: &config.CephConfig{ConfPath: "/etc/ceph/site.conf", CachePool: "site-cache"},
		homesConf: "/etc/ceph/homes.conf"}, "/d.conf")
	if strings.Join(p.pools, ",") != "billet-images,billet-cache,site-cache" {
		t.Errorf("pools %q", p.pools)
	}

	if strings.Join(p.confs, ",") != "/d.conf,/etc/ceph/site.conf,/etc/ceph/homes.conf" {
		t.Errorf("confs %q", p.confs)
	}

	if p := productionOf(hostCeph{}, "/d.conf"); strings.Join(p.pools, ",") != "billet-images,billet-cache" ||
		strings.Join(p.confs, ",") != "/d.conf" {
		t.Errorf("no host: %+v", p)
	}
}

// A CEPH.CONF'S FSID IS ITS [global] SECTION'S, spelled as Ceph reads it, up to a comment;
// another section's is not, a key Ceph would not read is not, and none is "".
func TestAConfsFSIDIsItsGlobalSections(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	for body, want := range map[string]string{
		"[global]\nfsid = " + prodFSID + "\n":                           prodFSID,
		"fsid=" + prodFSID + "\n[client]\n":                             prodFSID,
		"[global]\n  fsid = " + strings.ToUpper(prodFSID) + " # mine\n": prodFSID,
		"[global]\nFSID = " + prodFSID + "\n":                           "",
		"[client]\nfsid = " + prodFSID + "\n[global]\nmon_host = x\n":   "",
		"[global]\n# fsid = " + prodFSID + "\n":                         "",
		"[global]\nmon_host = 10.0.0.1\n":                               "",
	} {
		path := filepath.Join(dir, "c.conf")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		got, err := confFSID(path)
		if err != nil || got != want {
			t.Errorf("%q: fsid %q, %v; want %q", body, got, err, want)
		}
	}
}

// THE HOST'S CONFIGURATION IS READ OR COULD NOT TELL: a host with none names nothing more,
// and one that cannot be read or parsed is never taken as naming nothing.
func TestTheHostsCephIsReadOrCouldNotTell(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if host, err := readHostCeph(filepath.Join(dir, "absent.yaml")); err != nil || host != (hostCeph{}) {
		t.Errorf("no configuration: %+v, %v; want nothing named", host, err)
	}

	unreadable := filepath.Join(dir, "dir.yaml")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := readHostCeph(unreadable); err == nil || !strings.Contains(err.Error(), "read "+unreadable) {
		t.Errorf("a configuration that cannot be read: %v, want it refused as unread", err)
	}

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte("node: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := readHostCeph(broken); err == nil {
		t.Error("a configuration that does not parse was answered")
	}

	noNode := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(noNode, []byte("tiers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if host, err := readHostCeph(noNode); err != nil || host != (hostCeph{}) {
		t.Errorf("a configuration naming no node.ceph: %+v, %v; want nothing named", host, err)
	}

	named := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(named, []byte("node:\n  ceph:\n    conf_path: /etc/ceph/site.conf\n"+
		"    image_pool: site-images\n    cache_pool: site-cache\n"+
		"server:\n  workspaces:\n    homes:\n      cephfs:\n        conf_path: /etc/ceph/homes.conf\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := readHostCeph(named)
	if err != nil {
		t.Fatal(err)
	}

	if host.node == nil || host.node.ConfPath != "/etc/ceph/site.conf" || host.node.ImagePool != "site-images" ||
		host.node.CachePool != "site-cache" {
		t.Errorf("the host's node.ceph read as %+v", host.node)
	}

	if host.homesConf != "/etc/ceph/homes.conf" {
		t.Errorf("the host's homes conf read as %q", host.homesConf)
	}
}

// THE CLUSTER'S OPTIONS ARE EACH GIVEN ONCE, only where named, in the shapes realsandbox's
// rbd grammar reads.
func TestCephArgsReachTheTestsCluster(t *testing.T) {
	t.Parallel()

	cfg := config.CephConfig{ConfPath: "/var/tmp/r4/ceph.conf", KeyringPath: "/var/tmp/r4/k", User: "admin",
		ImagePool: "r4images", CachePool: "r4cache"}

	args := append(CephArgs(cfg), "ls", "r4cache")
	if got := strings.Join(args, " "); got != "--conf /var/tmp/r4/ceph.conf --keyring /var/tmp/r4/k --id admin ls r4cache" {
		t.Errorf("CephArgs: %s", got)
	}

	if call := parseRBDCall(args); !call.understood || call.conf != cfg.ConfPath {
		t.Errorf("%q is not read as a call on %s: %+v", args, cfg.ConfPath, call)
	}

	if got := CephArgs(config.CephConfig{User: "billet"}); strings.Join(got, " ") != "--id billet" {
		t.Errorf("CephArgs of a user alone: %q", got)
	}
}

var errUnread = errors.New("unread")

// A PATH STAT CANNOT READ IS JUDGED BY ITS NAME ALONE, never taken as another's.
func TestAConfStatCannotReadIsJudgedByName(t *testing.T) {
	t.Parallel()

	failing := func(string) (os.FileInfo, error) { return nil, errUnread }

	if sameConf("/var/tmp/r4/ceph.conf", "/etc/ceph/ceph.conf", failing) {
		t.Error("two paths stat could not read were judged one")
	}

	if !sameConf("/etc/ceph//ceph.conf", "/etc/ceph/ceph.conf", failing) {
		t.Error("one path, spelled twice, was judged two")
	}
}

// CEPH'S DECISION FROM THE ENVIRONMENT AND THE HOST (#1701): a cluster with no pool named is
// answered unjudged, for its caller to skip; one with a pool named is judged, through the
// host's own node.ceph, unless the override says it may write anywhere; and a host whose
// configuration could not be read refuses it.
func TestCephDecidesFromTheEnvironmentAndTheHost(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	defaultConf := filepath.Join(dir, "etc", "ceph.conf")
	throwaway := filepath.Join(dir, "r4", "ceph.conf")

	writeConf(t, defaultConf, prodFSID)
	writeConf(t, throwaway, throwawayFSID)

	hostNamed := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(hostNamed, []byte("node:\n  ceph:\n    image_pool: site-images\n"+
		"    cache_pool: site-cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hostUnreadable := filepath.Join(dir, "unreadable.yaml")
	if err := os.Mkdir(hostUnreadable, 0o700); err != nil {
		t.Fatal(err)
	}

	hostAbsent := filepath.Join(dir, "absent.yaml")

	env := func(vars map[string]string) func(string) string {
		return func(name string) string { return vars[name] }
	}

	ours := map[string]string{TestCeph.Conf: throwaway, TestCeph.ImagePool: "r4images",
		TestCeph.CachePool: "r4cache", TestCeph.User: "admin"}

	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range ours {
			m[k] = v
		}

		for k, v := range extra {
			m[k] = v
		}

		return m
	}

	for _, tc := range []struct {
		name       string
		vars       CephVars
		env        map[string]string
		host       string
		overridden bool
		live       func(config.CephConfig) (string, error)
		says       string
	}{
		{name: "nothing named, unjudged", vars: TestCeph, env: map[string]string{}, host: hostUnreadable},
		{name: "a conf alone is judged", vars: HomesCeph, env: map[string]string{HomesCeph.Conf: defaultConf},
			host: hostAbsent, says: "reaches this host's production Ceph cluster (" + defaultConf + ")"},
		{name: "a homes cluster", vars: HomesCeph, env: map[string]string{HomesCeph.Conf: throwaway}, host: hostAbsent},
		{name: "a throwaway cluster", vars: TestCeph, env: ours, host: hostAbsent},
		{name: "a throwaway cluster on a host whose node names its own", vars: TestCeph, env: ours, host: hostNamed},
		{name: "one pool named is judged", vars: CompactionCeph,
			env:  map[string]string{CompactionCeph.Conf: throwaway, CompactionCeph.CachePool: "billet-cache"},
			host: hostAbsent, says: "BILLET_CEPH_TEST_POOL=billet-cache is a production pool's name"},
		{name: "the host's node's pool", vars: TestCeph, env: with(map[string]string{TestCeph.CachePool: "site-cache"}),
			host: hostNamed, says: "BILLET_TEST_CACHE_POOL=site-cache is a production pool's name"},
		{name: "the default cluster", vars: TestCeph, env: with(map[string]string{TestCeph.Conf: defaultConf}),
			host: hostAbsent, says: "reaches this host's production Ceph cluster (" + defaultConf + ")"},
		{name: "a host that cannot be read", vars: TestCeph, env: ours, host: hostUnreadable,
			says: "could not tell which Ceph cluster and pools this host's node uses"},
		{name: "the override", vars: TestCeph,
			env:  with(map[string]string{TestCeph.CachePool: "billet-cache", CephProductionOverride: "1"}),
			host: hostUnreadable, overridden: true},
		{name: "a cluster that answers production's fsid", vars: TestCeph, env: ours, host: hostAbsent,
			live: func(config.CephConfig) (string, error) { return prodFSID, nil },
			says: "answers the fsid " + prodFSID + ", not the " + throwawayFSID + " its conf names"},
		{name: "a cluster that does not answer", vars: TestCeph, env: ours, host: hostAbsent,
			live: func(config.CephConfig) (string, error) { return "", errUnread },
			says: "could not be asked its fsid, so whether it is production's could not be told"},
		{name: "CEPH_ARGS set", vars: TestCeph, env: with(map[string]string{"CEPH_ARGS": "--mon_host=x"}),
			host: hostAbsent, says: "CEPH_ARGS is set"},
		{name: "CEPH_CONF set", vars: TestCeph, env: with(map[string]string{"CEPH_CONF": defaultConf}),
			host: hostAbsent, says: "CEPH_CONF is set"},
		{name: "CEPH_KEYRING set", vars: TestCeph, env: with(map[string]string{"CEPH_KEYRING": "/etc/ceph/k"}),
			host: hostAbsent, says: "CEPH_KEYRING is set"},
		{name: "CEPH_CLUSTER set", vars: TestCeph, env: with(map[string]string{"CEPH_CLUSTER": "prod"}),
			host: hostAbsent, says: "CEPH_CLUSTER is set"},
		{name: "an override not 1", vars: TestCeph,
			env:  with(map[string]string{TestCeph.CachePool: "billet-cache", CephProductionOverride: "yes"}),
			host: hostAbsent, says: "BILLET_TEST_CACHE_POOL=billet-cache is a production pool's name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var asked []config.CephConfig

			live := func(c config.CephConfig) (string, error) {
				asked = append(asked, c)
				if tc.live != nil {
					return tc.live(c)
				}

				// AN HONEST CLUSTER answers the fsid its conf names.
				return confFSID(c.ConfPath)
			}

			t.Cleanup(func() {
				// THE CLUSTER ASKED IS THE ONE ANSWERED, as the identity answered, once.
				if tc.says == "" && !tc.overridden && tc.env[tc.vars.Conf] != "" &&
					(len(asked) != 1 || asked[0] != cfgOf(tc.vars, tc.env)) {
					t.Errorf("asked %+v, want once the cluster the environment names", asked)
				}
			})

			cfg, _, overridden, err := cephConfig(tc.vars, env(tc.env), tc.host, defaultConf, live)

			switch {
			case tc.says == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.says != "" && err == nil:
				t.Fatalf("answered %+v, want it refused saying %q", cfg, tc.says)
			case tc.says != "" && !strings.Contains(err.Error(), tc.says):
				t.Fatalf("refused %q, want it saying %q", err, tc.says)
			case tc.says != "":
				return
			}

			if overridden != tc.overridden {
				t.Errorf("overridden %t, want %t", overridden, tc.overridden)
			}

			if cfg.ImagePool != tc.env[tc.vars.ImagePool] || cfg.CachePool != tc.env[tc.vars.CachePool] ||
				cfg.ConfPath != tc.env[tc.vars.Conf] {
				t.Errorf("answered %+v, not what the environment names", cfg)
			}
		})
	}
}

// cfgOf is the cluster env names for vars, as cephConfig reads it.
func cfgOf(vars CephVars, env map[string]string) config.CephConfig {
	get := func(name string) string {
		if name == "" {
			return ""
		}

		return env[name]
	}

	return config.CephConfig{ConfPath: get(vars.Conf), User: get(vars.User), KeyringPath: get(vars.Keyring),
		ImagePool: get(vars.ImagePool), CachePool: get(vars.CachePool)}
}
