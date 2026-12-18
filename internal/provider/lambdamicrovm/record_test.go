package lambdamicrovm

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/provider"
)

// A LOST RECORDS DIRECTORY IS NO INVENTORY (#2263): its listing and every read of a record in it is
// an error, never an empty list or a record absent.
func TestALostRecordsDirectoryIsNoInventory(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)
	if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(rs.dir); err != nil {
		t.Fatal(err)
	}

	if names, err := rs.names(); err == nil {
		t.Errorf("a lost directory listed as %v, want an error", names)
	}

	if _, found, err := rs.get("billet-ws-one"); err == nil || found {
		t.Errorf("a record in a lost directory: found %v, %v; want an error", found, err)
	}

	bs := builds(testRecords(t))
	if err := os.RemoveAll(bs.dir); err != nil {
		t.Fatal(err)
	}

	if _, found, err := bs.get("billet-ws-one"); err == nil || found {
		t.Errorf("a build in a lost directory: found %v, %v; want an error", found, err)
	}
}

// A LINK IN A RECORDS' DIRECTORY'S PLACE IS NO INVENTORY (#2263), whether to another store's directory
// or back to its own: the directory is opened never through a link.
func TestALinkInARecordsDirectorysPlaceIsNoInventory(t *testing.T) {
	t.Parallel()

	for name, target := range map[string]func(t *testing.T, moved string) string{
		"to its own directory, moved aside": func(t *testing.T, moved string) string {
			t.Helper()

			return moved
		},
		"to another store's": func(t *testing.T, _ string) string {
			t.Helper()

			return testRecords(t).dir
		},
	} {
		rs := testRecords(t)
		if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
			t.Fatal(err)
		}

		if err := os.Rename(rs.dir, rs.dir+".moved"); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(target(t, rs.dir+".moved"), rs.dir); err != nil {
			t.Fatal(err)
		}

		if names, err := rs.names(); err == nil {
			t.Errorf("a link %s: listed as %v, want an error", name, names)
		}

		if _, found, err := rs.get("billet-ws-two"); err == nil || found {
			t.Errorf("a link %s: a record never written read found %v, %v; want an error, never absent", name,
				found, err)
		}
	}
}

// A LINK AT THE STORES' SHARED PARENT IS NO INVENTORY EITHER (#2263): another directory's empty stores
// behind it list nothing, read nothing absent, and refuse the start.
func TestALinkAtTheStoresParentIsNoInventory(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	stores := storesOf(state)

	if err := establish(state, stores...); err != nil {
		t.Fatal(err)
	}

	if err := stores[0].put(testRecord(t, "billet-ws-one")); err != nil {
		t.Fatal(err)
	}

	parent := filepath.Dir(stores[0].dir)
	if err := os.Rename(parent, parent+".moved"); err != nil {
		t.Fatal(err)
	}

	other := filepath.Join(t.TempDir(), "lambda-microvm")
	for _, rs := range storesOf(filepath.Dir(other)) {
		if err := rs.make(); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(other, parent); err != nil {
		t.Fatal(err)
	}

	if names, err := stores[0].names(); err == nil {
		t.Errorf("stores behind a linked parent listed as %v, want an error", names)
	}

	if _, found, err := stores[0].get("billet-ws-one"); err == nil || found {
		t.Errorf("a record behind a linked parent: found %v, %v; want an error", found, err)
	}

	if err := establish(state, stores...); err == nil {
		t.Error("a start over a linked parent was admitted")
	}

	// AN OLDER NODE OVER A LINKED PARENT, never said made: refused at its first start, as every later
	// one would refuse it, and never said made.
	older := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "lambda-microvm")

	for _, rs := range storesOf(filepath.Dir(elsewhere)) {
		if err := os.MkdirAll(rs.dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(elsewhere, filepath.Join(older, "lambda-microvm")); err != nil {
		t.Fatal(err)
	}

	if err := establish(older, storesOf(older)...); err == nil {
		t.Error("an older node over a linked parent was admitted at its first start")
	}

	if _, err := os.Stat(filepath.Join(older, establishedName)); !os.IsNotExist(err) {
		t.Errorf("an older node over a linked parent was said made: %v", err)
	}

	// A FRESH NODE OVER A LINKED PARENT, its target empty: refused before anything is made through it.
	fresh := t.TempDir()
	empty := filepath.Join(t.TempDir(), "lambda-microvm")

	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(empty, filepath.Join(fresh, "lambda-microvm")); err != nil {
		t.Fatal(err)
	}

	if err := establish(fresh, storesOf(fresh)...); err == nil {
		t.Error("a fresh node over a linked parent was admitted")
	}

	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		t.Errorf("a refused fresh start made %d entries through the link (%v), want none", len(entries), err)
	}
}

// A RELEASE THAT GIVES A RECORDS' DIRECTORY AN IDENTITY CAN BE ROLLED BACK FROM: this one lists past
// the identity's file, never refusing it as no record (#2263).
func TestAnIdentitysFileIsListedPast(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)
	if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(rs.dir, storeIDName), []byte(strings.Repeat("ab", 32)), 0o600); err != nil {
		t.Fatal(err)
	}

	if names, err := rs.names(); err != nil || !slices.Equal(names, []string{"billet-ws-one"}) {
		t.Errorf("a directory holding an identity's file listed as %v, %v; want its one record", names, err)
	}
}

