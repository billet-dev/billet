package lambdamicrovm

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

	bs := builds{dir: filepath.Join(t.TempDir(), "builds")}
	if _, found, err := bs.get("billet-ws-one"); err == nil || found {
		t.Errorf("a build in a lost directory: found %v, %v; want an error", found, err)
	}
}

// A PROVIDER WHOSE RECORDS ARE LOST answers neither its inventory nor a teardown from their absence
// (#2263): List and Find fail, and Destroy is requested with an error, never stopped.
func TestAProviderWhoseRecordsAreLostAnswersNothingFromTheirAbsence(t *testing.T) {
	t.Parallel()

	for _, lost := range []string{"runs", "builds"} {
		r := newRig(t)
		spec := browserSpec(t, "billet-ws-"+lost, nil)

		if _, err := r.launch(t, spec); err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() { r.p.dropConns(spec.Name) })

		if err := os.RemoveAll(filepath.Join(r.p.cfg.StateDir, "lambda-microvm", lost)); err != nil {
			t.Fatal(err)
		}

		if insts, err := r.p.List(t.Context()); err == nil {
			t.Errorf("%s lost: List answered %d instances, want an error", lost, len(insts))
		}

		if _, found, err := r.p.Find(t.Context(), spec.Name); err == nil {
			t.Errorf("%s lost: Find answered found %v, want an error", lost, found)
		}

		if td, err := r.p.Destroy(t.Context(), spec.Name); err == nil || td != provider.TeardownRequested {
			t.Errorf("%s lost: Destroy answered %v, %v; want requested with an error", lost, td, err)
		}
	}
}

// THE RECORDS' DIRECTORIES ARE ESTABLISHED ONCE (#2263): made and said the first time; a node
// from before the marker, its directories there, is said established; and once said, a directory
// gone refuses the start and is never made anew.
func TestTheRecordsDirectoriesAreEstablishedOnce(t *testing.T) {
	t.Parallel()

	state := t.TempDir()
	runs := records{dir: filepath.Join(state, "lambda-microvm", "runs")}
	built := records{dir: filepath.Join(state, "lambda-microvm", "builds")}

	if err := establish(state, runs, built); err != nil {
		t.Fatalf("a fresh node: %v", err)
	}

	if _, err := os.Stat(filepath.Join(state, establishedName)); err != nil {
		t.Fatalf("a fresh node's marker: %v", err)
	}

	if err := establish(state, runs, built); err != nil {
		t.Fatalf("a restart over its own directories: %v", err)
	}

	if err := os.RemoveAll(built.dir); err != nil {
		t.Fatal(err)
	}

	if err := establish(state, runs, built); err == nil || !strings.Contains(err.Error(), built.dir) {
		t.Fatalf("a restart over a lost directory: %v, want it refused naming it", err)
	}

	if _, err := os.Stat(built.dir); !os.IsNotExist(err) {
		t.Errorf("a refused start made the lost directory anew: %v", err)
	}

	// A NODE FROM BEFORE THE MARKER: its directories there, none said; it is said established.
	older := t.TempDir()
	oldRuns := records{dir: filepath.Join(older, "lambda-microvm", "runs")}
	oldBuilt := records{dir: filepath.Join(older, "lambda-microvm", "builds")}

	for _, rs := range []records{oldRuns, oldBuilt} {
		if err := rs.ensure(); err != nil {
			t.Fatal(err)
		}
	}

	if err := establish(older, oldRuns, oldBuilt); err != nil {
		t.Fatalf("a node from before the marker: %v", err)
	}

	if _, err := os.Stat(filepath.Join(older, establishedName)); err != nil {
		t.Errorf("a node from before the marker was not said established: %v", err)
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
	if err := rs.ensure(); err != nil {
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

	if err := (records{dir: dir}).ensure(); err == nil || !strings.Contains(err.Error(), "alone") {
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

	rs := records{dir: t.TempDir()}
	if err := rs.put(r); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(rs.path(r.Name))
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}
