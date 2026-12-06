package host

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/hostarchive"
)

func nodeBackupOfFixture(t *testing.T, f cephHostFixture) (string, error) {
	t.Helper()

	archive := filepath.Join(f.root, "backups", "one")

	return archive, runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{
		configPath: f.config, out: archive, noUpload: true}, f.paths, f.ceph, time.Now)
}

// ONE MONITOR OF SEVERAL IS NEVER STOPPED, AND ITS RUNNING STORE NEVER ARCHIVED: the archive
// leaves the store out and says why, names no monitor whose store a restore would mark, and
// a restore of it leaves no marker for the converge to act on.
func TestOneMonitorOfSeveralIsNeverArchived(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	f.ceph.mons = 3

	archive, err := nodeBackupOfFixture(t, f)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}

	for _, c := range f.ceph.calls {
		if strings.HasPrefix(c, "systemctl stop") {
			t.Errorf("the backup stopped one monitor of three: %q", c)
		}
	}

	a, err := hostarchive.Open(archive)
	if err != nil {
		t.Fatal(err)
	}

	if a.Manifest.Ceph == nil || a.Manifest.Ceph.Mon != "" || a.Manifest.Ceph.Monitors != 3 {
		t.Errorf("the archive's Ceph facts are %+v", a.Manifest.Ceph)
	}

	for _, g := range a.Manifest.Groups {
		if g.Name == "ceph-mon" {
			t.Error("the archive holds a monitor's store")
		}

		for _, m := range g.Members {
			if strings.Contains(m.Path, "store.db") {
				t.Errorf("group %s holds the running store's %s", g.Name, m.Path)
			}
		}
	}

	if !slices.ContainsFunc(a.Manifest.LeftOut, func(s string) bool { return strings.Contains(s, "replaced from the others") }) {
		t.Errorf("the archive does not say the store was left out: %v", a.Manifest.LeftOut)
	}

	for _, p := range []string{f.paths.etcBillet, f.paths.etcCeph, f.paths.varLibCeph, f.paths.systemd, f.stateDir,
		f.paths.kernels} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	if err := runNodeRestore(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeRestoreOptions{from: archive},
		f.paths, f.ceph); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if _, err := os.Lstat(monRestoredMarker(f.paths, testFSID)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a restore of an archive with no store marked one to catch up: %v", err)
	}
}

// THE BACKUP'S LOCK IS HELD UNTIL ITS COPY OF THE STORE IS ARCHIVED, so a second run, which
// sweeps earlier copies away, cannot reach it.
func TestTheBackupLockIsHeldWhileTheCopyIsArchived(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	var held bool

	saved := beforeArchiveWrite
	beforeArchiveWrite = func() {
		lock, err := os.OpenFile(filepath.Join(f.paths.varLibCeph, nodeBackupLock), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = lock.Close() }()

		held = errors.Is(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK)
	}

	t.Cleanup(func() { beforeArchiveWrite = saved })

	if _, err := nodeBackupOfFixture(t, f); err != nil {
		t.Fatalf("backup: %v", err)
	}

	if !held {
		t.Error("the backup's lock was free while its copy of the store was being archived")
	}
}

// A STORE STILL LOCKED AFTER ITS STOP IS NOT COPIED, and the monitor is started again.
func TestAStoreStillHeldAfterTheStopIsNotCopied(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	saved := lockMonStore
	lockMonStore = func(string, time.Duration, func() time.Time) (func(), error) {
		return nil, errors.New("locked")
	}

	t.Cleanup(func() { lockMonStore = saved })

	_, err := nodeBackupOfFixture(t, f)
	if err == nil || !strings.Contains(err.Error(), "is still held after its stop") {
		t.Fatalf("a backup whose store stayed locked answered %v", err)
	}

	if f.ceph.stopped || !slices.Contains(f.ceph.calls, "systemctl start ceph-"+testFSID+"@mon.a.service") {
		t.Errorf("the monitor was not started again: %v", f.ceph.calls)
	}
}

// A STOP THAT FAILED IS FOLLOWED BY A START: it may have stopped the monitor anyway.
func TestAFailedStopStartsTheMonitorAgain(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	f.ceph.failStop = true

	if _, err := nodeBackupOfFixture(t, f); err == nil || !strings.Contains(err.Error(), "stop ceph-") {
		t.Fatalf("a backup whose stop failed answered %v", err)
	}

	if !slices.Contains(f.ceph.calls, "systemctl start ceph-"+testFSID+"@mon.a.service") {
		t.Errorf("the monitor was not started after a failed stop: %v", f.ceph.calls)
	}
}

// A MONITOR A KILLED BACKUP LEFT STOPPED IS STARTED BY THE NEXT ONE before it is asked
// anything; one that runs is left alone.
func TestAMonitorAKilledBackupLeftStoppedIsStarted(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	if err := os.Mkdir(filepath.Join(f.paths.varLibCeph, monCheckpointPrefix+"20261206T030000Z"), 0o700); err != nil {
		t.Fatal(err)
	}

	f.ceph.unitState = "inactive"

	if _, err := nodeBackupOfFixture(t, f); err != nil {
		t.Fatalf("backup: %v", err)
	}

	start := slices.Index(f.ceph.calls, "systemctl start ceph-"+testFSID+"@mon.a.service")
	stop := slices.Index(f.ceph.calls, "systemctl stop ceph-"+testFSID+"@mon.a.service")

	if start < 0 || stop < 0 || start > stop {
		t.Errorf("the monitor left stopped was not started before this backup stopped it: %v", f.ceph.calls)
	}
}

