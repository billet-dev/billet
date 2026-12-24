package idlestopmark

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A RECORD WRITTEN IS READ BACK WHOLE, and removed is gone; a second removal is no error.
func TestARecordIsWrittenReadAndRemoved(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	m := New(testBoot, "i-0123456789abcdef0", time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC))

	if err := Write(dir, m); err != nil {
		t.Fatalf("Write: %v", err)
	}

	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the record is %v (%v), want its owner's alone", info, err)
	}

	got, found, err := Read(dir)
	if err != nil || !found || got != m {
		t.Fatalf("Read = %+v, %v, %v; want %+v", got, found, err, m)
	}

	for range 2 {
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove: %v", err)
		}
	}

	if _, found, err := Read(dir); err != nil || found {
		t.Errorf("a removed record reads %v, %v; want none, proved", found, err)
	}
}

// NONE IS THERE ONLY WHERE NONE IS PROVED: an empty directory, or no directory, which no server
// wrote a record in; anything else that is not a record is unreadable, never none, and quotes
// nothing it holds.
func TestOnlyWhatIsProvedAbsentIsNoRecord(t *testing.T) {
	t.Parallel()

	if _, found, err := Read(t.TempDir()); err != nil || found {
		t.Errorf("an empty directory: %v, %v; want none", found, err)
	}

	if _, found, err := Read(filepath.Join(t.TempDir(), "gone")); err != nil || found {
		t.Errorf("no directory: %v, %v; want none", found, err)
	}

	for name, stage := range map[string]func(t *testing.T, dir string){
		"a member billet never writes": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.TrimSuffix(wholeRecord, "}")+`,"hush":1}`)
		},
		"a member named twice": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.TrimSuffix(wholeRecord, "}")+`,"boot_id":"8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5d"}`)
		},
		"a member spelled in other case": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, `"boot_id"`, `"Boot_ID"`, 1))
		},
		"a member missing": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, `{"schema":1,"boot_id":"8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c","began_at":"2026-12-20T03:00:00Z"}`)
		},
		"a closing delimiter after the record": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, wholeRecord+"}")
		},
		"a boot of no kernel's shape": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c", "boot-1", 1))
		},
		"an instance of no EC2 shape": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, "i-0123456789abcdef0", "hush", 1))
		},
		"another schema": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, `"schema":1`, `"schema":2`, 1))
		},
		"a schema spelled as a string": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, `"schema":1`, `"schema":"1"`, 1))
		},
		"a vertical tab after the record": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, wholeRecord+"\v")
		},
		"a non-breaking space after the record": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, wholeRecord+"\u00a0")
		},
		"a schema spelled as a fraction": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Replace(wholeRecord, `"schema":1`, `"schema":1.0`, 1))
		},
		"a time in another zone": func(t *testing.T, dir string) {
			t.Helper()
			// A TIME THE PARSER TAKES and New never writes, since New writes UTC.
			write(t, dir, strings.Replace(wholeRecord, `"2026-12-20T03:00:00Z"`, `"2026-12-20T04:00:00+01:00"`, 1))
		},
		"two records": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, wholeRecord+wholeRecord)
		},
		"not JSON": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, "hush")
		},
		"larger than a record": func(t *testing.T, dir string) {
			t.Helper()
			write(t, dir, strings.Repeat("hush", limit))
		},
		"a link": func(t *testing.T, dir string) {
			t.Helper()
			// A RECORD WHOLE AT ITS END, so only refusing the link refuses it.
			elsewhere := t.TempDir()
			if err := Write(elsewhere, New(testBoot, testInstance, time.Now())); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(elsewhere, FileName)
			if err := os.Symlink(target, filepath.Join(dir, FileName)); err != nil {
				t.Fatal(err)
			}
		},
		"a directory": func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Mkdir(filepath.Join(dir, FileName), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := t.TempDir()
		stage(t, dir)

		_, found, err := Read(dir)
		if !errors.Is(err, ErrNotARecord) || !errors.Is(err, ErrUnreadable) || found {
			t.Errorf("%s: %v, %v; want no record of billet's, and so unreadable", name, found, err)
		}

		if err != nil && strings.Contains(err.Error(), "hush") {
			t.Errorf("%s: the refusal quotes the record: %v", name, err)
		}
	}

	// A DIRECTORY THAT IS A LINK, to one holding a whole record: only refusing the link refuses it.
	behind := t.TempDir()
	write(t, behind, wholeRecord)

	link := filepath.Join(t.TempDir(), "server")
	if err := os.Symlink(behind, link); err != nil {
		t.Fatal(err)
	}

	if _, found, err := Read(behind); err != nil || !found {
		t.Fatalf("the record behind the link does not read whole (%v, %v), so the link's case proves nothing", found, err)
	}

	if _, found, err := Read(link); !errors.Is(err, ErrNotARecord) || found {
		t.Errorf("a directory that is a link: %v, %v; want no record of billet's", found, err)
	}
}

