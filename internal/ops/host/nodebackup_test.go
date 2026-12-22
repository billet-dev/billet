package host

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/state"
)

const testFSID = "56ce464e-972e-11f1-8000-7cc255e29d6d"

// fakeCeph answers for systemctl and ceph as a one-monitor cephadm host does, and
// records what it was asked, in order. While the monitor is stopped it is out of
// quorum, and when it is started again the test's check of the staging copy runs.
type fakeCeph struct {
	paths     nodeDirs
	calls     []string
	stopped   bool
	inQuorum  bool
	failStart bool
	failStop  bool
	active    string
	onStart   func()
	// answers is the fsid of the cluster its commands reach; empty is testFSID.
	answers string
	// mons is how many monitors the cluster's map names; zero is one.
	mons int
	// unitState is what `systemctl is-active` answers for the monitor; empty is active.
	unitState string
}

func (f *fakeCeph) monmap() string {
	mons := `{"name":"a","rank":0}`
	for i := 1; i < f.mons; i++ {
		mons += fmt.Sprintf(`,{"name":"m%d","rank":%d}`, i, i)
	}

	return `"monmap":{"fsid":"` + cmp.Or(f.answers, testFSID) + `","mons":[` + mons + `]}`
}

func (f *fakeCeph) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := filepath.Base(name) + " " + strings.Join(args, " ")
	f.calls = append(f.calls, call)

	switch {
	case strings.HasPrefix(call, "ceph quorum_status"):
		if f.stopped {
			return nil, errors.New("ceph: timed out")
		}

		if !f.inQuorum {
			return []byte(`{"quorum_names":[],` + f.monmap() + `}`), nil
		}

		return []byte(`{"quorum_names":["a"],` + f.monmap() + `}`), nil
	case strings.HasPrefix(call, "ceph versions"):
		return []byte(`{"mon":{"ceph version 20.2.3 (06c2f9c) tentacle (stable)":1}}`), nil
	case call == "systemctl stop ceph-"+testFSID+"@mon.a.service":
		f.stopped = true

		if f.failStop {
			return nil, errors.New("Job for the unit failed")
		}

		return nil, nil
	case call == "systemctl is-active ceph-"+testFSID+"@mon.a.service":
		if f.unitState == "" {
			return []byte("active\n"), nil
		}

		return []byte(f.unitState + "\n"), errors.New("exit status 3")
	case call == "systemctl start ceph-"+testFSID+"@mon.a.service":
		if f.onStart != nil {
			f.onStart()
		}

		if f.failStart {
			return nil, errors.New("Job for the unit failed")
		}

		f.stopped = false

		return nil, nil
	case strings.HasPrefix(call, "systemctl list-units"):
		return []byte(f.active), nil
	case call == "systemctl daemon-reload":
		return nil, nil
	}

	return nil, fmt.Errorf("fake ceph host: %s was not expected", call)
}

// cephHostFixture is a one-monitor cephadm node host in a temporary tree.
type cephHostFixture struct {
	root, config, stateDir string
	paths                  nodeDirs
	ceph                   *fakeCeph
}

