package node

import (
	"context"
	"errors"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// holdingHost is a provider that holds a golden build's root, on store, or whose store cannot be read.
type holdingHost struct {
	*fakeProvider

	store    string
	storeErr error
}

func (holdingHost) HoldsGoldenRoot() {}

func (h holdingHost) StoreID(context.Context) (string, error) { return h.store, h.storeErr }

// A HELD GOLDEN BUILD IS REFUSED BEFORE ITS PROVIDER IS ASKED ANYTHING WHERE ITS NODE IS NOT ON THE STORE IT WAS
// PLACED IN, AS IT REGISTERS IT, OR ITS PROVIDER HOLDS NO ROOT (#516 stage 4c), in the wire's closed words; a store
// it could not read is not attempted; a root its provider refused says what it needs and the generation it
// resolved, and one it could not measure is not attempted; and only a held build is handed its reservation.
func TestAHeldBuildIsRefusedInItsNodesClosedWords(t *testing.T) {
	t.Parallel()

	const store = "ceph:fsid/pool"

	over := &provider.RootRefused{Reason: provider.RootOverReservation, Bytes: 12 << 30, Generation: "img@g1"}
	unmeasured := &provider.RootRefused{Reason: provider.RootUnmeasured, Generation: "img@g1"}

	for _, c := range []struct {
		name                   string
		holds, held            bool
		store                  string
		storeErr, launchErr    error
		refused                nodeapi.RootRefusal
		notAttempted, launched bool
		needed                 int64
	}{
		{name: "a provider that holds no root", held: true, store: store, refused: nodeapi.RootUnheld},
		{name: "another store", holds: true, held: true, store: "ceph:fsid/other", refused: nodeapi.RootStoreMismatch},
		{name: "a store it could not read", holds: true, held: true, storeErr: errors.New("timed out"),
			refused: nodeapi.RootUnmeasured, notAttempted: true},
		{name: "a root past its reservation", holds: true, held: true, store: store, launchErr: over,
			refused: nodeapi.RootOverReservation, launched: true, needed: 12 << 30},
		{name: "a root it could not measure", holds: true, held: true, store: store, launchErr: unmeasured,
			refused: nodeapi.RootUnmeasured, notAttempted: true, launched: true},
		{name: "held, on its store", holds: true, held: true, store: store, launched: true},
		{name: "unheld", launched: true},
	} {
		fake := &fakeProvider{kind: config.ProviderFirecracker, live: map[string]*provider.Instance{},
			launchErr: c.launchErr}

		var host provider.Provider = fake
		if c.holds {
			host = holdingHost{fakeProvider: fake, store: c.store, storeErr: c.storeErr}
		}

		a, node := newAllocatorWithHost(t)
		r := New(workspaceLedger{Allocator: a}, node, &fakeJIT{setID: 7}, host, nil)

		cmd := aBuild()
		if c.held {
			cmd.RootHeld, cmd.RootReserved, cmd.Store = true, 8<<30, store
		}

		res := r.WorkspaceCommand(t.Context(), nodeapi.CommandGoldenBuild, cmd, false)
		if res.Workspace == nil {
			t.Fatalf("%s: the build answered no workspace result (%s)", c.name, res.Error)
		}

		if want := map[bool]int{false: 0, true: 1}[c.launched]; len(fake.launched) != want {
			t.Errorf("%s: its provider was asked to launch %d times, want launched %t", c.name, len(fake.launched),
				c.launched)
		}

		if c.refused == "" {
			if !res.OK || res.Workspace.RootRefused != "" {
				t.Errorf("%s: the build answered %+v (%s), want it started", c.name, res.Workspace, res.Error)
			}

			if len(fake.launched) == 1 && (fake.launched[0].RootHeld != c.held ||
				(c.held && (fake.launched[0].RootReserved != 8<<30 || fake.launched[0].ExpectedStore != store))) {
				t.Errorf("%s: its provider was handed held %t at %d in %q, want held %t at 8 GiB in %s", c.name,
					fake.launched[0].RootHeld, fake.launched[0].RootReserved, fake.launched[0].ExpectedStore, c.held,
					store)
			}

			continue
		}

		w := res.Workspace
		if res.OK || !w.NothingStarted || w.RootRefused != c.refused || w.NotAttempted != c.notAttempted ||
			w.RootNeeded != c.needed || (c.needed > 0 && w.RootGeneration != "img@g1") {
			t.Errorf("%s: the build answered %+v (%s), want nothing started, refused %s, not attempted %t, "+
				"needing %d", c.name, w, res.Error, c.refused, c.notAttempted, c.needed)
		}
	}
}