// A PROVIDER WHOSE RECORDS ARE LOST answers neither its inventory nor a teardown from their absence
// (#2263): List and Find fail, Destroy is requested with an error, never stopped, and a provider made
// anew over the loss is refused.
func TestAProviderWhoseRecordsAreLostAnswersNothingFromTheirAbsence(t *testing.T) {
	t.Parallel()

	// EACH STORE LOST WITH ITS OWN WORK IN IT ALONE: a run's, or a golden build's with no run beside it,
	// so nothing the other store holds is what makes the listing fail.
	for lost, start := range map[string]func(t *testing.T) (*Provider, string){
		"runs": func(t *testing.T) (*Provider, string) {
			t.Helper()

			r := newRig(t)
			spec := browserSpec(t, "billet-ws-runs", nil)

			if _, err := r.launch(t, spec); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { r.p.dropConns(spec.Name) })

			return r.p, spec.Name
		},
		"builds": func(t *testing.T) (*Provider, string) {
			t.Helper()

			br := newBuildRig(t)
			if _, err := br.launchBuild(t); err != nil {
				t.Fatal(err)
			}

			return br.p, testBuilder
		},
	} {
		p, name := start(t)

		if err := os.RemoveAll(filepath.Join(p.cfg.StateDir, "lambda-microvm", lost)); err != nil {
			t.Fatal(err)
		}

		if insts, err := p.List(t.Context()); err == nil {
			t.Errorf("%s lost: List answered %d instances, want an error", lost, len(insts))
		}

		if _, found, err := p.Find(t.Context(), name); err == nil {
			t.Errorf("%s lost: Find answered found %v, want an error", lost, found)
		}

		if td, err := p.Destroy(t.Context(), name); err == nil || td != provider.TeardownRequested {
			t.Errorf("%s lost: Destroy answered %v, %v; want requested with an error", lost, td, err)
		}

		if _, err := New(p.cfg); err == nil || !strings.Contains(err.Error(), establishedName) {
			t.Errorf("%s lost: a new provider over it: %v, want it refused naming %s", lost, err, establishedName)
		}
	}
}

// A NAME WITH NO RECORD IN DIRECTORIES THAT ARE THERE IS DESTROYED AT ONCE: billet removes a record only
// on its MicroVM's proof, and writes it before its run, so none ran or the one that did ended.
func TestANameWithNoRecordInTheNodesDirectoriesIsStopped(t *testing.T) {
	t.Parallel()

	r := newRig(t)

	if td, err := r.p.Destroy(t.Context(), "billet-ws-never"); err != nil || td != provider.TeardownStopped {
		t.Errorf("a name never recorded: %v, %v; want stopped", td, err)
	}
}

// A DIRECTORY REMOVED WHILE IT IS OPEN reads nothing absent and lists nothing (#2263): what is missing
// once it is open is proved against its descriptor's still being linked, which a removed one is not.
func TestADirectoryRemovedWhileOpenReadsNothingAbsent(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)
	if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
		t.Fatal(err)
	}

	rs.opened = func() {
		if err := os.RemoveAll(rs.dir); err != nil {
			t.Error(err)
		}
	}

	if _, found, err := rs.get("billet-ws-one"); err == nil || found {
		t.Errorf("a record of a directory removed once open: found %v, %v; want an error", found, err)
	}

	again := testRecords(t)
	again.opened = func() {
		if err := os.RemoveAll(again.dir); err != nil {
			t.Error(err)
		}
	}

	if names, err := again.names(); err == nil {
		t.Errorf("a directory removed once open listed as %v, want an error", names)
	}
}

// NOTHING THE STORE READS BLOCKS ON A FIFO (#2263): a marker or a record that is one is refused, never
// waited on.
func TestAFIFOInTheStoresPlaceIsRefusedNotWaitedOn(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(state, establishedName), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() { done <- establish(state, storesOf(state)...) }()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO as the marker was taken for one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO as the marker was waited on")
	}

	rs := testRecords(t)
	if err := syscall.Mkfifo(rs.path("billet-ws-one"), 0o600); err != nil {
		t.Fatal(err)
	}

	go func() {
		_, _, err := rs.get("billet-ws-one")
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO as a record was taken for one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO as a record was waited on")
	}
}