func newCephHostFixture(t *testing.T) cephHostFixture {
	t.Helper()

	root := t.TempDir()
	f := cephHostFixture{
		root: root, stateDir: filepath.Join(root, "var", "lib", "billet", "node"),
		paths: nodeDirs{
			etcCeph: filepath.Join(root, "etc", "ceph"), etcBillet: filepath.Join(root, "etc", "billet"),
			varLibCeph: filepath.Join(root, "var", "lib", "ceph"), systemd: filepath.Join(root, "etc", "systemd", "system"),
			kernels: filepath.Join(root, "var", "lib", "billet", "kernels"),
		},
	}
	f.ceph = &fakeCeph{paths: f.paths, inQuorum: true}

	put := func(p, body string, mode fs.FileMode) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}

	link := func(target, p string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}

	f.config = filepath.Join(f.paths.etcBillet, "billet.yaml")
	put(f.config, "node:\n  name: epyc-1\n  server_addr: 127.0.0.1:7717\n  provider: docker\n  state_dir: "+
		f.stateDir+"\n", 0o640)
	put(filepath.Join(f.paths.etcBillet, "tls", "node.key"), "NODE KEY", 0o600)
	put(filepath.Join(f.paths.etcBillet, "backup.env"), "AWS_SECRET_ACCESS_KEY=secret\n", 0o600)
	put(filepath.Join(f.paths.etcBillet, "app-private-key.pem"), "APP KEY", 0o600)

	put(filepath.Join(f.paths.etcCeph, "ceph.conf"), "# minimal ceph.conf\n[global]\n\tfsid = "+testFSID+
		"\n\tmon_host = [v2:172.31.40.77:3300/0]\n", 0o644)
	put(filepath.Join(f.paths.etcCeph, "ceph.client.admin.keyring"), "[client.admin]\n\tkey = ADMIN\n", 0o600)

	daemons := filepath.Join(f.paths.varLibCeph, testFSID)
	store := filepath.Join(daemons, "mon.a", "store.db")
	put(filepath.Join(store, "000010.sst"), "SST TEN", 0o644)
	put(filepath.Join(store, "000012.sst"), "SST TWELVE", 0o644)
	put(filepath.Join(store, "000013.log"), "WAL", 0o644)
	put(filepath.Join(store, "CURRENT"), "MANIFEST-000011\n", 0o644)
	put(filepath.Join(store, "MANIFEST-000011"), "MANIFEST", 0o644)
	put(filepath.Join(store, "LOCK"), "", 0o644)
	put(filepath.Join(daemons, "mon.a", "keyring"), "[mon.]\n\tkey = MON\n", 0o600)
	put(filepath.Join(daemons, "mon.a", "unit.run"), "docker run …\n", 0o600)
	put(filepath.Join(daemons, "osd.0", "keyring"), "[osd.0]\n", 0o600)
	link("/dev/ceph-1287d9d3/osd-block-1af88b78", filepath.Join(daemons, "osd.0", "block"))

	put(filepath.Join(f.paths.systemd, "ceph-"+testFSID+"@.service"), "[Unit]\n", 0o644)
	put(filepath.Join(f.paths.systemd, "ceph-"+testFSID+".target"), "[Unit]\n", 0o644)
	put(filepath.Join(f.paths.systemd, "ceph.target"), "[Unit]\n", 0o644)
	put(filepath.Join(f.paths.systemd, "unrelated.service"), "[Unit]\n", 0o644)
	link("/etc/systemd/system/ceph-"+testFSID+"@.service",
		filepath.Join(f.paths.systemd, "ceph-"+testFSID+".target.wants/ceph-"+testFSID+"@mon.a.service"))
	link("/etc/systemd/system/ceph.target", filepath.Join(f.paths.systemd, "multi-user.target.wants", "ceph.target"))
	link("/lib/systemd/system/ssh.service", filepath.Join(f.paths.systemd, "multi-user.target.wants", "ssh.service"))

	if _, err := state.DeploymentID(f.stateDir); err != nil {
		t.Fatal(err)
	}

	put(filepath.Join(f.stateDir, "endings.json"), `{"entries":[]}`, 0o600)
	put(filepath.Join(f.stateDir, "thin-volumes.json"), `{"next_id":7}`, 0o600)
	put(filepath.Join(f.stateDir, "image-acceptance.json"), `{}`, 0o600)
	put(filepath.Join(f.stateDir, "git-mirrors", "repo", "HEAD"), "ref: main", 0o600)
	put(filepath.Join(f.stateDir, "node.lock"), "", 0o600)
	put(filepath.Join(f.paths.kernels, "vmlinux-6.1.155-851d498771a9"), "KERNEL", 0o644)
	put(filepath.Join(f.paths.kernels, ".billet-kernels.lock"), "", 0o600)

	return f
}

// The trees a restore puts back, with what the backup leaves out taken away.
func (f cephHostFixture) trees(t *testing.T) map[string]map[string]string {
	t.Helper()

	return map[string]map[string]string{
		"etc-billet": snapshotTree(t, f.paths.etcBillet),
		"etc-ceph":   snapshotTree(t, f.paths.etcCeph),
		"daemons":    snapshotTree(t, filepath.Join(f.paths.varLibCeph, testFSID)),
		"units":      snapshotTree(t, f.paths.systemd),
		"kernels":    snapshotTree(t, f.paths.kernels),
	}
}

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()

	out := map[string]string{}

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		switch {
		case info.IsDir():
			out[rel] = "dir " + info.Mode().String()
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}

			out[rel] = "link " + target
		default:
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}

			out[rel] = "file " + info.Mode().String() + " " + string(body)
		}

		return nil
	})
	if err != nil {
		t.Fatalf("read %s: %v", root, err)
	}

	return out
}

