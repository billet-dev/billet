package host

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
)

// THE CHECK SAYS HOW OLD THE NEWEST ARCHIVE IS, warns past two daily runs, says when
// there is none, and says nothing on a host with no packaged directory.
func TestTheCheckSaysHowOldTheNodeHostsBackupIs(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	dir := filepath.Join(f.root, "node-backups")
	taken := time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(dir, "one"), noUpload: true}, f.paths, f.ceph, func() time.Time { return taken }); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		dir  string
		now  time.Time
		want string
	}{
		{"fresh", dir, taken.Add(5 * time.Hour), "node bkp newest archive one, 5h0m0s old\n"},
		{"stale", dir, taken.Add(50 * time.Hour), "node bkp newest archive one is 50h0m0s old, past two daily " +
			"runs; billet-node-backup.timer may have stopped firing\n"},
		{"none", f.paths.etcCeph, taken, "node bkp no archive under " + f.paths.etcCeph +
			"; the node's host has no backup\n"},
		{"no directory", filepath.Join(f.root, "absent"), taken, ""},
	} {
		var out bytes.Buffer

		reportNodeBackupAge(cli.Env{Stdout: &out}, tc.dir, tc.now)

		if out.String() != tc.want {
			t.Errorf("%s: the check said %q, want %q", tc.name, out.String(), tc.want)
		}
	}
}

// ONLY CEPHADM'S UNITS FOR THIS CLUSTER ARE TAKEN from /etc/systemd/system: its
// template, target and the target's wants, ceph.target and what enables it, and
// nothing of another cluster's or the host's own.
func TestOnlyTheClustersUnitsAreTaken(t *testing.T) {
	sel := unitSelector(testFSID)
	other := "11111111-2222-3333-4444-555555555555"

	for rel, want := range map[string]bool{
		"ceph-" + testFSID + "@.service":                                         true,
		"ceph-" + testFSID + ".target":                                           true,
		"ceph-" + testFSID + ".target.wants":                                     true,
		"ceph-" + testFSID + ".target.wants/ceph-" + testFSID + "@osd.0.service": true,
		"ceph.target": true,
		"ceph.target.wants/ceph-" + testFSID + ".target": true,
		"multi-user.target.wants/ceph.target":            true,
		"multi-user.target.wants/ssh.service":            false,
		"ceph-" + other + "@.service":                    false,
		"ceph.target.wants/ceph-" + other + ".target":    false,
		"sshd.service": false,
	} {
		if take, _, _ := sel(rel, fakeEntry{}); take != want {
			t.Errorf("%s: taken %v, want %v", rel, take, want)
		}
	}
}
