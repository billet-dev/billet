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

	made, err := (records{dir: filepath.Join(t.TempDir(), "builds")}).make()
	if err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(made.dir); err != nil {
		t.Fatal(err)
	}

	if _, found, err := builds(made).get("billet-ws-one"); err == nil || found {
		t.Errorf("a build in a lost directory: found %v, %v; want an error", found, err)
	}
}

// A DIRECTORY THAT IS NOT THE ONE THE NODE MADE IS NO INVENTORY EITHER (#2263): a lost mount's empty
// one beneath, or a link to another, lists nothing and reads nothing absent.
func TestADirectoryNotTheOneTheNodeMadeIsNoInventory(t *testing.T) {
	t.Parallel()

	for name, replace := range map[string]func(t *testing.T, dir string){
		"an empty directory": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a directory of another identity": func(t *testing.T, dir string) {
			t.Helper()

			if _, err := (records{dir: dir}).make(); err != nil {
				t.Fatal(err)
			}
		},
		// ITS OWN DIRECTORY, moved aside and linked back: its identity is its own, so only the open's
		// refusal of a link refuses it.
		"a link to its own directory": func(t *testing.T, dir string) {
			t.Helper()

			if err := os.Symlink(dir+".moved", dir); err != nil {
				t.Fatal(err)
			}
		},
		"a link to another store's": func(t *testing.T, dir string) {
			t.Helper()

			other := testRecords(t)
			if err := os.Symlink(other.dir, dir); err != nil {
				t.Fatal(err)
			}
		},
	} {
		rs := testRecords(t)
		if err := rs.put(testRecord(t, "billet-ws-one")); err != nil {
			t.Fatal(err)
		}

		// MOVED ASIDE, its record and identity in it, and something else put in its place.
		if err := os.Rename(rs.dir, rs.dir+".moved"); err != nil {
			t.Fatal(err)
		}

		replace(t, rs.dir)

		if names, err := rs.names(); err == nil {
			t.Errorf("%s: listed as %v, want an error", name, names)
		}

		if _, found, err := rs.get("billet-ws-one"); err == nil || found {
			t.Errorf("%s: a record read found %v, %v; want an error", name, found, err)
		}

		if _, found, err := rs.get("billet-ws-two"); err == nil || found {
			t.Errorf("%s: a record never written read found %v, %v; want an error, never absent", name, found, err)
		}
	}
}

// A PROVIDER WHOSE RECORDS ARE LOST answers neither its inventory nor a teardown from their absence
// (#2263): List and Find fail, and Destroy is requested with an error, never stopped.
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

// A DIRECTORY EMPTIED AFTER ITS PROOF reads nothing absent and lists nothing (#2263): what is missing
// once it is open is proved against its identity again, which an emptied directory no longer holds.
func TestADirectoryEmptiedAfterItsProofReadsNothingAbsent(t *testing.T) {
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
		t.Errorf("a record of a directory emptied once proved: found %v, %v; want an error", found, err)
	}

	again := testRecords(t)
	again.opened = func() {
		if err := os.RemoveAll(again.dir); err != nil {
			t.Error(err)
		}
	}

	if names, err := again.names(); err == nil {
		t.Errorf("a directory emptied once proved listed as %v, want an error", names)
	}
}

