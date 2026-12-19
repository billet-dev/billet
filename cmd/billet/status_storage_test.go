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
			"storage   open workspaces' disks charged 64GiB; not limited (server.workspaces sets no max_storage or " +
				"max_storage_per_owner)"},
		{"both limits", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB, MaxStoragePerOwner: 256 * config.GiB},
			alloc.StorageCharges{Charged: int64(64 * config.GiB)},
			"storage   open workspaces' disks charged 64GiB of max_storage 2TiB, each owner held to 256GiB"},
		{"unknown", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB}, alloc.StorageCharges{Unknown: 3},
			"storage   open workspaces' disks charged 0B of max_storage 2TiB; 3 charged a size this ledger cannot tell " +
				"(billet check names them)"},
	} {
		if got := storageStatusLine(tc.w, tc.charges); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, strings.TrimSpace(tc.want))
		}
	}
}
