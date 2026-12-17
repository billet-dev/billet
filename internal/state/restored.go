package state

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// A LEDGER PUT BACK FROM A BACKUP SAYS WHEN THAT BACKUP WAS TAKEN (#1465): a request recorded
// before it may have been ended since, in a ledger the restore rolled back, and nothing in the
// ledger can say so. A restore and a recovery each record, beside the ledger they put back and
// before they report it done, the time its archive was taken; what carries out a destructive
// request reads it, and holds any it cannot tell is still wanted. A later restore replaces it.

// restoredFromName is the record's name in the state directory.
const restoredFromName = "restored-from"

// maxRestoredFrom bounds the record's read.
const maxRestoredFrom = 128

// RestoredFromPath is where the record is.
func RestoredFromPath(stateDir string) string { return filepath.Join(stateDir, restoredFromName) }

// WriteRestoredFrom records, durably, that the ledger in stateDir was put back from a backup taken
// at takenAt.
func WriteRestoredFrom(stateDir string, takenAt time.Time) error {
	if takenAt.IsZero() {
		return errors.New("state: a restored ledger's record names when its backup was taken")
	}

	_, err := (durablefile.Installer{}).Install(stateDir, restoredFromName, 0o644, func(w io.Writer) error {
		_, err := io.WriteString(w, takenAt.UTC().Format(time.RFC3339Nano)+"\n")

		return err
	})
	if err != nil {
		return fmt.Errorf("state: record when the restored ledger's backup was taken: %w", err)
	}

	return nil
}

// RestoredFrom is when the backup the ledger in stateDir was last put back from was taken, and false
// only where no record is there at all: a ledger never restored. A record that is there and does not
// read is an error, could-not-tell, never a ledger never restored.
func RestoredFrom(stateDir string) (time.Time, bool, error) {
	raw, err := regularfile.ReadFile(RestoredFromPath(stateDir), maxRestoredFrom, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return time.Time{}, false, nil
	case err != nil:
		return time.Time{}, false, fmt.Errorf("state: read %s: %w", RestoredFromPath(stateDir), err)
	}

	text, ok := strings.CutSuffix(string(raw), "\n")
	if !ok || strings.ContainsAny(text, "\n\r ") {
		return time.Time{}, false, fmt.Errorf("state: %s is not one time", RestoredFromPath(stateDir))
	}

	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || at.IsZero() {
		return time.Time{}, false, fmt.Errorf("state: %s is not one time", RestoredFromPath(stateDir))
	}

	return at, true, nil
}
