package realsandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// CephVars names the environment a family of real tests reads the Ceph cluster and pools
// it writes to from (#1701).
type CephVars struct {
	Conf, User, Keyring, ImagePool, CachePool string
}

// The families of real tests' Ceph environment: the e2e, integration and provider tests',
// the Ceph store's and the root pool's own, and the store's compaction test's one pool on
// the store's cluster.
var (
	TestCeph = CephVars{
		Conf: "BILLET_TEST_CEPH_CONF", User: "BILLET_TEST_CEPH_USER", Keyring: "BILLET_TEST_CEPH_KEYRING",
		ImagePool: "BILLET_TEST_IMAGE_POOL", CachePool: "BILLET_TEST_CACHE_POOL",
	}
	StoreCeph = CephVars{
		Conf: "BILLET_CEPH_CONF", User: "BILLET_CEPH_USER", Keyring: "BILLET_CEPH_KEYRING",
		ImagePool: "BILLET_CEPH_IMAGE_POOL", CachePool: "BILLET_CEPH_CACHE_POOL",
	}
	CompactionCeph = CephVars{Conf: "BILLET_CEPH_CONF", CachePool: "BILLET_CEPH_TEST_POOL"}
)

// CephProductionOverride, set to 1, is the one way a real test writes to production's
// cluster or pool names; anything else is refused before the test makes anything.
const CephProductionOverride = "BILLET_TEST_CEPH_PRODUCTION"

// HostConfig is where a host keeps the billet configuration whose node.ceph names its
// production cluster and pools.
const HostConfig = "/etc/billet/billet.yaml"

// productionPools are the pool names billet's own deployments give, refused on any cluster.
var productionPools = []string{"billet-images", "billet-cache"}

// ProductionPools are the pool names billet's own deployments give, which a real test's
// cluster never names.
func ProductionPools() []string { return slices.Clone(productionPools) }

// defaultCephConf is the ceph.conf Ceph's own search finds, which an empty path means.
const defaultCephConf = "/etc/ceph/ceph.conf"

// Ceph is the cluster and pools vars name, for a real test to write to (#1701): never
// production's. It fails the test, before anything is made, unless CephProductionOverride
// is 1, when they name a pool billet's deployments use or this host's own node.ceph names,
// on any cluster; when the ceph.conf they name is this host's node's or Ceph's default
// (/etc/ceph/ceph.conf, which an empty path means), by any path; and when its cluster's
// fsid is one a production ceph.conf here names, or could not be told: a test's ceph.conf
// names its cluster's fsid, so a pool renamed or a conf copied to another path is still
// known for production's. A cluster with no pool named is answered as it is, for the caller
// to skip.
func Ceph(t *testing.T, vars CephVars) config.CephConfig {
	t.Helper()

	cfg, overridden, err := cephConfig(vars, os.Getenv, HostConfig, defaultCephConf)
	if err != nil {
		t.Fatalf("realsandbox: %v", err)
	}

	if overridden {
		t.Logf("realsandbox: %s=1, so this test writes to the cluster %q's pools %q and %q, whoever's they are",
			CephProductionOverride, confShown(cfg.ConfPath), cfg.ImagePool, cfg.CachePool)
	}

	return cfg
}

// cephConfig is Ceph's decision, from getenv, the host's configuration at hostConfig and the
// default ceph.conf: the cluster vars name and whether the override let it through, or why
// it is refused. A cluster with no pool named is answered unjudged.
func cephConfig(vars CephVars, getenv func(string) string, hostConfig, defaultConf string) (
	config.CephConfig, bool, error,
) {
	named := func(name string) string {
		if name == "" {
			return ""
		}

		return getenv(name)
	}

	cfg := config.CephConfig{
		ConfPath: named(vars.Conf), User: named(vars.User), KeyringPath: named(vars.Keyring),
		ImagePool: named(vars.ImagePool), CachePool: named(vars.CachePool),
	}

	switch {
	case cfg.ImagePool == "" && cfg.CachePool == "":
		return cfg, false, nil
	case getenv(CephProductionOverride) == "1":
		return cfg, true, nil
	}

	host, err := readHostCeph(hostConfig)
	if err != nil {
		return config.CephConfig{}, false, fmt.Errorf("could not tell which Ceph cluster and pools this host's "+
			"node uses, so none is written to: %w", err)
	}

	if err := refuseProduction(cfg, vars, productionOf(host, defaultConf), os.Stat, confFSID); err != nil {
		return config.CephConfig{}, false, err
	}

	return cfg, false, nil
}

// CephArgs are the options that reach cfg's cluster as cfg's identity, for a test's own rbd
// or ceph call: each given once, only where cfg names it.
func CephArgs(cfg config.CephConfig) []string {
	var args []string
	if cfg.ConfPath != "" {
		args = append(args, "--conf", cfg.ConfPath)
	}

	if cfg.KeyringPath != "" {
		args = append(args, "--keyring", cfg.KeyringPath)
	}

	if cfg.User != "" {
		args = append(args, "--id", cfg.User)
	}

	return args
}