// storesOf is a node's two stores under state, as New names them.
func storesOf(state string) []records {
	return []records{
		{dir: filepath.Join(state, "lambda-microvm", "runs")},
		{dir: filepath.Join(state, "lambda-microvm", "builds")},
	}
}

// THE RECORDS' DIRECTORIES ARE ESTABLISHED ONCE (#2263): made and said the first time; once said, a
// directory gone refuses the start, with its remedy, and is never made anew.
func TestTheRecordsDirectoriesAreEstablishedOnce(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	stores := storesOf(state)

	if err := establish(state, stores...); err != nil {
		t.Fatalf("a fresh node: %v", err)
	}

	if _, err := os.Stat(filepath.Join(state, establishedName)); err != nil {
		t.Fatalf("a fresh node's marker: %v", err)
	}

	if err := establish(state, stores...); err != nil {
		t.Fatalf("a restart over its own directories: %v", err)
	}

	built := stores[1]
	if err := os.RemoveAll(built.dir); err != nil {
		t.Fatal(err)
	}

	if err := establish(state, stores...); err == nil || !strings.Contains(err.Error(), built.dir) ||
		!strings.Contains(err.Error(), "reconcile it by hand") {
		t.Fatalf("a restart over a lost directory: %v, want it refused naming it and the remedy", err)
	}

	if _, err := os.Stat(built.dir); !os.IsNotExist(err) {
		t.Errorf("a refused start made the lost directory anew: %v", err)
	}
}

