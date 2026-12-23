package guest

import (
	"bytes"
	"errors"
	iofs "io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guesthome"
	"github.com/billet-dev/billet/internal/kmsg"
)

// THE SERVICE'S HOME ANSWER (#1158): none where no CephFS home is mounted, whatever the kernel
// said; what the kernel said where one is, until an agent's start is recorded after it; and
// nothing where the mount table or the kernel's log cannot say.
func TestTheServicesHomeAnswer(t *testing.T) {
	t.Parallel()

	now := time.Now()
	watched := new(guesthome.Watch)
	watched.Observe(kmsg.Log{Read: true, First: 1, Last: 1, Records: []kmsg.Record{{Seq: 1,
		Message: "ceph: auto reconnect after blocklisted"}}}, now, time.Minute)

	attempt := filepath.Join(t.TempDir(), "agent-attempt")
	if err := os.WriteFile(attempt, []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	anyone := func(iofs.FileInfo) bool { return true }

	for name, tc := range map[string]struct {
		watch    *guesthome.Watch
		mounted  bool
		mountErr error
		started  time.Time
		want     guesthome.State
	}{
		"no home":                {watched, false, nil, now.Add(-time.Hour), guesthome.StateNone},
		"a home that came back":  {watched, true, nil, now.Add(-time.Hour), guesthome.StateReconnected},
		"its agent started then": {watched, true, nil, now, guesthome.StateAnswering},
		"no mount table":         {watched, true, errors.New("unreadable"), now, ""},
		"no log":                 {new(guesthome.Watch), true, nil, now, ""},
	} {
		if err := os.Chtimes(attempt, tc.started, tc.started); err != nil {
			t.Fatal(err)
		}

		line := homeAnswer(tc.watch, func() (bool, error) { return tc.mounted, tc.mountErr },
			func() time.Time { return attemptStarted(attempt, anyone) })(t.Context())

		if tc.want == "" {
			if line != nil {
				t.Errorf("%s: answered %q, want nothing", name, line)
			}

			continue
		}

		if got, err := guesthome.ReadAnswer(bytes.NewReader(line)); err != nil || got.State != tc.want {
			t.Errorf("%s: answered %q (%v), want %s", name, line, err, tc.want)
		}
	}

	if got := attemptStarted(attempt, func(iofs.FileInfo) bool { return false }); !got.IsZero() {
		t.Errorf("an attempt another account may write is dated %s, want none", got)
	}
}
