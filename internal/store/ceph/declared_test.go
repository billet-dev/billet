package ceph

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

// A CLIENT THAT DECLARES ITS CLUSTER ACTS ON NO OTHER, ITS FIRST OPERATION INCLUDED (#2398): started on a configuration
// that reaches another, its pins, its store and a command no operation bound are each refused, and nothing but the
// question of which cluster it is was asked of that one.
func TestADeclaredClusterIsTheOnlyOneActedOn(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := &twoClusters{live: "B"}
	c := pinClientDeclaring(t, h, pinFSIDA)

	if _, _, err := c.PinStore(ctx, ""); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a pin expecting nothing = %v, want the other cluster refused", err)
	}

	if _, _, err := c.PinStore(ctx, c.storeIDOf(pinFSIDB)); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a pin expecting the other cluster = %v, want it refused", err)
	}

	if got, err := c.StoreID(ctx); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("StoreID = %q, %v; want the other cluster refused", got, err)
	}

	if _, err := c.list(ctx, "billet-cache"); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a listing no operation bound = %v, want the other cluster refused", err)
	}

	if err := c.execStream(ctx, c.bin, append(c.identity(), "export", "x", "-"), nil, &bytes.Buffer{}); !errors.Is(err,
		ErrStoreElsewhere) {
		t.Errorf("a stream no operation bound = %v, want the other cluster refused", err)
	}

	// WHICH CLUSTER IT REACHES IS STILL SAID, for the check that compares the two.
	if got, err := c.ReachedFSID(ctx); err != nil || got != pinFSIDB {
		t.Errorf("ReachedFSID = %q, %v; want B's", got, err)
	}

	for _, call := range h.calls {
		if !slices.Contains(call, "dump") && !slices.Contains(call, "fsid") {
			t.Errorf("the other cluster was asked %v", call)
		}
	}
}

// AND ON THE CLUSTER IT DECLARES, A COMMAND NO OPERATION BOUND IS SENT THAT CLUSTER'S MONITORS (#2398), while one that
// asks this host's kernel alone is run as it is, and works while no cluster answers.
func TestAnUnboundCommandOfADeclaredClusterIsBoundToIt(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := &twoClusters{live: "A"}
	c := pinClientDeclaring(t, h, pinFSIDA)

	if n, err := c.list(ctx, "billet-cache"); err != nil || n != 1 {
		t.Fatalf("list = %d, %v", n, err)
	}

	if last := h.calls[len(h.calls)-1]; last[0] != "-m" || last[1] != pinMonsA {
		t.Errorf("the listing ran %v, want it sent the declared cluster's monitors", last)
	}

	for _, local := range [][]string{{"device", "list"}, {"device", "unmap", "/dev/rbd0"}, {"device", "unmap", "-o",
		"force", "/dev/rbd0"}} {
		fresh := &twoClusters{live: "B"}

		_, err := pinClientDeclaring(t, fresh, pinFSIDA).rbdCmd(ctx, true, local...)
		if errors.Is(err, ErrStoreElsewhere) || len(fresh.calls) != 1 || !slices.Contains(fresh.calls[0], "device") {
			t.Errorf("%v ran %v (%v), want it run alone, asking no cluster", local, fresh.calls, err)
		}
	}

	mapped := &twoClusters{live: "B"}
	if _, err := pinClientDeclaring(t, mapped, pinFSIDA).rbdMap(ctx, "billet-cache/x"); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("a map no operation bound = %v, want the other cluster refused", err)
	}
}