// WHAT IS WRITTEN OR REMOVED IS THE PROVED DIRECTORY'S (#2263): a record written into a directory that
// is not the one the node made fails its read-back, and a removal there touches nothing.
func TestWritesAndRemovalsAreTheProvedDirectorys(t *testing.T) {
	t.Parallel()

	rs := testRecords(t)

	if err := os.RemoveAll(rs.dir); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(rs.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := rs.put(testRecord(t, "billet-ws-one")); err == nil {
		t.Error("a record written into a directory the node did not make was believed kept")
	}

	if err := os.WriteFile(rs.path("billet-ws-two"), []byte("another's"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := rs.remove("billet-ws-two"); err == nil {
		t.Error("a removal from a directory the node did not make answered done")
	}

	if _, err := os.Stat(rs.path("billet-ws-two")); err != nil {
		t.Errorf("a removal from a directory the node did not make removed another's file: %v", err)
	}
}

// NOTHING THE STORE READS BY ITS NAME BLOCKS ON A FIFO (#2263): a marker or an identity that is one is
// refused, never waited on.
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
	if err := os.Remove(filepath.Join(rs.dir, storeIDName)); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Mkfifo(filepath.Join(rs.dir, storeIDName), 0o600); err != nil {
		t.Fatal(err)
	}

	go func() {
		_, err := rs.names()
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO as the identity was taken for one")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a FIFO as the identity was waited on")
	}
}

// AN OLDER NODE'S DIRECTORY GONE BEFORE ITS ADOPTION IS NEVER MADE (#2263).
func TestADirectoryGoneBeforeItsAdoptionIsNeverMade(t *testing.T) {
	t.Parallel()

	rs := records{dir: filepath.Join(t.TempDir(), "runs")}

	if _, err := rs.adopt(); err == nil {
		t.Error("a directory gone before its adoption was adopted")
	}

	if _, err := os.Stat(rs.dir); !os.IsNotExist(err) {
		t.Errorf("an adoption made the directory: %v", err)
	}
}

// storesUnder is a node's two stores under state, as New names them, not yet established.
func storesUnder(state string) (*records, *records) {
	return &records{dir: filepath.Join(state, "lambda-microvm", "runs")},
		&records{dir: filepath.Join(state, "lambda-microvm", "builds")}
}

// THE RECORDS' DIRECTORIES ARE ESTABLISHED ONCE (#2263): made and named the first time; once named, a
// directory gone, or replaced by an empty one, refuses the start and is never made anew.
func TestTheRecordsDirectoriesAreEstablishedOnce(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	runs, built := storesUnder(state)

	if err := establish(state, runs, built); err != nil {
		t.Fatalf("a fresh node: %v", err)
	}

	if _, err := os.Stat(filepath.Join(state, establishedName)); err != nil || runs.id == "" || built.id == "" {
		t.Fatalf("a fresh node's marker: %v, identities %q %q", err, runs.id, built.id)
	}

	again, againBuilt := storesUnder(state)
	if err := establish(state, again, againBuilt); err != nil || again.id != runs.id || againBuilt.id != built.id {
		t.Fatalf("a restart over its own directories: %v, identities %q %q, want %q %q", err, again.id,
			againBuilt.id, runs.id, built.id)
	}

	if err := os.RemoveAll(built.dir); err != nil {
		t.Fatal(err)
	}

	if err := establish(state, storesOf(state)...); err == nil || !strings.Contains(err.Error(), built.dir) ||
		!strings.Contains(err.Error(), "reconcile it by hand") {
		t.Fatalf("a restart over a lost directory: %v, want it refused naming it and the remedy", err)
	}

	if _, err := os.Stat(built.dir); !os.IsNotExist(err) {
		t.Errorf("a refused start made the lost directory anew: %v", err)
	}

	// A LOST MOUNT'S EMPTY DIRECTORY in its place is not the one the node made.
	if err := os.Mkdir(built.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := establish(state, storesOf(state)...); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("a restart over an empty directory in a lost one's place: %v, want it refused", err)
	}
}

// storesOf is storesUnder as one list, for establish.
func storesOf(state string) []*records {
	runs, built := storesUnder(state)

	return []*records{runs, built}
}

// A NODE FROM BEFORE THE MARKER HAS BOTH DIRECTORIES OR NEITHER (#2263): both are given identities and
// named; one alone is a store already lost, refused, and neither directory is touched.
func TestANodeFromBeforeTheMarkerHasBothDirectoriesOrNeither(t *testing.T) {
	t.Parallel()

	older := t.TempDir()
	runs, built := storesUnder(older)

	// AS AN OLDER NODE MADE THEM: root's alone, with no identity.
	for _, dir := range []string{runs.dir, built.dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := establish(older, runs, built); err != nil || runs.id == "" || built.id == "" {
		t.Fatalf("a node from before the marker: %v, identities %q %q", err, runs.id, built.id)
	}

	if _, err := os.Stat(filepath.Join(older, establishedName)); err != nil {
		t.Errorf("a node from before the marker was not named: %v", err)
	}

	partial := t.TempDir()
	pruns, pbuilt := storesUnder(partial)

	if err := os.MkdirAll(pruns.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := establish(partial, pruns, pbuilt); err == nil || !strings.Contains(err.Error(), "already lost") {
		t.Fatalf("a node from before the marker with one directory: %v, want it refused", err)
	}

	if _, err := os.Stat(pbuilt.dir); !os.IsNotExist(err) {
		t.Errorf("a refused start made the missing directory: %v", err)
	}

	if _, err := os.Stat(filepath.Join(partial, establishedName)); !os.IsNotExist(err) {
		t.Errorf("a refused start named the stores: %v", err)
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

	rs, err := (records{dir: filepath.Join(t.TempDir(), "runs")}).make()
	if err != nil {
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

	if _, err := (records{dir: dir}).make(); err == nil || !strings.Contains(err.Error(), "alone") {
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
