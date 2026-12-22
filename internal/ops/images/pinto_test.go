package images

import (
	"context"
	"errors"
	"testing"
)

// bindingStore is a store whose operations bind to the store it is in.
type bindingStore struct{ store string }

func (b bindingStore) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if expected != "" && expected != b.store {
		return ctx, "", errors.New("the store is " + b.store + ", not " + expected)
	}

	return ctx, b.store, nil
}

// EVERY CLIENT A COMMAND OPENS IS BOUND TO THE STORE ITS FIRST WAS (#2397): pinStore names the command's store,
// and pinTo holds each other client to it, refusing one in another store, so a command acts on one cluster
// through all of them; a command bound to none, or a client that binds nothing, is as it was.
func TestEveryClientACommandOpensIsBoundToItsFirstsStore(t *testing.T) {
	t.Parallel()

	ctx, err := pinStore(t.Context(), bindingStore{"ceph:a/billet-cache"})
	if err != nil || boundStoreOf(ctx) != "ceph:a/billet-cache" {
		t.Fatalf("pinStore bound the command to %q (%v), want A's store", boundStoreOf(ctx), err)
	}

	if _, err := pinTo(ctx, bindingStore{"ceph:a/billet-cache"}); err != nil {
		t.Errorf("a second client in the same store was refused: %v", err)
	}

	if _, err := pinTo(ctx, bindingStore{"ceph:b/billet-cache"}); err == nil {
		t.Error("a second client in another store was bound")
	}

	if _, err := pinTo(t.Context(), bindingStore{"ceph:b/billet-cache"}); err != nil {
		t.Errorf("a client of a command bound to none was refused: %v", err)
	}

	if _, err := pinTo(ctx, struct{}{}); err != nil {
		t.Errorf("a client that binds nothing was refused: %v", err)
	}
}
