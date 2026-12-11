package host

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostarchive"
)

// THE CHECK SAYS HOW OLD THE NEWEST ARCHIVE IS, warns past a day and the night's window
// (27 h, #1696), cannot tell for one dated past this host's clock, says when there is none,
// and says nothing on a host with no packaged directory.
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
		{"a day and the window", dir, taken.Add(27 * time.Hour), "node bkp newest archive one, 27h0m0s old\n"},
		{"stale", dir, taken.Add(27*time.Hour + time.Minute), "node bkp newest archive one is 27h1m0s old, past " +
			"a day and the night's window; the host missed a night's backup, or billet-node-backup.timer " +
			"stopped firing\n"},
		{"dated ahead of the clock", dir, taken.Add(-10 * time.Minute), "node bkp UNCHECKED: newest archive one " +
			"is dated 10m0s after this host's clock\n"},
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
// --out, before the monitor is touched. It is no such archive, and the run goes on, past
// the bound, dated past this host's clock, not verifying whole, or not held by the bucket
// the configuration names; and a negative bound is refused.
func TestANodeBackupUnlessNewerThanSkipsANightsSecondRun(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	dir := filepath.Join(f.root, "node-backups")
	taken := time.Date(2026, 12, 8, 2, 7, 0, 0, time.UTC)

	run := func(name string, at time.Time) string {
		t.Helper()

		var out bytes.Buffer

		if err := runNodeBackup(t.Context(), cli.Env{Stdout: &out}, nodeBackupOptions{configPath: f.config,
			out: filepath.Join(dir, name), noUpload: true, unlessNewerThan: 4 * time.Hour}, f.paths, f.ceph,
			func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}

		return out.String()
	}

	took := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))

		return err == nil
	}

	run("first", taken)

	f.ceph.calls = nil

	if out := run("second", taken.Add(30*time.Minute)); out != "skip     newest archive first is 30m0s old, within "+
		"--unless-newer-than 4h0m0s\n" || took("second") || len(f.ceph.calls) != 0 {
		t.Errorf("a second run in the night said %q, took %t and asked %v", out, took("second"), f.ceph.calls)
	}

	// DATED PAST THIS HOST'S CLOCK: could not tell, so the run goes on.
	if out := run("behind", taken.Add(-time.Hour)); !took("behind") ||
		!strings.Contains(out, "newest archive first is dated 1h0m0s after this host's clock; taking one") {
		t.Errorf("a run behind its newest archive's date took %t and said %q", took("behind"), out)
	}

	// THE NEXT NIGHT, past the bound, the run is taken.
	run("next", taken.Add(24*time.Hour))

	if !took("next") {
		t.Error("the next night's run took no archive")
	}

	// AN ARCHIVE THAT DOES NOT VERIFY is none: its group's first part made empty.
	parts, err := filepath.Glob(filepath.Join(dir, "next", "*.tar.gz.000"))
	if err != nil || len(parts) == 0 {
		t.Fatalf("the archive's parts: %v %v", parts, err)
	}

	if err := os.Truncate(parts[0], 0); err != nil {
		t.Fatal(err)
	}

	if out := run("again", taken.Add(24*time.Hour+30*time.Minute)); !took("again") ||
		!strings.Contains(out, "newest archive next does not verify") {
		t.Errorf("a run beside an archive that does not verify took %t and said %q", took("again"), out)
	}

	// A NEGATIVE BOUND IS NO BOUND, and refused.
	if err := NodeBackup(t.Context(), cli.Env{Stdout: &bytes.Buffer{}}, []string{"--out", filepath.Join(dir, "x"),
		"--unless-newer-than", "-1h"}); err == nil || !strings.Contains(err.Error(), "zero or more") {
		t.Errorf("a negative bound answered %v", err)
	}
}

// A NIGHT'S ARCHIVE THE BUCKET DOES NOT HOLD IS RETAKEN (#1696): where the configuration
// names a bucket, a skip needs the bucket to hold the newest archive, asked as the prune
// asks, since nothing uploads an archive whose upload failed; once the bucket holds it,
// the next slot skips.
func TestANodeBackupUnlessNewerThanNeedsTheBucketToHoldIt(t *testing.T) {
	asRoot(t)

	f := newCephHostFixture(t)
	dir := filepath.Join(f.root, "node-backups")
	taken := time.Date(2026, 12, 8, 2, 7, 0, 0, time.UTC)

	body, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}

	withBucket := filepath.Join(f.root, "with-bucket.yaml")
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

	run := func(name string, at time.Time, noUpload bool) string {
		t.Helper()

		var out bytes.Buffer

		if err := runNodeBackup(t.Context(), cli.Env{Stdout: &out}, nodeBackupOptions{configPath: withBucket,
			out: filepath.Join(dir, name), noUpload: noUpload, unlessNewerThan: 4 * time.Hour}, f.paths, f.ceph,
			func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}

		return out.String()
	}

	// TAKEN, NOT UPLOADED: the next slot asks the bucket, which does not hold it.
	run("first", taken, true)

	if out := run("second", taken.Add(30*time.Minute), false); !strings.Contains(out,
		"the bucket does not hold newest archive first") {
		t.Errorf("a slot after an archive the bucket does not hold said %q", out)
	}

	if _, err := os.Stat(filepath.Join(dir, "second")); err != nil {
		t.Errorf("the slot took no archive: %v", err)
	}

	// NOW HELD: the next slot skips.
	if out := run("third", taken.Add(time.Hour), false); !strings.HasPrefix(out, "skip     newest archive second") {
		t.Errorf("a slot after an archive the bucket holds said %q", out)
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

		// AND WHO OWNS EACH FILE, AND ITS MODE, which the account and umask a test runs
		// under decide.
		out = regexp.MustCompile(`"(uid|gid)": \d+`).ReplaceAllString(out, `"$1": 0`)
		out = regexp.MustCompile(`"(user|group)": "[^"]*"`).ReplaceAllString(out, `"$1": "root"`)
		out = regexp.MustCompile(`"mode": \d+`).ReplaceAllString(out, `"mode": 0`)

		compareFixture(t, "node-backup", name, out)
	}

	fixtureSetIs(t, "node-backup", names)
}