func asRoot(t *testing.T) {
	t.Helper()

	saved := nodeRunsAsRoot
	nodeRunsAsRoot = func() bool { return true }

	t.Cleanup(func() { nodeRunsAsRoot = saved })
}

// A NODE HOST THAT LOST ITS SYSTEM DRIVE COMES BACK FROM ITS ARCHIVE (#1574): the
// monitor's store is taken from the monitor stopped, every SST hard-linked and the rest
// copied, and the monitor started again and proved in quorum; then, with the host's
// trees gone, the restore puts back every file the backup took, the monitor's store
// as it was copied, cephadm's units and the node's identity, and never the archive
// store's credential, an App key, a cache, or a record of what the node held, which
// lands beside its state.
func TestANodeHostComesBackFromItsArchive(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	before := f.trees(t)
	storeBefore := snapshotTree(t, monStore(f.paths, testFSID, "a"))
	deployment, found, err := state.PeekDeploymentID(f.stateDir)
	if err != nil || !found {
		t.Fatalf("the fixture's node has no deployment: %v", err)
	}

	var checked bool

	f.ceph.onStart = func() {
		checked = true

		entries, err := os.ReadDir(f.paths.varLibCeph)
		if err != nil {
			t.Fatal(err)
		}

		var staging string

		for _, e := range entries {
			if strings.HasPrefix(e.Name(), monCheckpointPrefix) {
				staging = filepath.Join(f.paths.varLibCeph, e.Name())
			}
		}

		if staging == "" || !f.ceph.stopped {
			t.Fatalf("the monitor was started with no copy of its store taken while it was stopped (%q)", staging)
		}

		diff := diffTrees(storeBefore, snapshotTree(t, staging))
		if diff != "" {
			t.Errorf("the copy of the store is not the store:\n%s", diff)
		}

		// THE SST IS THE SAME FILE, linked, so the monitor is down for a link, not a copy.
		src, err := os.Stat(filepath.Join(monStore(f.paths, testFSID, "a"), "000010.sst"))
		if err != nil {
			t.Fatal(err)
		}

		dst, err := os.Stat(filepath.Join(staging, "000010.sst"))
		if err != nil {
			t.Fatal(err)
		}

		if !os.SameFile(src, dst) {
			t.Error("the copy's SST is not a hard link of the store's")
		}
	}

	archive := filepath.Join(f.root, "backups", "one")

	var out bytes.Buffer

	err = runNodeBackup(t.Context(), cli.Env{Stdout: &out}, nodeBackupOptions{configPath: f.config, out: archive,
		noUpload: true}, f.paths, f.ceph, time.Now)
	if err != nil {
		t.Fatalf("backup: %v\n%s", err, out.String())
	}

	if !checked {
		t.Fatal("the monitor was never started again")
	}

	wantCalls := []string{
		"ceph quorum_status --connect-timeout 15 --format json",
		"ceph versions --connect-timeout 15 --format json",
		"systemctl stop ceph-" + testFSID + "@mon.a.service",
		"systemctl start ceph-" + testFSID + "@mon.a.service",
		"ceph quorum_status --connect-timeout 15 --format json",
	}
	if strings.Join(f.ceph.calls, "\n") != strings.Join(wantCalls, "\n") {
		t.Errorf("the backup asked\n%s\nwant\n%s", strings.Join(f.ceph.calls, "\n"), strings.Join(wantCalls, "\n"))
	}

	if leftovers := glob(t, filepath.Join(f.paths.varLibCeph, monCheckpointPrefix+"*")); len(leftovers) != 0 {
		t.Errorf("the backup left its copy of the store: %v", leftovers)
	}

	// THE HOST'S DRIVE DIES: everything on it goes.
	for _, p := range []string{f.paths.etcBillet, f.paths.etcCeph, f.paths.varLibCeph, f.paths.systemd, f.stateDir,
		f.paths.kernels} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	f.ceph.calls = nil
	out.Reset()

	if err := runNodeRestore(t.Context(), cli.Env{Stdout: &out}, nodeRestoreOptions{from: archive}, f.paths, f.ceph); err != nil {
		t.Fatalf("restore: %v\n%s", err, out.String())
	}

	after := f.trees(t)

	// WHAT NEVER TRAVELS: the archive store's credential and an App key; and from the
	// units, everything that is not cephadm's.
	// AND FROM /etc/billet, ALL BUT ITS ALLOWLIST: the fixture's node names no certificate,
	// so its tls/ is not a node's either.
	for _, gone := range []string{"backup.env", "app-private-key.pem", "tls", "tls/node.key"} {
		delete(before["etc-billet"], gone)
	}

	delete(before["kernels"], ".billet-kernels.lock")
	delete(before["units"], "unrelated.service")
	delete(before["units"], "multi-user.target.wants/ssh.service")

	for name := range before {
		if d := diffTrees(before[name], after[name]); d != "" {
			t.Errorf("%s came back different:\n%s", name, d)
		}
	}

	if d := diffTrees(storeBefore, snapshotTree(t, monStore(f.paths, testFSID, "a"))); d != "" {
		t.Errorf("the monitor's store came back different:\n%s", d)
	}

	if got, _, err := state.PeekDeploymentID(f.stateDir); err != nil || got != deployment {
		t.Errorf("the node's deployment came back as %q (%v), want %q", got, err, deployment)
	}

	// THE CONVERGE IS TOLD THE MONITOR'S STORE IS AN ARCHIVE'S, to catch it up from the
	// OSDs before its first start, beside the cluster's directory and never in it.
	marker, err := os.ReadFile(monRestoredMarker(f.paths, testFSID))
	if err != nil || !strings.HasPrefix(string(marker), "20") {
		t.Errorf("the restore left no marker naming its archive for the converge: %q, %v", marker, err)
	}

	// WHAT THE NODE HELD IS BESIDE ITS STATE, NEVER LIVE; WHAT REFILLS IS NOT BACK.
	side := glob(t, filepath.Join(f.stateDir, "restored-*"))
	if len(side) != 1 {
		t.Fatalf("the restore made %d side directories", len(side))
	}

	for _, rel := range []string{"thin-volumes.json", "endings.json"} {
		if _, err := os.Lstat(filepath.Join(f.stateDir, rel)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s was restored live: %v", rel, err)
		}

		if _, err := os.Lstat(filepath.Join(side[0], rel)); err != nil {
			t.Errorf("%s is not beside the state: %v", rel, err)
		}
	}

	for _, rel := range []string{"git-mirrors", "node.lock"} {
		if _, err := os.Lstat(filepath.Join(f.stateDir, rel)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s came back: %v", rel, err)
		}
	}

	if _, err := os.Lstat(filepath.Join(f.stateDir, "image-acceptance.json")); err != nil {
		t.Errorf("image-acceptance.json was not restored live: %v", err)
	}

	if strings.Join(f.ceph.calls, "\n") != "systemctl list-units --all --plain --no-legend --type=service ceph-"+
		testFSID+"@*\nsystemctl daemon-reload" {
		t.Errorf("the restore asked %v", f.ceph.calls)
	}
}

