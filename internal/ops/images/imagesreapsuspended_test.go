package images

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/store/ceph"
)

// A GENERATION A SUSPENDED WORKSPACE IS CLONED FROM IS KEPT, AND ONE THAT CANNOT BE TOLD
// REMOVES NOTHING (#514): its resume resolves its kernel through the generation's pairing, and
// a reclaimed golden no longer keeps it. The plan says why it keeps it, and the reap is handed
// the same set to read again under its lock.
func TestAReapKeepsWhatASuspendedWorkspaceResumesFrom(t *testing.T) {
	t.Parallel()

	const generation = "g20260101000000"

	run := func(t *testing.T, store *fakeReapStore) (string, error) {
		t.Helper()

		var out bytes.Buffer

		err := runImagesReap(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, store, newReapFixture(t).cfg,
			"ubuntu-2404-x64", t.TempDir(), ceph.Retention{Keep: 3}, 0, "", false)

		return out.String(), err
	}

	// A SECOND GENERATION NOTHING KEEPS, so the reap is asked and shows what it was handed.
	fresh := func(suspended []string, err error) *fakeReapStore {
		store := newReapFixture(t).store
		store.generations = append(store.generations, ceph.Generation{Name: "g20250101000000"})
		store.suspended, store.suspendedErr = suspended, err

		return store
	}

	store := fresh([]string{generation}, nil)

	out, err := run(t, store)
	if err != nil || !strings.Contains(out, "keep    "+generation+"  (a suspended workspace resumes from it)") ||
		!slices.Equal(store.retention.Suspended, []string{generation}) {
		t.Errorf("a reap with %s suspended = %v, handed %+v, said:\n%s\nwant it kept and the set handed on",
			generation, err, store.retention, out)
	}

	// THE CONTROL: with no suspension the same generation goes, so the keep above is the
	// suspension's.
	store = fresh(nil, nil)

	if out, err := run(t, store); err != nil || !strings.Contains(out, "remove  "+generation) {
		t.Errorf("a reap with nothing suspended = %v, said:\n%s\nwant %s removed", err, out, generation)
	}

	unread := errors.New("the suspended disks could not be read")
	store = fresh(nil, unread)

	if _, err := run(t, store); !errors.Is(err, unread) || store.called("Reap") {
		t.Errorf("a reap whose suspensions cannot be read = %v, reaped %t; want it refused before anything goes",
			err, store.called("Reap"))
	}
}
