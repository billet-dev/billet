package host

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/hostarchive"
)

// THE CHECK SAYS HOW OLD THE NEWEST ARCHIVE IS, warns past a day and the night's window
// (26 h, #1696), says when there is none, and says nothing on a host with no packaged
// directory.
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
		{"a day and the window", dir, taken.Add(26 * time.Hour), "node bkp newest archive one, 26h0m0s old\n"},
		{"stale", dir, taken.Add(26*time.Hour + time.Minute), "node bkp newest archive one is 26h1m0s old, past " +
			"a day and the night's window; the host missed a night's backup, or billet-node-backup.timer " +
			"stopped firing\n"},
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

// A RUN THE NIGHT ALREADY TOOK IS NOT TAKEN AGAIN (#1696): the timer asks at every slot of
// the night's window, and --unless-newer-than skips while an archive within it is beside
// --out, before the monitor is touched; past it, or with nothing beside --out that reads as
// an archive, the run goes on.
func TestANodeBackupUnlessNewerThanSkipsANightsSecondRun(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	dir := filepath.Join(f.root, "node-backups")
	taken := time.Date(2026, 12, 8, 2, 7, 0, 0, time.UTC)

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(dir, "first"), noUpload: true}, f.paths, f.ceph, func() time.Time { return taken }); err != nil {
		t.Fatal(err)
	}

	f.ceph.calls = nil

	var out bytes.Buffer

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &out}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(dir, "second"), noUpload: true, unlessNewerThan: 20 * time.Hour}, f.paths, f.ceph,
		func() time.Time { return taken.Add(30 * time.Minute) }); err != nil {
		t.Fatal(err)
	}

	if want := "skip     newest archive first is 30m0s old, within --unless-newer-than 20h0m0s\n"; out.String() != want {
		t.Errorf("a second run in the night said %q, want %q", out.String(), want)
	}

	if _, err := os.Stat(filepath.Join(dir, "second")); !errors.Is(err, fs.ErrNotExist) || len(f.ceph.calls) != 0 {
		t.Errorf("a skipped run wrote %v or asked %v", err, f.ceph.calls)
	}

	// THE NEXT NIGHT, past the bound, the run is taken.
	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(dir, "next"), noUpload: true, unlessNewerThan: 20 * time.Hour}, f.paths, f.ceph,
		func() time.Time { return taken.Add(24 * time.Hour) }); err != nil {
		t.Fatal(err)
	}

	if _, err := hostarchive.ReadManifest(filepath.Join(dir, "next")); err != nil {
		t.Errorf("the next night's run took no archive: %v", err)
	}

	// AN ARCHIVE WHOSE MANIFEST DOES NOT READ IS NONE: the run goes on.
	other := filepath.Join(f.root, "other-backups")
	if err := os.MkdirAll(filepath.Join(other, "broken"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(other, "broken", hostarchive.EntryManifest), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
		out: filepath.Join(other, "taken"), noUpload: true, unlessNewerThan: 20 * time.Hour}, f.paths, f.ceph,
		func() time.Time { return taken }); err != nil {
		t.Fatal(err)
	}

	if _, err := hostarchive.ReadManifest(filepath.Join(other, "taken")); err != nil {
		t.Errorf("a run beside an unreadable archive took none: %v", err)
	}
}

// THE HOST ROLE'S HEALTH ALERT READS A NODE ARCHIVE'S MANIFEST AS THE COMMAND WRITES IT
// (#1696): each fixture is the manifest.json `billet node backup` wrote at a steered clock,
// with this host's name and the test's temporary root replaced by fixed ones, compared on
// every run (BILLET_UPDATE_FIXTURES=1 rewrites them). The alert reads its created_at.
func TestTheNodeBackupFixturesAreTheCommandsManifests(t *testing.T) {
	asRoot(t)

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	names := []string{}

	for name, taken := range map[string]time.Time{
		"taken":      time.Date(2026, 12, 8, 2, 7, 0, 0, time.UTC),
		"next-night": time.Date(2026, 12, 9, 2, 31, 0, 0, time.UTC),
	} {
		names = append(names, name)

		f := newCephHostFixture(t)
		dir := filepath.Join(f.root, "node-backups", "archive")

		if err := runNodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, nodeBackupOptions{configPath: f.config,
			out: dir, noUpload: true}, f.paths, f.ceph, func() time.Time { return taken }); err != nil {
			t.Fatal(err)
		}

		raw, err := os.ReadFile(filepath.Join(dir, hostarchive.EntryManifest))
		if err != nil {
			t.Fatal(err)
		}

		out := strings.ReplaceAll(string(raw), f.root, "/ROOT")
		if host != "" {
			out = strings.ReplaceAll(out, `"hostname": "`+host+`"`, `"hostname": "node-1"`)
			out = strings.ReplaceAll(out, `"hostname":"`+host+`"`, `"hostname":"node-1"`)
		}

		// WHAT THE ARCHIVE'S BYTES CAME OUT AS, which a temporary tree's times change, and the
		// fixture's own deployment: fixed spellings, as the other fixtures' digests are.
		out = regexp.MustCompile(`"sha256": "[0-9a-f]{64}"`).ReplaceAllString(out, `"sha256": "<sha256>"`)
		out = regexp.MustCompile(`"size": \d+`).ReplaceAllString(out, `"size": 0`)
		out = regexp.MustCompile(`"deployment": "[0-9a-f]{32}"`).ReplaceAllString(out,
			`"deployment": "00000000000000000000000000000000"`)

		compareFixture(t, "node-backup", name, out)
	}

	fixtureSetIs(t, "node-backup", names)
}
