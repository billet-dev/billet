package realsandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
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
	// OtherStoreCeph is a second cluster, for the store's tests of a host two clusters' images are mapped on (#2394).
	OtherStoreCeph = CephVars{
		Conf: "BILLET_CEPH_OTHER_CONF", User: "BILLET_CEPH_OTHER_USER", Keyring: "BILLET_CEPH_OTHER_KEYRING",
		ImagePool: "BILLET_CEPH_OTHER_IMAGE_POOL", CachePool: "BILLET_CEPH_OTHER_CACHE_POOL",
	}
	CompactionCeph = CephVars{Conf: "BILLET_CEPH_CONF", CachePool: "BILLET_CEPH_TEST_POOL"}
	// HomesCeph is the CephFS homes tests' cluster, reached as their provisioning identity.
	HomesCeph = CephVars{Conf: "BILLET_TEST_CEPHFS_CONF", User: "BILLET_TEST_CEPHFS_USER",
		Keyring: "BILLET_TEST_CEPHFS_KEYRING"}
)

// The homes tests' volume and group, whose provisioning identity is billet's default user
// for them where none is named.
const (
	homesFS    = "BILLET_TEST_CEPHFS_FS"
	homesGroup = "BILLET_TEST_CEPHFS_GROUP"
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
// known for production's; and the cluster the conf reaches is asked its fsid, as the test's
// own identity, which must answer and answer the one its conf names, since a conf's fsid is
// only what it says: a conf naming production's monitors and another fsid, or none, reached
// production (measured 2026-12-08 on the reference host, Ceph 20.2.3, scripts/testceph). Ceph's own environment (CEPH_ARGS, CEPH_CONF, CEPH_KEYRING,
// CEPH_CLUSTER), which would reach another cluster than the conf names, is refused. The user
// is billet's default where none is named, as the store's own client defaults it, so the
// cluster is asked as the identity the test then uses. A test with nothing named is skipped
// here, so no cluster leaves the guard unjudged. IT DECLARES THE FSID IT PROVED (#2397), so a
// client built from it refuses any other cluster its configuration comes to name.
func Ceph(t *testing.T, vars CephVars) config.CephConfig {
	t.Helper()

	cfg, proved := CephProved(t, vars)
	cfg.FSID = proved

	return cfg
}

// CephProved is Ceph with the fsid it proved (#2369): the cluster the conf reached, asked as the test's identity,
// answering the one fsid its conf named when it was read, once. "" where CephProductionOverride let a cluster
// through unjudged, which a test that binds to its cluster refuses.
func CephProved(t *testing.T, vars CephVars) (config.CephConfig, string) {
	t.Helper()

	getenv := func(name string) string {
		v := os.Getenv(name)
		if name == vars.User && v == "" {
			v = config.DefaultCephUser
		}

		return v
	}

	cfg, proved, overridden, err := cephConfig(vars, getenv, HostConfig, defaultCephConf, liveFSIDFor(t))
	if err != nil {
		t.Fatalf("realsandbox: %v", err)
	}

	if cfg.ConfPath == "" && cfg.ImagePool == "" && cfg.CachePool == "" {
		t.Skipf("set %s and its pools to a throwaway cluster's to run this", vars.Conf)
	}

	if overridden {
		t.Logf("realsandbox: %s=1, so this test writes to the cluster %q's pools %q and %q, whoever's they are",
			CephProductionOverride, confShown(cfg.ConfPath), cfg.ImagePool, cfg.CachePool)
	}

	return cfg, proved
}

// Homes is the ceph.conf of the CephFS cluster the homes tests write to, the test skipped where
// none is named, held to what Ceph holds a cluster to (#1701): never production's by its path or its
// fsid, and asked its fsid as the homes' provisioning identity (billet's default user for the
// volume and group where none is named).
func Homes(t *testing.T) string {
	t.Helper()

	getenv := func(name string) string {
		v := os.Getenv(name)
		if name == HomesCeph.User && v == "" {
			v = config.DefaultHomesUser(os.Getenv(homesFS), os.Getenv(homesGroup))
		}

		return v
	}

	cfg, _, overridden, err := cephConfig(HomesCeph, getenv, HostConfig, defaultCephConf, liveFSIDFor(t))
	if err != nil {
		t.Fatalf("realsandbox: %v", err)
	}

	if cfg.ConfPath == "" {
		t.Skipf("set %s and the rest of the homes' variables to a throwaway cluster's to run this", HomesCeph.Conf)
	}

	if overridden {
		t.Logf("realsandbox: %s=1, so this test writes homes to the cluster %q, whoever's it is",
			CephProductionOverride, confShown(cfg.ConfPath))
	}

	return cfg.ConfPath
}

// DropHomesMarkers removes the named deployments' own markers from the homes tests' group (never production's, as
// Homes held it), as the provisioning identity, one already gone being no error: each run of a real homes test is a
// deployment of its own, whose marker would refuse the next run's. ONLY BY THE IDS ITS CALLER MADE, never what the
// group lists, which may be another run's.
func DropHomesMarkers(t *testing.T, deployments ...string) error {
	t.Helper()

	user := os.Getenv(HomesCeph.User)
	if user == "" {
		user = config.DefaultHomesUser(os.Getenv(homesFS), os.Getenv(homesGroup))
	}

	var errs []error

	for _, deployment := range deployments {
		args := append(CephArgs(config.CephConfig{ConfPath: os.Getenv(HomesCeph.Conf), User: user,
			KeyringPath: os.Getenv(HomesCeph.Keyring)}), "--connect-timeout", "30", "fs", "subvolume", "rm",
			os.Getenv(homesFS), HomesMarker+deployment, "--group_name", os.Getenv(homesGroup))

		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), liveBound)
		//nolint:gosec // the ceph command on PATH, with the test's own cluster's options from its environment
		out, err := exec.CommandContext(ctx, "ceph", args...).CombinedOutput()

		cancel()

		// ENOENT, as the ceph command exits with it.
		exit, answered := errors.AsType[*exec.ExitError](err)
		if err != nil && (!answered || exit.ExitCode() != 2) {
			errs = append(errs, fmt.Errorf("LEFT, the marker %s%s: %w: %s", HomesMarker, deployment, err,
				strings.TrimSpace(string(out))))
		}
	}

	return errors.Join(errs...)
}

