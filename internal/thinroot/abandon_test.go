package thinroot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/thinpool"
)

// abandonedNode is a state directory whose registry records two origins, a root disk on
// each, and a record of launches made in the store; and a store holding both origins and
// one under the node's prefix the registry never recorded.
func abandonedNode(t *testing.T) (string, *fakeStore, []string) {
	t.Helper()

	dir := t.TempDir()
	store := newFakeStore()

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	origins := []string{testPrefix + "000000000000000000000001", testPrefix + "000000000000000000000002"}
	for i, o := range origins {
		store.origins[o] = generation
		if err := reg.RecordOrigin(o, generation+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := reg.Reserve(nameA, origins[0]); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.Reserve(nameB, origins[1]); err != nil {
		t.Fatal(err)
	}

	store.origins[testPrefix+"000000000000000000000009"] = generation

	if err := os.WriteFile(fallbackPath(dir), []byte(`{"reason":"unavailable"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	return dir, store, origins
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func gone(context.Context) error { return nil }

// A POOL WHOSE DRIVE IS GONE IS ABANDONED WHOLE (#1579): every origin the registry
// records and every one under the node's prefix it does not is released, and then
// every root disk's record, every origin's and the record of launches made in the store
// are forgotten, so the registry records nothing a node without the pool refuses.
func TestAbandonReleasesEveryOriginAndThenForgetsThePool(t *testing.T) {
	t.Parallel()

	dir, store, origins := abandonedNode(t)

	done, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone)
	if err != nil {
		t.Fatalf("Abandon: %v", err)
	}

	if !slices.Equal(done.Origins, origins) || !slices.Equal(done.Unrecorded,
		[]string{testPrefix + "000000000000000000000009"}) || len(done.Volumes) != 2 || !done.Fallback {
		t.Fatalf("abandoned %+v", done)
	}

	if len(store.origins) != 0 {
		t.Fatalf("the store still holds %v", store.origins)
	}

	reg, err := thinpool.OpenRegistry(dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(reg.Volumes()) != 0 || len(reg.Origins()) != 0 {
		t.Fatalf("the registry still records %v and %v", reg.Volumes(), reg.Origins())
	}

	if _, err := os.Lstat(fallbackPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the record of launches made in the store is still there: %v", err)
	}
}

// ANYTHING NOT ANSWERED FORGETS NOTHING: a drive not proved gone releases nothing, and
// a release or a listing that fails forgets nothing; run again once it is answered, the
// abandon finishes.
func TestAnAbandonThatIsNotAnsweredForgetsNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		gone     func(context.Context) error
		release  error
		list     error
		released bool
	}{
		"a drive still there": {gone: func(context.Context) error { return thinpool.ErrNotGone }},
		"a release refused":   {gone: gone, release: errors.New("rbd: unmap: device busy")},
		"a listing refused":   {gone: gone, list: errors.New("rbd: ls: timed out"), released: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir, store, _ := abandonedNode(t)
			store.releaseErr, store.listErr = c.release, c.list

			if _, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, c.gone); err == nil {
				t.Fatal("an abandon that was not answered answered no error")
			}

			if !c.released && len(store.released) != 0 {
				t.Fatalf("released %v", store.released)
			}

			reg, err := thinpool.OpenRegistry(dir)
			if err != nil {
				t.Fatal(err)
			}

			if len(reg.Volumes()) != 2 || len(reg.Origins()) != 2 {
				t.Fatalf("the registry forgot something: %v and %v", reg.Volumes(), reg.Origins())
			}

			if _, err := os.Lstat(fallbackPath(dir)); err != nil {
				t.Fatalf("the record of launches made in the store went: %v", err)
			}

			// ANSWERED, IT FINISHES.
			store.releaseErr, store.listErr = nil, nil
			if _, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone); err != nil {
				t.Fatalf("the abandon run again: %v", err)
			}

			if reg, err := thinpool.OpenRegistry(dir); err != nil || len(reg.Volumes()) != 0 || len(reg.Origins()) != 0 {
				t.Fatalf("run again, the registry is %v, %v", reg, err)
			}
		})
	}
}
