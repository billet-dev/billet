package state

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A RESTORED LEDGER'S RECORD SAYS WHEN ITS BACKUP WAS TAKEN, AND ONLY ITS ABSENCE IS A LEDGER NEVER
// RESTORED (#1465): one written reads back to the instant; a later one replaces it; one that does
// not read, or a link in its place, is could-not-tell.
func TestARestoredLedgersRecordReadsOrCannotBeTold(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, found, err := RestoredFrom(dir); err != nil || found {
		t.Fatalf("no record: RestoredFrom = %t, %v; want none", found, err)
	}

	taken := time.Date(2026, 12, 15, 8, 0, 0, 123, time.UTC)
	if err := WriteRestoredFrom(dir, taken); err != nil {
		t.Fatal(err)
	}

	if at, found, err := RestoredFrom(dir); err != nil || !found || !at.Equal(taken) {
		t.Fatalf("RestoredFrom = %v, %t, %v; want %v", at, found, err, taken)
	}

	later := taken.Add(time.Hour)
	if err := WriteRestoredFrom(dir, later); err != nil {
		t.Fatal(err)
	}

	if at, _, err := RestoredFrom(dir); err != nil || !at.Equal(later) {
		t.Fatalf("a later restore's record reads %v, %v; want %v", at, err, later)
	}

	if err := WriteRestoredFrom(dir, time.Time{}); err == nil {
		t.Error("a record naming no time was written")
	}

	for name, body := range map[string]string{
		"not a time":     "yesterday\n",
		"two lines":      taken.Format(time.RFC3339Nano) + "\n" + later.Format(time.RFC3339Nano) + "\n",
		"no newline":     taken.Format(time.RFC3339Nano),
		"past its bound": string(make([]byte, 200)),
	} {
		if err := os.WriteFile(RestoredFromPath(dir), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, found, err := RestoredFrom(dir); err == nil || found {
			t.Errorf("%s: RestoredFrom = %t, %v; want could-not-tell", name, found, err)
		}
	}

	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), RestoredFromPath(linked)); err != nil {
		t.Fatal(err)
	}

	if _, found, err := RestoredFrom(linked); err == nil || found {
		t.Errorf("a link: RestoredFrom = %t, %v; want could-not-tell", found, err)
	}
}
