package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// familySizer is a host whose store says each golden family's size, on store, and records what it reclaimed;
// stores, where set, are the identities it answers in turn instead, an empty one an unreadable identity.
type familySizer struct {
	*launchingHost

	disks     []provider.GoldenDisk
	store     string
	stores    []string
	reclaimed []string
}

func (s *familySizer) StoreID(context.Context) (string, error) {
	if len(s.stores) == 0 {
		return s.store, nil
	}

	id := s.stores[0]
	s.stores = s.stores[1:]

	if id == "" {
		return "", errors.New("ceph fsid timed out")
	}

	return id, nil
}

func (s *familySizer) GoldenDisks(context.Context) ([]provider.GoldenDisk, error) {
	return s.disks, nil
}

func (s *familySizer) ReclaimGolden(_ context.Context, builder string) error {
	s.reclaimed = append(s.reclaimed, builder)

	return nil
}

// A HOST SAYS EACH GOLDEN FAMILY'S SIZE AS ITS STORE SAID IT (#516 stage 4), and none for a size that is no
// size.
func TestAHostSaysWhatItsStoreHolds(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)
	r.provider = &familySizer{launchingHost: host,
		disks: []provider.GoldenDisk{{Builder: "a", Bytes: 8 << 30}, {Builder: "b", Bytes: -1}}}

	var disks nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{}, &disks); err != nil {
		t.Fatalf("goldenDisks: %v", err)
	}

	if len(disks.Disks) != 2 || disks.Disks[0].Bytes != 8<<30 || disks.Disks[1].Bytes != 0 {
		t.Errorf("the families are said as %+v, want a's 8 GiB and none of b's", disks.Disks)
	}
}

// A HOST RECLAIMS A GOLDEN FAMILY ONLY FROM THE STORE ITS PLANE NAMES (#516 stage 4): a family absent from
// the store it is on now says nothing of the one its golden's disk is in.
func TestAHostReclaimsOnlyFromTheStoreItsPlaneNames(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)
	store := &familySizer{launchingHost: host, store: "ceph:b/pool"}
	r.provider = store

	var out nodeapi.WorkspaceResult
	if err := r.goldenReclaim(t.Context(), nodeapi.WorkspaceCommand{Builders: []string{"a"}, Store: "ceph:a/pool"},
		&out); err == nil || !strings.Contains(err.Error(), "ceph:a/pool") || len(store.reclaimed) != 0 ||
		len(out.Reclaimed) != 0 {
		t.Fatalf("a reclaim naming another store answered %v, reclaiming %v", err, store.reclaimed)
	}

	if err := r.goldenReclaim(t.Context(), nodeapi.WorkspaceCommand{Builders: []string{"a"}, Store: "ceph:b/pool"},
		&out); err != nil || !slices.Equal(out.Reclaimed, []string{"a"}) || !slices.Equal(store.reclaimed, []string{"a"}) {
		t.Fatalf("a reclaim naming its own store answered %v, saying %v and reclaiming %v", err, out.Reclaimed,
			store.reclaimed)
	}
}

// A HOST'S LISTING OF ITS STORE IS HELD TO THE STORE ITS PLANE NAMES, AND SAYS IT WAS WHOLE (#516 stage 4b): one
// naming another store is refused, listing nothing; one naming none lists, saying nothing whole.
func TestAHostsListingIsHeldToTheStoreItsPlaneNames(t *testing.T) {
	t.Parallel()

	r, host := launchingRunner(t, nil)
	r.provider = &familySizer{launchingHost: host, store: "ceph:b/pool",
		disks: []provider.GoldenDisk{{Builder: "a", Bytes: 8 << 30}}}

	var other nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{Store: "ceph:a/pool"}, &other); err == nil ||
		!strings.Contains(err.Error(), "ceph:a/pool") || other.Listed || len(other.Disks) != 0 {
		t.Fatalf("a listing naming another store answered %v with %+v, want it refused, listing nothing", err, other)
	}

	var own nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{Store: "ceph:b/pool"}, &own); err != nil ||
		!own.Listed || len(own.Disks) != 1 {
		t.Fatalf("a listing naming its own store answered %v with %+v, want it whole", err, own)
	}

	var unnamed nodeapi.WorkspaceResult
	if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{}, &unnamed); err != nil || unnamed.Listed ||
		len(unnamed.Disks) != 1 {
		t.Errorf("a listing naming no store answered %v with %+v, want the families and nothing said whole", err,
			unnamed)
	}
}

// A HOST'S LISTING IS HELD TO ITS STORE AFTER ITS ENUMERATION AS BEFORE (#516 stage 4b): a store identity that
// changed, or could not be read, once the families were listed answers no listing at all.
func TestAHostsListingIsHeldToItsStoreAfterItsEnumeration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		stores []string
	}{
		{"another store after", []string{"ceph:b/pool", "ceph:a/pool"}},
		{"an unreadable store after", []string{"ceph:b/pool", ""}},
		{"an unreadable store before", []string{""}},
	} {
		r, host := launchingRunner(t, nil)
		r.provider = &familySizer{launchingHost: host, stores: tc.stores,
			disks: []provider.GoldenDisk{{Builder: "a", Bytes: 8 << 30}}}

		var out nodeapi.WorkspaceResult
		if err := r.goldenDisks(t.Context(), nodeapi.WorkspaceCommand{Store: "ceph:b/pool"}, &out); err == nil ||
			out.Listed {
			t.Errorf("%s: a listing answered %v with %+v, want it refused and nothing said whole", tc.name, err, out)
		}
	}
}