// WHAT COULD NOT BE EXAMINED IS UNREADABLE AND NEVER CALLED NO RECORD: it may be billet's own, so
// a controller neither writes over it nor removes it, and asks again.
func TestWhatCannotBeExaminedIsNotCalledNoRecord(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a file its mode refuses to others")
	}

	dir := t.TempDir()
	write(t, dir, wholeRecord)

	if err := os.Chmod(filepath.Join(dir, FileName), 0); err != nil {
		t.Fatal(err)
	}

	_, found, err := Read(dir)
	if !errors.Is(err, ErrUnreadable) || errors.Is(err, ErrNotARecord) || found {
		t.Errorf("a record its mode refuses to read: %v, %v; want unreadable and not called no record", found, err)
	}
}

// THE PACKAGED DIRECTORY IS ONE HOWEVER IT IS SPELLED, and no other directory is.
func TestThePackagedDirectoryIsOneHoweverSpelled(t *testing.T) {
	t.Parallel()

	for dir, want := range map[string]bool{
		ServerDir: true, ServerDir + "/": true, Dir: false, "/var/lib/billet//server": true, "/var/lib/billet/./server/": true,
		"/var/lib/billet/server2": false, "var/lib/billet/server": false, "/srv/billet/server": false, "": false,
	} {
		if got := Packaged(dir); got != want {
			t.Errorf("Packaged(%q) = %t, want %t", dir, got, want)
		}
	}
}

// A RECORD IS KEPT ON THE ROOT'S FILESYSTEM ALONE (#2413): a directory of another, or one that cannot
// be examined, is refused.
func TestARecordsDirectoryIsOnTheRootsFilesystem(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := OnFilesystemOf(filepath.Dir(dir), dir); err != nil {
		t.Errorf("a directory of its root's filesystem: %v", err)
	}

	// THE DEVICE FILESYSTEM is one of its own on every platform billet runs on.
	if err := OnFilesystemOf(dir, "/dev"); err == nil || !strings.Contains(err.Error(), "apart from") {
		t.Errorf("a directory of another filesystem: %v, want refused", err)
	}

	missing := filepath.Join(dir, "missing")
	if err := OnFilesystemOf(dir, missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no directory: %v, want refused", err)
	}

	if err := OnFilesystemOf(missing, dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no root: %v, want refused", err)
	}
}

// A FLUSH TOUCHES NOTHING IN ITS DIRECTORY, and no directory is nothing to flush.
func TestAFlushRemovesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write(t, dir, wholeRecord)

	if err := Flush(dir); err != nil {
		t.Fatal(err)
	}

	if _, found, err := Read(dir); err != nil || !found {
		t.Errorf("a flush took the record away: %v, %v", found, err)
	}

	if err := Flush(filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Errorf("no directory: %v; want nothing to flush", err)
	}
}

// A RECORD THAT NAMES NOTHING IS NEVER WRITTEN.
func TestARecordThatNamesNothingIsNotWritten(t *testing.T) {
	t.Parallel()

	for _, m := range []Mark{New("", testInstance, time.Now()), New(testBoot, "", time.Now()),
		New("boot-1", testInstance, time.Now()), New(testBoot, "i-hush", time.Now())} {
		if err := Write(t.TempDir(), m); err == nil {
			t.Errorf("Write(%+v) wrote a record naming nothing", m)
		}
	}
}