// readHostCeph is the node.ceph block path names; nil where the host has no such file or
// it names none. Any other failure to read or parse it is an error: could not tell.
func readHostCeph(path string) (*config.CephConfig, error) {
	data, err := os.ReadFile(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	c, err := config.ParseUnvalidated(path, data)
	if err != nil {
		return nil, err
	}

	if c.Node == nil || c.Node.Ceph == nil {
		return nil, nil
	}

	return c.Node.Ceph, nil
}

// production is what this host's production Ceph is known by: the pool names it uses and
// the ceph.conf files that reach its clusters.
type production struct {
	pools, confs []string
}

// productionOf is billet's own pool names and the default ceph.conf, with what host's
// node.ceph names, when it names any.
func productionOf(host *config.CephConfig, defaultConf string) production {
	p := production{pools: slices.Clone(productionPools), confs: []string{defaultConf}}

	if host != nil {
		p.pools = append(p.pools, nonEmpty([]string{host.ImagePool, host.CachePool})...)
		if host.ConfPath != "" {
			p.confs = append(p.confs, host.ConfPath)
		}
	}

	return p
}

// refuseProduction says why cfg is production's, or nil: a pool prod names, a ceph.conf of
// prod's by any path, or a cluster whose fsid a ceph.conf of prod's names. Two paths are one
// file where they are the same once cleaned or stat says so. fsid reads the fsid a ceph.conf
// names; a production conf that is not there names nothing, and any other failure to tell
// is a refusal.
func refuseProduction(cfg config.CephConfig, vars CephVars, prod production,
	stat func(string) (os.FileInfo, error), fsid func(string) (string, error),
) error {
	for _, named := range []struct{ name, pool string }{
		{vars.ImagePool, cfg.ImagePool}, {vars.CachePool, cfg.CachePool},
	} {
		if named.pool != "" && slices.Contains(prod.pools, named.pool) {
			return fmt.Errorf("%s=%s is a production pool's name (production's are %v); a real test writes to "+
				"a throwaway cluster's pools, or %s=1 says it may not", named.name, named.pool,
				slices.Compact(slices.Sorted(slices.Values(prod.pools))), CephProductionOverride)
		}
	}

	// NO CONF IS CEPH'S DEFAULT, the one this host's production cluster is reached by.
	conf := cfg.ConfPath
	if conf == "" {
		return fmt.Errorf("%s is not set, so Ceph's default ceph.conf (%s), this host's production cluster's, "+
			"would be reached; a real test names a throwaway cluster's ceph.conf, or %s=1 says it may not",
			vars.Conf, defaultCephConf, CephProductionOverride)
	}

	for _, c := range prod.confs {
		if sameConf(conf, c, stat) {
			return fmt.Errorf("%s=%q reaches this host's production Ceph cluster (%s); a real test names a "+
				"throwaway cluster's ceph.conf, or %s=1 says it may not", vars.Conf, cfg.ConfPath, c,
				CephProductionOverride)
		}
	}

	// THE CLUSTER BY ITS FSID, whatever its pools or its conf's path are called.
	id, err := fsid(conf)

	switch {
	case err != nil:
		return fmt.Errorf("%s=%q: which cluster it reaches could not be told: %w", vars.Conf, cfg.ConfPath, err)
	case id == "":
		return fmt.Errorf("%s=%q names no fsid in its [global] section, so which cluster it reaches could not "+
			"be told; a test's ceph.conf names its cluster's", vars.Conf, cfg.ConfPath)
	}

	for _, c := range prod.confs {
		theirs, err := fsid(c)

		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return fmt.Errorf("the production ceph.conf %s could not be read, so whether %s=%q reaches its "+
				"cluster could not be told: %w", c, vars.Conf, cfg.ConfPath, err)
		case theirs == "":
			return fmt.Errorf("the production ceph.conf %s names no fsid, so whether %s=%q reaches its cluster "+
				"could not be told; %s=1 says it may", c, vars.Conf, cfg.ConfPath, CephProductionOverride)
		case theirs == id:
			return fmt.Errorf("%s=%q names the fsid %s, the production cluster %s reaches; a real test names "+
				"a throwaway cluster's ceph.conf, or %s=1 says it may not", vars.Conf, cfg.ConfPath, id, c,
				CephProductionOverride)
		}
	}

	return nil
}

// confFSID is the fsid a ceph.conf's [global] section (or the lines before any section)
// names, "" where it names none: the key spelled as Ceph reads it, and its value up to a
// comment.
func confFSID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	global := true

	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)

		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
			continue
		case strings.HasPrefix(line, "["):
			global = strings.TrimSpace(strings.Trim(line, "[]")) == "global"

			continue
		case !global:
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(key) != "fsid" {
			continue
		}

		if at := strings.IndexAny(value, "#;"); at >= 0 {
			value = value[:at]
		}

		return strings.ToLower(strings.TrimSpace(value)), nil
	}

	return "", nil
}

// sameConf says a and b name one file: the same once cleaned, or the same file as stat
// reads them both.
func sameConf(a, b string, stat func(string) (os.FileInfo, error)) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}

	ia, errA := stat(a)
	ib, errB := stat(b)

	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

// confShown is path as a refusal names it: Ceph's default where it is empty.
func confShown(path string) string {
	if path == "" {
		return defaultCephConf
	}

	return path
}

func nonEmpty(s []string) []string {
	return slices.DeleteFunc(slices.Clone(s), func(v string) bool { return v == "" })
}