// A MONITOR NOT PROVED IN QUORUM IS NEVER STOPPED: the backup fails before systemctl is
// asked anything.
func TestAMonitorNotInQuorumIsNeverStopped(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	f.ceph.inQuorum = false

	err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(f.root, "backups", "one"), noUpload: true}, f.paths, f.ceph, time.Now)
	if err == nil || !strings.Contains(err.Error(), "is not in the cluster's quorum") {
		t.Fatalf("a backup of a monitor out of quorum answered %v", err)
	}

	for _, c := range f.ceph.calls {
		if strings.HasPrefix(c, "systemctl") {
			t.Errorf("the backup asked %q of a monitor out of quorum", c)
		}
	}
}

// A MONITOR THAT WILL NOT START AGAIN FAILS THE BACKUP LOUDLY, saying to start it by
// hand, and keeps the copy of its store.
func TestAMonitorThatWillNotStartFailsTheBackup(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	f.ceph.failStart = true

	err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(f.root, "backups", "one"), noUpload: true}, f.paths, f.ceph, time.Now)
	if err == nil || !strings.Contains(err.Error(), "START ceph-"+testFSID+"@mon.a.service AGAIN BY HAND") {
		t.Fatalf("a backup whose monitor did not start answered %v", err)
	}

	if kept := glob(t, filepath.Join(f.paths.varLibCeph, monCheckpointPrefix+"*")); len(kept) != 1 {
		t.Errorf("the copy of the store was not kept: %v", kept)
	}
}