func write(t *testing.T, dir, body string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A boot and an instance as the kernel and EC2 spell them, and a whole record of them.
const (
	testBoot     = "8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c"
	testInstance = "i-0123456789abcdef0"
	wholeRecord  = `{"schema":1,"boot_id":"8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c","began_at":"2026-12-20T03:00:00Z","instance":"i-0123456789abcdef0"}`
)

// A REMOVAL GOES THROUGH THE DIRECTORY AS READ OPENS IT: a link at the directory is never followed
// to remove what is behind it, and a removal of a record already gone still flushes, so it finishes
// one whose flush an earlier removal could not.
func TestARemovalFollowsNoLinkAndFlushesEvenWhenGone(t *testing.T) {
	t.Parallel()

	behind := t.TempDir()
	write(t, behind, wholeRecord)

	link := filepath.Join(t.TempDir(), "server")
	if err := os.Symlink(behind, link); err != nil {
		t.Fatal(err)
	}

	if err := Remove(link); err == nil {
		t.Error("a removal through a linked directory was taken")
	}

	if _, found, err := Read(behind); err != nil || !found {
		t.Errorf("a removal through a linked directory removed what is behind it (%v, %v)", found, err)
	}

	dir := t.TempDir()
	if err := Remove(dir); err != nil {
		t.Errorf("a removal of a record already gone: %v", err)
	}

	if err := Remove(filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Errorf("a removal from no directory: %v", err)
	}
}

// A NEW RECORD NEVER REPLACES WHAT IS AT ITS NAME: a stop publishes into a vacant name alone.
func TestANewRecordReplacesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := Write(dir, New(testBoot, testInstance, time.Now())); err != nil {
		t.Fatalf("a new record into a vacant name: %v", err)
	}

	if _, found, err := Read(dir); err != nil || !found {
		t.Fatalf("the new record does not read: %v, %v", found, err)
	}

	foreign := t.TempDir()
	write(t, foreign, "hush")

	if err := Write(foreign, New(testBoot, testInstance, time.Now())); !errors.Is(err, fs.ErrExist) {
		t.Errorf("a new record over something there: %v; want fs.ErrExist", err)
	}

	if _, _, err := Read(foreign); !errors.Is(err, ErrNotARecord) {
		t.Errorf("what was there was replaced: %v; want it kept, no record", err)
	}
}

// A FLUSH OF A DIRECTORY THAT IS A LINK FOLLOWS NOTHING, and says it is no directory billet keeps a
// record in, so a controller knows nothing of its own is there to flush.
func TestAFlushOfALinkIsNoRecord(t *testing.T) {
	t.Parallel()

	link := filepath.Join(t.TempDir(), "server")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}

	if err := Flush(link); !errors.Is(err, ErrNotARecord) {
		t.Errorf("a flush of a directory that is a link: %v; want no record of billet's", err)
	}
}

// A RECORD MAY NAME WHEN EC2 LAST STARTED ITS HOST, read back as written, and proves a later start of that
// instance alone; one that names it in any other shape is no record.
func TestARecordNamesWhenItsHostWasStarted(t *testing.T) {
	t.Parallel()

	started := time.Date(2026, 12, 23, 22, 53, 11, 0, time.UTC)
	plain := New("8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c", "i-0123456789abcdef0", started.Add(time.Hour))
	m := plain.WithStart(started)
	dir := t.TempDir()

	if err := Write(dir, m); err != nil {
		t.Fatal(err)
	}

	got, found, err := Read(dir)
	if err != nil || !found || got != m || got.EC2StartedAt != "2026-12-23T22:53:11Z" {
		t.Fatalf("read back %+v, %t, %v; want %+v", got, found, err, m)
	}

	for name, c := range map[string]struct {
		m        Mark
		instance string
		at       time.Time
		want     bool
	}{
		"a later start":       {m, m.Instance, started.Add(time.Second), true},
		"the same start":      {m, m.Instance, started, false},
		"an earlier start":    {m, m.Instance, started.Add(-time.Second), false},
		"another instance":    {m, "i-0fedcba9876543210", started.Add(time.Hour), false},
		"a record without it": {plain, m.Instance, started.Add(time.Hour), false},
	} {
		if c.m.StartedSince(c.instance, c.at) != c.want {
			t.Errorf("%s: want %t", name, c.want)
		}
	}

	for _, value := range []string{`""`, `"soon"`, `"0001-01-01T00:00:00Z"`, `"2026-12-23T22:53:11.0Z"`, `1`, `null`,
		`"2026-12-23T22:53:11Z","ec2_started_at":"2026-12-23T22:53:11Z"`} {
		body := wholeRecord[:len(wholeRecord)-1] + `,"ec2_started_at":` + value + `}`
		if m, err := decode([]byte(body)); err == nil {
			t.Errorf("a start of %s was read as %+v", value, m)
		}
	}

	// NEVER IN A NEEDED MEMBER'S PLACE.
	if m, err := decode([]byte(`{"schema":1,"boot_id":"8b1e2c4a-3f5d-4e6b-9a7c-0d1e2f3a4b5c",` +
		`"began_at":"2026-12-20T03:00:00Z","ec2_started_at":"2026-12-23T22:53:11Z"}`)); err == nil {
		t.Errorf("a record naming no instance was read as %+v", m)
	}
}
