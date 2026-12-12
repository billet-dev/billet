package lambdamicrovm

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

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