// A RESTORE IS NEVER LAID OVER A RUNNING CLUSTER, nor where systemd cannot say.
func TestARestoreRefusesARunningCluster(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	archive := filepath.Join(f.root, "backups", "one")

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: archive, noUpload: true}, f.paths, f.ceph, time.Now); err != nil {
		t.Fatal(err)
	}

	f.ceph.active = "ceph-" + testFSID + "@mon.a.service loaded active running Ceph mon.a\n"

	err := runNodeRestore(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeRestoreOptions{from: archive}, f.paths, f.ceph)
	if err == nil || !strings.Contains(err.Error(), "is never laid over a running cluster") {
		t.Errorf("a restore over a running monitor answered %v", err)
	}
}

// THE NODE'S STATE IS SORTED BY WHAT A RESTORE DOES WITH IT, and an entry the list does
// not name is a record, never live.
func TestTheNodeStateIsSortedByWhatARestoreDoes(t *testing.T) {
	file, dir := fakeEntry{}, fakeEntry{dir: true}

	for _, tc := range []struct {
		rel   string
		entry fs.DirEntry
		take  bool
		class string
	}{
		{"deployment-id", file, true, "live"},
		{"actions-interception/ca.key", file, true, "live"},
		{"own-addresses.json", file, true, "live"},
		{"egress", dir, true, "side"},
		{"endings.json", file, true, "side"},
		{"thin-volumes.json", file, true, "side"},
		{"jails", dir, true, "side"},
		{"something-new.json", file, true, "side"},
		{"git-mirrors", dir, false, ""},
		{"npm-registry/x", file, false, ""},
		{"node.lock", file, false, ""},
		// A CREDENTIAL THIS HOST'S ALONE (#2332): a restored node proves no lease its own.
		{"custody-secrets.json", file, false, ""},
	} {
		take, class, _ := selectNodeState(tc.rel, tc.entry)
		if take != tc.take || string(class) != tc.class {
			t.Errorf("%s: took %v as %q, want %v as %q", tc.rel, take, class, tc.take, tc.class)
		}
	}
}

type fakeEntry struct{ dir bool }

func (e fakeEntry) Name() string               { return "x" }
func (e fakeEntry) IsDir() bool                { return e.dir }
func (e fakeEntry) Type() fs.FileMode          { return map[bool]fs.FileMode{true: fs.ModeDir}[e.dir] }
func (e fakeEntry) Info() (fs.FileInfo, error) { return nil, errors.New("no info") }

// fakeHostStore is the archive store a node host's archive goes to, with no delete.
type fakeHostStore struct {
	objects map[string][]byte
	when    map[string]time.Time
}

func (s *fakeHostStore) Put(_ context.Context, key string, body []byte) error {
	if _, ok := s.objects[key]; ok {
		return archivestore.ErrObjectExists
	}

	s.objects[key], s.when[key] = append([]byte(nil), body...), time.Now()

	return nil
}

func (s *fakeHostStore) Get(_ context.Context, key string) ([]byte, error) {
	body, ok := s.objects[key]
	if !ok {
		return nil, archivestore.ErrNoSuchObject
	}

	return body, nil
}

func (s *fakeHostStore) Prefix(deployment string) string { return "billet-backups/" + deployment + "/" }

func (s *fakeHostStore) List(context.Context, string) ([]archivestore.Archive, error) {
	return nil, nil
}

func (s *fakeHostStore) HostPrefix(deployment, node string) string {
	return s.Prefix(deployment) + "hosts/" + node + "/"
}

func (s *fakeHostStore) ListHostArchives(_ context.Context, _, node string) ([]archivestore.HostArchive, error) {
	var out []archivestore.HostArchive

	for key := range s.objects {
		parts := strings.Split(key, "/")
		if len(parts) == 6 && parts[2] == "hosts" && parts[3] == node && parts[5] == deployarchive.EntryManifest {
			out = append(out, archivestore.HostArchive{Deployment: parts[1], Node: parts[3], Name: parts[4],
				Modified: s.when[key]})
		}
	}

	return out, nil
}

