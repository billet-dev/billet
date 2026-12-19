package nodeending

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// AN UNREADABLE CUSTODY FILE IS REPLACED, NEVER LEFT TO END CUSTODY ON ITS HOST (#2332): one that
// is not a custody file, and one others could read, are each replaced by one holding the new
// process's secret alone, answered ErrCustodyReplaced and no earlier secret; the next process is
// then answered that secret, so the host keeps custody from there on.
func TestAnUnreadableCustodyFileIsReplaced(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		body string
		mode os.FileMode
	}{
		{name: "not a custody file", body: "not json", mode: 0o600},
		{name: "readable by others", body: `{"schema":1,"entries":[]}`, mode: 0o644},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, CustodyFileName)

		if err := os.WriteFile(path, []byte(tc.body), tc.mode); err != nil {
			t.Fatalf("%s: write: %v", tc.name, err)
		}

		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatalf("%s: chmod: %v", tc.name, err)
		}

		now := clock(epoch)

		first, err := Begin(dir, nodeEntry("inv-1", 41), now)
		if err != nil {
			t.Fatalf("%s: Begin: %v", tc.name, err)
		}

		firstSecret, err := NewCustodySecret()
		if err != nil {
			t.Fatalf("%s: NewCustodySecret: %v", tc.name, err)
		}

		earlier, err := first.Custody(firstSecret, 8)
		if !errors.Is(err, ErrCustodyReplaced) || len(earlier) != 0 {
			t.Fatalf("%s: the custody of an unreadable file answered %d earlier secrets and %v, want none and "+
				"ErrCustodyReplaced", tc.name, len(earlier), err)
		}

		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: the replacing file is %v (%v), want 0600", tc.name, info, err)
		}

		second, err := Begin(dir, nodeEntry("inv-2", 42), now)
		if err != nil {
			t.Fatalf("%s: Begin: %v", tc.name, err)
		}

		secondSecret, err := NewCustodySecret()
		if err != nil {
			t.Fatalf("%s: NewCustodySecret: %v", tc.name, err)
		}

		earlier, err = second.Custody(secondSecret, 8)
		if err != nil || len(earlier) != 1 || earlier[0].Reveal() != firstSecret.Reveal() {
			t.Fatalf("%s: the next process was answered %d earlier secrets (%v), want the first's", tc.name,
				len(earlier), err)
		}
	}
}
