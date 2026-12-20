package main

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
)

// BILLET STATUS SAYS WHAT OPEN CHECKOUTS ARE CHARGED AND AGAINST WHICH LIMIT (#516): not limited
// where none is set, each limit set, and how many are charged a size the ledger cannot tell.
func TestStatusSaysWhatWorkspacesStorageIsChargedAndAgainstWhat(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		w       *config.WorkspacesConfig
		charges alloc.StorageCharges
		want    string
	}{
		{"no limit", &config.WorkspacesConfig{}, alloc.StorageCharges{Charged: int64(64 * config.GiB)},
			"storage   open workspaces' disks charged 64GiB, goldens' 0B; not limited (server.workspaces sets no max_storage or " +
				"max_storage_per_owner)"},
		{"both limits", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB, MaxStoragePerOwner: 256 * config.GiB},
			alloc.StorageCharges{Charged: int64(64 * config.GiB)},
			"storage   open workspaces' disks charged 64GiB, goldens' 0B, together 64GiB of max_storage 2TiB, each owner " +
				"held to 256GiB"},
		{"goldens (#516 stage 4)", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			alloc.StorageCharges{Charged: int64(64 * config.GiB), GoldensCharged: int64(16 * config.GiB), GoldensUnknown: 1},
			"storage   open workspaces' disks charged 64GiB, goldens' 16GiB, together 80GiB of max_storage 2TiB; 1 charged " +
				"a size this ledger cannot tell (billet check names them)"},
		{"stores not yet held to the limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			alloc.StorageCharges{UnenforcedStores: []alloc.UnenforcedStore{{Store: "ceph:a/pool", Goldens: 2},
				{Store: "ceph:b/pool", Goldens: 1, Listed: true}}},
			"storage   open workspaces' disks charged 0B, goldens' 0B, together 0B of max_storage 2TiB; goldens not yet " +
				"held to max_storage in ceph:a/pool: 2 goldens, held to the limit once a host of it at wire 135 or " +
				"newer lists it; goldens not yet held to max_storage in ceph:b/pool: 1 goldens with unread disks " +
				"published or retired since its last listing, read on its next"},
		{"unknown", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB}, alloc.StorageCharges{Unknown: 3},
			"storage   open workspaces' disks charged 0B, goldens' 0B, together 0B of max_storage 2TiB; 3 charged a size this ledger cannot tell " +
				"(billet check names them)"},
	} {
		if got := storageStatusLine(tc.w, tc.charges); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, strings.TrimSpace(tc.want))
		}
	}
}