// A MARKER OF A LATER SCHEMA IS ONE (#2263): a node rolled back from a release that writes one still
// finds its directories were made.
func TestAMarkerOfALaterSchemaIsOne(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	stores := storesOf(state)

	if err := establish(state, stores...); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(state, establishedName), []byte(`{"schema":2,"stores":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(stores[0].dir); err != nil {
		t.Fatal(err)
	}

	if err := establish(state, stores...); err == nil || !strings.Contains(err.Error(), "reconcile it by hand") {
		t.Errorf("a later schema's marker over a lost directory: %v, want it refused as made", err)
	}
}

// A NODE FROM BEFORE THE MARKER HAS BOTH DIRECTORIES OR NEITHER (#2263): both are adopted and said made;
// one alone is a store already lost, refused, and neither directory nor the marker is made.
func TestANodeFromBeforeTheMarkerHasBothDirectoriesOrNeither(t *testing.T) {
	t.Parallel()

	older := t.TempDir()

	// AS AN OLDER NODE MADE THEM: root's alone.
	for _, rs := range storesOf(older) {
		if err := os.MkdirAll(rs.dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := establish(older, storesOf(older)...); err != nil {
		t.Fatalf("a node from before the marker: %v", err)
	}

	if _, err := os.Stat(filepath.Join(older, establishedName)); err != nil {
		t.Errorf("a node from before the marker was not said made: %v", err)
	}

	partial := t.TempDir()
	stores := storesOf(partial)

	if err := os.MkdirAll(stores[0].dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := establish(partial, stores...); err == nil || !strings.Contains(err.Error(), "already lost") {
		t.Fatalf("a node from before the marker with one directory: %v, want it refused", err)
	}

	if _, err := os.Stat(stores[1].dir); !os.IsNotExist(err) {
		t.Errorf("a refused start made the missing directory: %v", err)
	}

	if _, err := os.Stat(filepath.Join(partial, establishedName)); !os.IsNotExist(err) {
		t.Errorf("a refused start said the stores made: %v", err)
	}
}

// testRecord is a whole record for name.
func testRecord(t *testing.T, name string) *record {
	t.Helper()

	token, err := newToken()
	if err != nil {
		t.Fatal(err)
	}

	return &record{
		Schema: recordSchema, Name: name, Session: strings.Repeat("a", 32), Token: token,
		Image: "arn:aws:lambda:us-west-2:111122223333:microvm-image:browser", ImageVersion: "1.0", MaxSeconds: 3600,
		Ingress: []string{"ingress"}, Egress: []string{"egress"}, Payload: `{"digest":"d"}`,
		Secret:     hex.EncodeToString(make([]byte, 32)),
		Credential: hex.EncodeToString([]byte(strings.Repeat("c", 32))),
	}
}

func testRecords(t *testing.T) records {
	t.Helper()

	rs := records{dir: filepath.Join(t.TempDir(), "runs")}
	if err := rs.make(); err != nil {
		t.Fatal(err)
	}

	return rs
}

// A RECORD IS READ BACK AS IT WAS WRITTEN, ITS FILE ROOT'S ALONE, AND ITS ABSENCE IS NO ERROR:
// only no file at all is a run that was never asked.
func TestARunRecordIsReadBackAndOnlyNoFileIsAbsent(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)
	r := testRecord(t, "billet-ws-one")

	if _, found, err := rs.get(r.Name); found || err != nil {
		t.Fatalf("no record yet: found %v, %v; want absent", found, err)
	}

	if err := rs.put(r); err != nil {
		t.Fatal(err)
	}

	got, found, err := rs.get(r.Name)
	if err != nil || !found || got.Token != r.Token || got.Payload != r.Payload || !slices.Equal(got.Egress, r.Egress) {
		t.Fatalf("read back %+v, %v, %v; want %+v", got, found, err, r)
	}

	info, err := os.Stat(rs.path(r.Name))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the record's file: %v, %v; want 0600", info, err)
	}

	names, err := rs.names()
	if err != nil || !slices.Equal(names, []string{r.Name}) {
		t.Errorf("names: %v, %v", names, err)
	}

	if err := rs.remove(r.Name); err != nil {
		t.Fatal(err)
	}

	if err := rs.remove(r.Name); err != nil {
		t.Errorf("an absent record's removal: %v, want none", err)
	}
}

// A RECORD THAT IS NOT ONE BILLET WROTE IS AN ERROR, NEVER ABSENT: not whole, another schema,
// a field it lacks, another name's, a link, and a token billet did not make.
func TestARecordNotWholeIsAnErrorNeverAbsent(t *testing.T) {
	t.Parallel()

	for name, write := range map[string]func(rs records, r *record) error{
		"not JSON": func(rs records, r *record) error { return os.WriteFile(rs.path(r.Name), []byte("{"), 0o600) },
		"another schema": func(rs records, r *record) error {
			return os.WriteFile(rs.path(r.Name), []byte(strings.Replace(encoded(t, r), `"schema":1`, `"schema":2`, 1)), 0o600)
		},
		"a field it lacks": func(rs records, r *record) error {
			return os.WriteFile(rs.path(r.Name), []byte(strings.Replace(encoded(t, r), `{`, `{"extra":1,`, 1)), 0o600)
		},
		"another name's": func(rs records, r *record) error {
			return os.WriteFile(rs.path(r.Name), []byte(strings.Replace(encoded(t, r), `"name":"`+r.Name, `"name":"billet-other`, 1)), 0o600)
		},
		"a link": func(rs records, r *record) error {
			target := filepath.Join(filepath.Dir(rs.dir), "elsewhere.json")
			if err := os.WriteFile(target, []byte(encoded(t, r)), 0o600); err != nil {
				return err
			}

			return os.Symlink(target, rs.path(r.Name))
		},
		"a token billet did not make": func(rs records, r *record) error {
			return os.WriteFile(rs.path(r.Name), []byte(strings.Replace(encoded(t, r), r.Token, "someone-elses", 1)), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rs := testRecords(t)
			r := testRecord(t, "billet-ws-bad")

			if err := write(rs, r); err != nil {
				t.Fatal(err)
			}

			if got, found, err := rs.get(r.Name); err == nil {
				t.Fatalf("a record %s read as %+v (found %v), want an error", name, got, found)
			}
		})
	}
}

// A LISTING NEVER ANSWERS SHORT: a file that is no record's name is an error, a write still
// being staged is passed over.
func TestARecordListingRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)
	if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(rs.dir, "stray.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if names, err := rs.names(); err == nil {
		t.Errorf("a stray file listed as %v, want an error", names)
	}
}

// THE RECORDS' DIRECTORY IS THIS ACCOUNT'S ALONE: one another account may read is refused.
func TestTheRecordsDirectoryIsThisAccountsAlone(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "runs")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := (records{dir: dir}).make(); err == nil || !strings.Contains(err.Error(), "alone") {
		t.Errorf("a 0755 records directory: %v, want refused", err)
	}
}

// A RECORD THAT NAMES NO RUN WHOLE IS NEVER WRITTEN.
func TestARecordNamingNoRunWholeIsNeverWritten(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)

	for name, edit := range map[string]func(r *record){
		"no payload":     func(r *record) { r.Payload = "" },
		"no version":     func(r *record) { r.ImageVersion = "" },
		"no maximum":     func(r *record) { r.MaxSeconds = 0 },
		"a short secret": func(r *record) { r.Secret = "00" },
		"no credential":  func(r *record) { r.Credential = "" },
		"a bad token":    func(r *record) { r.Token = "x" },
	} {
		r := testRecord(t, "billet-ws-"+strings.ReplaceAll(name, " ", "-"))
		edit(r)

		if err := rs.put(r); err == nil {
			t.Errorf("a record with %s was written", name)
		}
	}
}

func encoded(t *testing.T, r *record) string {
	t.Helper()

	rs := testRecords(t)
	if err := rs.put(r); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(rs.path(r.Name))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}