// THE MARKER IS WRITTEN BEFORE ANYTHING IS INSTALLED: a restore that stops part way leaves
// it, so the converge never starts the archive's store uncaught.
func TestTheMarkerPrecedesTheInstall(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	archive, err := nodeBackupOfFixture(t, f)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{f.paths.etcBillet, f.paths.etcCeph, f.paths.varLibCeph, f.paths.systemd, f.stateDir,
		f.paths.kernels} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}

	// THE INSTALL STOPS BEFORE IT WRITES ANYTHING, as a restore killed at its start would,
	// on a host with no /var/lib/ceph yet.
	saved := executeRestore
	executeRestore = func(*hostarchive.Plan) error { return errors.New("killed") }

	t.Cleanup(func() { executeRestore = saved })

	err = runNodeRestore(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeRestoreOptions{from: archive}, f.paths, f.ceph)
	if err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("a restore whose install stopped answered %v", err)
	}

	if _, err := os.Lstat(monRestoredMarker(f.paths, testFSID)); err != nil {
		t.Errorf("a restore that stopped part way left no marker: %v", err)
	}
}

// /etc/billet TRAVELS BY AN ALLOWLIST: the configuration and its copies, the guest network
// and the node's certificate where node.tls names it; never a control plane's keys, the
// archive store's credential or anything else.
func TestEtcBilletTravelsByAnAllowlist(t *testing.T) {
	cfg := &config.Config{Node: &config.NodeConfig{TLS: &config.NodeTLS{
		CertPath: "/etc/billet/tls/node.crt", KeyPath: "/etc/billet/tls/node.key", CAPath: "/etc/billet/tls/ca.crt"}}}
	sel := etcBilletSelector(cfg, "/etc/billet")

	for rel, want := range map[string]bool{
		"billet.yaml":                true,
		"billet.yaml.previous":       true,
		"billet.yaml.bak-2026-10-09": true,
		"network":                    true,
		"network/billet0.conf":       true,
		"network.nft":                true,
		"tls":                        true,
		"tls/node.crt":               true,
		"tls/node.key":               true,
		"tls/ca.crt":                 true,
		"tls/other.key":              false,
		"backup.env":                 false,
		"server.env":                 false,
		"app-private-key.pem":        false,
		"broker-client.key":          false,
		"signin-client-secret":       false,
		"edge.key":                   false,
		"ssh_host_ed25519_key":       false,
		"pr120-firecracker.yaml":     false,
		"workspaces-app-key.pem":     false,
	} {
		if take, _, _ := sel(rel, fakeEntry{}); take != want {
			t.Errorf("%s: taken %v, want %v", rel, take, want)
		}
	}
}

// THE CREDENTIAL FILE IS READ WHEN IT IS THE OWNER'S ALONE, refused when it is not, and its
// absence leaves the environment and the instance role.
func TestTheBackupCredentialFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, nodeBackupEnvFile)

	if _, err := nodeArchiveCredentials(p); err != nil {
		t.Errorf("an absent file was refused: %v", err)
	}

	body := "# billet node backup\nAWS_ACCESS_KEY_ID=AKIAEXAMPLE\nexport AWS_SECRET_ACCESS_KEY=\"secret\"\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	src, err := nodeArchiveCredentials(p)
	if err != nil {
		t.Fatalf("a 0600 file was refused: %v", err)
	}

	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")

	got, err := src.Credentials(t.Context())
	if err != nil || got.AccessKeyID != "AKIAEXAMPLE" || got.SecretAccessKey != "secret" {
		t.Errorf("the file's credential read as %q (%v)", got.AccessKeyID, err)
	}

	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}

	if _, err := nodeArchiveCredentials(p); err == nil || !strings.Contains(err.Error(), "readable beyond its owner") {
		t.Errorf("a group-readable file answered %v", err)
	}
}

// A GROUP ARCHIVED FOR ONE PLACE IS RESTORED ONLY THERE, and cephadm's units only as the
// cluster's own names.
func TestAGroupIsRestoredOnlyToItsHome(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)

	archive, err := nodeBackupOfFixture(t, f)
	if err != nil {
		t.Fatal(err)
	}

	a, err := hostarchive.Open(archive)
	if err != nil {
		t.Fatal(err)
	}

	if err := checkGroupRoots(a, f.paths); err != nil {
		t.Fatalf("a backup's own archive was refused: %v", err)
	}

	moved := f.paths
	moved.etcCeph = filepath.Join(f.root, "elsewhere")

	if err := checkGroupRoots(a, moved); err == nil || !strings.Contains(err.Error(), "is restored only to") {
		t.Errorf("a group archived for another home answered %v", err)
	}
}

// A DAEMON ABOUT TO RUN IS AS GOOD AS RUNNING to a restore: activating refuses as active does.
func TestARestoreRefusesADaemonAboutToRun(t *testing.T) {
	f := newCephHostFixture(t)
	f.ceph.active = "ceph-" + testFSID + "@mon.a.service loaded activating auto-restart Ceph mon.a\n" +
		"ceph-" + testFSID + "@osd.0.service loaded failed failed Ceph osd.0\n"

	err := refuseRunningCeph(t.Context(), f.ceph, testFSID)
	if err == nil || !strings.Contains(err.Error(), "@mon.a.service activating") {
		t.Errorf("a monitor activating answered %v", err)
	}

	f.ceph.active = "ceph-" + testFSID + "@osd.0.service loaded failed failed Ceph osd.0\n"
	if err := refuseRunningCeph(t.Context(), f.ceph, testFSID); err != nil {
		t.Errorf("a failed daemon was taken as running: %v", err)
	}
}
