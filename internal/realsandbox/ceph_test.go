package realsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

const (
	prodFSID      = "11111111-2222-3333-4444-555555555555"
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

	writeConf(t, defaultConf, prodFSID)
	writeConf(t, hostConf, prodFSID)
	writeConf(t, throwaway, throwawayFSID)
	writeConf(t, copied, strings.ToUpper(prodFSID))
	writeConf(t, noFSID, "")

	if err := os.Symlink(hostConf, linked); err != nil {
		t.Fatal(err)
	}

	host := &config.CephConfig{ConfPath: hostConf, ImagePool: "site-images", CachePool: "site-cache"}
	withHost, noHost := productionOf(host, defaultConf), productionOf(nil, defaultConf)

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
		{name: "the host's node's pool", cfg: pools(throwaway, "r4images", "site-cache"), prod: withHost,
			says: "BILLET_TEST_CACHE_POOL=site-cache is a production pool's name"},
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
		{name: "a conf naming no fsid", cfg: pools(noFSID, "r4images", "r4cache"), prod: noHost,
			says: "names no fsid in its [global] section"},
		{name: "a conf that is not there", cfg: pools(filepath.Join(dir, "absent.conf"), "r4images", "r4cache"),
			prod: noHost, says: "which cluster it reaches could not be told"},
		{name: "a production conf naming no fsid", cfg: pools(throwaway, "r4images", "r4cache"),
			prod: production{confs: []string{noFSID}}, says: "the production ceph.conf " + noFSID + " names no fsid"},
		{name: "a production conf that is not there", cfg: pools(throwaway, "r4images", "r4cache"),
			prod: production{confs: []string{filepath.Join(dir, "gone.conf")}}},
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

	p := productionOf(&config.CephConfig{ConfPath: "/etc/ceph/site.conf", CachePool: "site-cache"}, "/d.conf")
	if strings.Join(p.pools, ",") != "billet-images,billet-cache,site-cache" {
		t.Errorf("pools %q", p.pools)
	}

	if strings.Join(p.confs, ",") != "/d.conf,/etc/ceph/site.conf" {
		t.Errorf("confs %q", p.confs)
	}

	if p := productionOf(nil, "/d.conf"); strings.Join(p.pools, ",") != "billet-images,billet-cache" ||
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

	if host, err := readHostCeph(filepath.Join(dir, "absent.yaml")); err != nil || host != nil {
		t.Errorf("no configuration: %+v, %v; want nothing named", host, err)
	}

	unreadable := filepath.Join(dir, "dir.yaml")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := readHostCeph(unreadable); err == nil {
		t.Error("a configuration that cannot be read was answered")
	}

	broken := filepath.Join(dir, "broken.yaml")
	if err := os.WriteFile(broken, []byte("node: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := readHostCeph(broken); err == nil {
		t.Error("a configuration that does not parse was answered")
	}

	named := filepath.Join(dir, "billet.yaml")
	if err := os.WriteFile(named, []byte("node:\n  ceph:\n    conf_path: /etc/ceph/site.conf\n"+
		"    image_pool: site-images\n    cache_pool: site-cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	host, err := readHostCeph(named)
	if err != nil {
		t.Fatal(err)
	}

	if host == nil || host.ConfPath != "/etc/ceph/site.conf" || host.ImagePool != "site-images" ||
		host.CachePool != "site-cache" {
		t.Errorf("the host's node.ceph read as %+v", host)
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