// HomesMarker begins a deployment's marker's name in the homes' group, as internal/store/ceph names one, whose test
// holds the two alike.
const HomesMarker = "billet-deployment-"

// cephEnvironment is Ceph's own environment, any of which reaches a cluster or an identity
// other than a call's --conf and --keyring name.
var cephEnvironment = []string{"CEPH_ARGS", "CEPH_CONF", "CEPH_KEYRING", "CEPH_CLUSTER"}

// cephConfig is Ceph's decision, from getenv, the host's configuration at hostConfig, the
// default ceph.conf and live, which asks a cluster its fsid: the cluster vars name and whether
// the override let it through, or why it is refused. A cluster with neither a conf nor a pool
// named is answered unjudged, for its caller to skip.
func cephConfig(vars CephVars, getenv func(string) string, hostConfig, defaultConf string,
	live func(config.CephConfig) (string, error),
) (config.CephConfig, string, bool, error) {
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
	case cfg.ImagePool == "" && cfg.CachePool == "" && cfg.ConfPath == "":
		return cfg, "", false, nil
	case getenv(CephProductionOverride) == "1":
		return cfg, "", true, nil
	}

	host, err := readHostCeph(hostConfig)
	if err != nil {
		return config.CephConfig{}, "", false, fmt.Errorf("could not tell which Ceph cluster and pools this host's "+
			"node uses, so none is written to: %w", err)
	}

	for _, v := range cephEnvironment {
		if getenv(v) != "" {
			return config.CephConfig{}, "", false, fmt.Errorf("%s is set, which reaches whatever it names rather than "+
				"%s=%q; unset it", v, vars.Conf, cfg.ConfPath)
		}
	}

	// ITS CONF'S FSID READ ONCE (#2369), and every judgement below made of that one reading: a conf replaced
	// between two reads is never judged by one and proved by the other.
	declared, declaredErr := confFSID(cfg.ConfPath)
	once := func(path string) (string, error) {
		if path == cfg.ConfPath {
			return declared, declaredErr
		}

		return confFSID(path)
	}

	if err := refuseProduction(cfg, vars, productionOf(host, defaultConf), os.Stat, once); err != nil {
		return config.CephConfig{}, "", false, err
	}

	// THE CLUSTER ITSELF, asked: what a conf names is only what it says.
	if declaredErr != nil {
		return config.CephConfig{}, "", false, fmt.Errorf("%s=%q: %w", vars.Conf, cfg.ConfPath, declaredErr)
	}

	answered, err := live(cfg)

	switch {
	case err != nil:
		return config.CephConfig{}, "", false, fmt.Errorf("the cluster %s=%q reaches could not be asked its fsid, so "+
			"whether it is production's could not be told: %w", vars.Conf, cfg.ConfPath, err)
	case answered != declared:
		return config.CephConfig{}, "", false, fmt.Errorf("the cluster %s=%q reaches answers the fsid %s, not the %s "+
			"its conf names", vars.Conf, cfg.ConfPath, answered, declared)
	}

	return cfg, answered, false, nil
}

