package thinroot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A REGISTRY ADOPTS THE FIRST POOL IT IS BOUND TO AND REFUSES ANOTHER (#1496): its thin ids are
// that pool's alone; a record that cannot be read refuses too, never adopts.
func TestARegistryAdoptsItsFirstPoolAndRefusesAnother(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if err := BindPool(t.Context(), dir, "uuid-a"); err != nil {
		t.Fatalf("a registry with no pool refused its first: %v", err)
	}

	if id, found, err := ReadPoolIdentity(dir); err != nil || !found || id != "uuid-a" {
		t.Fatalf("the bound pool reads as %q, %t, %v", id, found, err)
	}

	if err := BindPool(t.Context(), dir, "uuid-a"); err != nil {
		t.Fatalf("the registry refused its own pool: %v", err)
	}

	if err := BindPool(t.Context(), dir, "uuid-b"); !errors.Is(err, ErrAnotherPool) {
		t.Fatalf("the registry bound to another pool answered %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, poolIdentityFile), []byte(`{"pool":""}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := BindPool(t.Context(), dir, "uuid-a"); err == nil || errors.Is(err, ErrAnotherPool) {
		t.Fatalf("a record that cannot be read answered %v, want could-not-tell", err)
	}
}

// AN ABANDON THAT ENDS THE POOL FORGETS WHICH POOL THE REGISTRY DESCRIBED (#1496), so the next
// pool binds anew; one that keeps an origin for another store ends nothing, the identity
// with it.
func TestAnAbandonForgetsWhichPoolTheRegistryDescribed(t *testing.T) {
	t.Parallel()

	t.Run("ended", func(t *testing.T) {
		t.Parallel()

		dir, store, _ := abandonedNode(t)

		if err := BindPool(t.Context(), dir, "uuid-a"); err != nil {
			t.Fatal(err)
		}

		if _, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone); err != nil {
			t.Fatal(err)
		}

		if _, found, err := ReadPoolIdentity(dir); err != nil || found {
			t.Fatalf("after the abandon the pool is still recorded (%t, %v)", found, err)
		}

		if err := BindPool(t.Context(), dir, "uuid-b"); err != nil {
			t.Fatalf("the next pool was refused after the abandon: %v", err)
		}
	})

	t.Run("kept for another store", func(t *testing.T) {
		t.Parallel()

		dir, store, origins := abandonedNode(t)

		if err := BindPool(t.Context(), dir, "uuid-a"); err != nil {
			t.Fatal(err)
		}

		if err := writeOriginStores(dir, map[string]OriginRecord{origins[1]: {origins[1], generation + "b",
			otherStore}}); err != nil {
			t.Fatal(err)
		}

		delete(store.origins, origins[1])

		if _, err := Abandon(t.Context(), quietLog(), store, dir, testPrefix, gone); !errors.Is(err,
			ErrOriginsElsewhere) {
			t.Fatalf("the abandon answered %v", err)
		}

		if id, found, err := ReadPoolIdentity(dir); err != nil || !found || id != "uuid-a" {
			t.Fatalf("an abandon that ended nothing forgot the pool (%q, %t, %v)", id, found, err)
		}
	})
}