// AN ARCHIVE GOES TO THE BUCKET UNDER ITS NODE, AND A NEW HOST FETCHES THE NEWEST BACK:
// a node-only config names backup.s3, the backup uploads under hosts/<node>/ with the
// manifest last, and a restore --from-backup latest on a host holding only the config
// finds it, fetches it and restores it.
func TestANodeArchiveTravelsThroughTheBucket(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}

	withBucket := filepath.Join(f.root, "billet.yaml")
	if err := os.WriteFile(withBucket, append(body, []byte("backup:\n  s3:\n    bucket: billet-backups\n"+
		"    region: us-west-2\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	store := &fakeHostStore{objects: map[string][]byte{}, when: map[string]time.Time{}}

	saved := openNodeArchiveStore
	openNodeArchiveStore = func(cfg *config.Config, _ nodeDirs) (archiveStore, bool, error) {
		return store, cfg.Backup != nil, nil
	}

	t.Cleanup(func() { openNodeArchiveStore = saved })

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: withBucket,
		out: filepath.Join(f.root, "backups", "one")}, f.paths, f.ceph, time.Now); err != nil {
		t.Fatalf("backup: %v", err)
	}

	var keys []string
	for k := range store.objects {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	if len(keys) < 2 || !strings.Contains(keys[0], "/hosts/epyc-1/") {
		t.Fatalf("the bucket holds %v", keys)
	}

	for _, p := range []string{f.paths.etcBillet, f.paths.etcCeph, f.paths.varLibCeph, f.paths.systemd, f.stateDir,
		f.paths.kernels} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	var out bytes.Buffer

	err = runNodeRestore(t.Context(), cli.Env{Stdout: &out}, nodeRestoreOptions{configPath: withBucket,
		fromBackup: "latest", node: "epyc-1", into: filepath.Join(f.root, "fetched")}, f.paths, f.ceph)
	if err != nil {
		t.Fatalf("restore from the bucket: %v\n%s", err, out.String())
	}

	if _, err := os.Lstat(filepath.Join(monStore(f.paths, testFSID, "a"), "000010.sst")); err != nil {
		t.Errorf("the monitor's store did not come back from the bucket: %v", err)
	}
}

// diffTrees says how two snapshots differ, or nothing.
func diffTrees(want, got map[string]string) string {
	var b strings.Builder

	keys := map[string]bool{}
	for k := range want {
		keys[k] = true
	}

	for k := range got {
		keys[k] = true
	}

	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}

	sort.Strings(sorted)

	for _, k := range sorted {
		if want[k] != got[k] {
			fmt.Fprintf(&b, "  %s: want %q, got %q\n", k, want[k], got[k])
		}
	}

	return b.String()
}

func glob(t *testing.T, pattern string) []string {
	t.Helper()

	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}

	return matches
}

// ANOTHER CLUSTER'S MONITOR IS NEVER STOPPED (#2398): neither where the node declares a cluster other than the one
// /etc/ceph names, which is refused before anything is asked, nor where the commands reach another than it names.
func TestAnotherClustersMonitorIsNeverStopped(t *testing.T) {
	const other = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	for _, tc := range []struct {
		name, declared, answers, want string
		asks                          bool
	}{
		{"declared another", other, "", "node.ceph.fsid declares " + other, false},
		{"answered by another", "", other, "the cluster that answered for its quorum", true},
		{"declared, and answered by another", testFSID, other, "the cluster that answered for its quorum", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asRoot(t)

			f := newCephHostFixture(t)
			f.ceph.answers = tc.answers

			if tc.declared != "" {
				declareCluster(t, f.config, tc.declared)
			}

			err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
				out: filepath.Join(t.TempDir(), "a"), noUpload: true}, f.paths, f.ceph, time.Now)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the backup = %v, want it refused saying %q", err, tc.want)
			}

			if f.ceph.stopped || (len(f.ceph.calls) != 0) != tc.asks {
				t.Errorf("the backup asked %v, want no stop, and asked anything %t", f.ceph.calls, tc.asks)
			}
		})
	}
}

// declareCluster makes the fixture's node a Firecracker one declaring the cluster its storage is in.
func declareCluster(t *testing.T, path, fsid string) {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	const docker = "  provider: docker\n"

	body := strings.Replace(string(raw), docker, "  provider: firecracker\n  firecracker:\n    kernel_image: "+
		"/var/lib/billet/vmlinux\n    bridge: br0\n  ceph:\n    fsid: "+fsid+"\n    image_pool: billet-images\n"+
		"    cache_pool: billet-cache\n", 1)
	if body == string(raw) {
		t.Fatal("the fixture's node is not the docker one this replaces")
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