// liveBound is how long a cluster is given to answer its fsid.
const liveBound = 45 * time.Second

// fsidShape is an fsid as Ceph prints one.
var fsidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// liveFSIDFor asks, within t, the cluster a conf reaches its fsid (liveFSID).
func liveFSIDFor(t *testing.T) func(config.CephConfig) (string, error) {
	t.Helper()

	return func(cfg config.CephConfig) (string, error) { return liveFSID(t.Context(), cfg) }
}

// liveFSID asks the cluster cfg's conf reaches its fsid, as cfg's identity, through the ceph
// command on PATH, within liveBound; anything but one fsid is an error.
func liveFSID(ctx context.Context, cfg config.CephConfig) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, liveBound)
	defer cancel()

	//nolint:gosec // the ceph command on PATH, with the test's own cluster's options from its environment
	cmd := exec.CommandContext(ctx, "ceph", append(CephArgs(cfg), "--connect-timeout", "30", "fsid")...)

	var stderr strings.Builder

	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("ceph fsid: %w (%s)", err, strings.TrimSpace(stderr.String()[max(0, stderr.Len()-300):]))
	}

	id := strings.ToLower(strings.TrimSpace(string(out)))
	if !fsidShape.MatchString(id) {
		return "", fmt.Errorf("ceph fsid answered %q, not an fsid", id[:min(len(id), 80)])
	}

	return id, nil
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

// hostCeph is what a host's configuration names of its production Ceph: its node's cluster
// and pools, and its control plane's homes cluster's conf.
type hostCeph struct {
	node      *config.CephConfig
	homesConf string
}

// readHostCeph is what the configuration at path names of the host's Ceph; nothing where the
// host has no such file or it names none. Any other failure to read or parse it is an error:
// could not tell.
func readHostCeph(path string) (hostCeph, error) {
	data, err := os.ReadFile(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return hostCeph{}, nil
	case err != nil:
		return hostCeph{}, fmt.Errorf("read %s: %w", path, err)
	}

	c, err := config.ParseUnvalidated(path, data)
	if err != nil {
		return hostCeph{}, err
	}

	var h hostCeph
	if c.Node != nil {
		h.node = c.Node.Ceph
	}

	if c.Server != nil && c.Server.Workspaces != nil && c.Server.Workspaces.Homes != nil &&
		c.Server.Workspaces.Homes.CephFS != nil {
		h.homesConf = c.Server.Workspaces.Homes.CephFS.ConfPath
	}

	return h, nil
}

// production is what this host's production Ceph is known by: the pool names it uses and
// the ceph.conf files that reach its clusters.
type production struct {
	pools, confs []string
}

// productionOf is billet's own pool names and the default ceph.conf, with what host's
// node.ceph and its control plane's homes name, where they name any.
func productionOf(host hostCeph, defaultConf string) production {
	p := production{pools: slices.Clone(productionPools), confs: []string{defaultConf}}

	if host.node != nil {
		p.pools = append(p.pools, nonEmpty([]string{host.node.ImagePool, host.node.CachePool})...)
		if host.node.ConfPath != "" {
			p.confs = append(p.confs, host.node.ConfPath)
		}
	}

	if host.homesConf != "" {
		p.confs = append(p.confs, host.homesConf)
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

	// AN ABSOLUTE PATH, which every process a test runs reads as the guard did, whatever its
	// working directory.
	if !filepath.IsAbs(conf) {
		return fmt.Errorf("%s=%q is not an absolute path", vars.Conf, cfg.ConfPath)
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
