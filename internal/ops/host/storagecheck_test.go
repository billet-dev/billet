package host

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// fakeCharges answers what open workspaces' checkouts are charged.
type fakeCharges struct {
	charges alloc.StorageCharges
	err     error
}

func (f fakeCharges) WorkspaceStorageCharges(context.Context) (alloc.StorageCharges, error) {
	return f.charges, f.err
}

// BILLET CHECK SAYS WHAT WORKSPACES' CHECKOUTS ARE CHARGED AND AGAINST WHICH LIMIT (#516): that
// storage is not limited where nothing is set, the limit where one is, every workspace of unknown
// charge by name with what an operator does about it, and a read that failed as one, never as none.
func TestCheckSaysWhatWorkspacesStorageIsChargedAndAgainstWhat(t *testing.T) {
	t.Parallel()

	unknown := alloc.StorageCharges{Charged: int64(64 * config.GiB), Unknown: 7, Named: []alloc.UnknownCharge{
		{ID: "w1", Name: "old", Owner: "octocat", State: "suspended"},
	}}

	for _, tc := range []struct {
		name    string
		w       *config.WorkspacesConfig
		charges fakeCharges
		want    []string
		not     []string
	}{
		{"no limit", &config.WorkspacesConfig{}, fakeCharges{charges: alloc.StorageCharges{Charged: int64(64 * config.GiB)}},
			[]string{"storage  workspaces' storage is not limited", "charged 64GiB"}, []string{"cannot tell"}},
		{"a deployment's limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{Charged: int64(64 * config.GiB)}},
			[]string{"charged 64GiB and goldens' 0B, together 64GiB of server.workspaces.max_storage 2TiB",
				"beside the one it replaces"}, []string{"not limited"}},
		{"goldens summed into the deployment's limit (#516 stage 4)", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{Charged: int64(64 * config.GiB), GoldensCharged: int64(16 * config.GiB)}},
			[]string{"disks are charged 64GiB and goldens' 16GiB, together 80GiB of server.workspaces.max_storage 2TiB"},
			[]string{"not yet held"}},
		{"goldens of unknown charge under the limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{GoldensUnknown: 2, NamedGoldens: []string{"g1 (repository, " +
				"published, acme/app, in ceph:a/pool), and 1 more"}}},
			[]string{"2 goldens' disks are a size this ledger cannot tell, so server.workspaces.max_storage refuses " +
				"every create and fork", "g1 (repository, published, acme/app, in ceph:a/pool), and 1 more",
				"read it on its next pass"}, nil},
		{"goldens of unknown charge with no limit", &config.WorkspacesConfig{},
			fakeCharges{charges: alloc.StorageCharges{GoldensUnknown: 1, NamedGoldens: []string{"g1"}}},
			[]string{"which server.workspaces.max_storage, once set, refuses"}, nil},
		{"stores not yet held to the limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{UnenforcedStores: []alloc.UnenforcedStore{
				{Store: "ceph:a/pool", Goldens: 2}, {Store: "ceph:b/pool", Goldens: 1, Listed: true}}}},
			[]string{"not yet held to server.workspaces.max_storage in store ceph:a/pool: 2 goldens, held to the limit " +
				"once a host of it at wire 135 or newer lists it", "in store ceph:b/pool: 1 goldens with unread disks " +
				"published or retired since its last listing"}, []string{"cannot tell"}},
		{"both limits", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB, MaxStoragePerOwner: 256 * config.GiB},
			fakeCharges{charges: alloc.StorageCharges{}},
			[]string{"of server.workspaces.max_storage 2TiB", "each owner is held to server.workspaces." +
				"max_storage_per_owner 256GiB"}, nil},
		{"an owner's limit", &config.WorkspacesConfig{MaxStoragePerOwner: 256 * config.GiB},
			fakeCharges{charges: alloc.StorageCharges{}}, []string{"max_storage_per_owner 256GiB"}, nil},
		{"unknown under a limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB}, fakeCharges{charges: unknown},
			[]string{"7 open workspaces are charged a size this ledger cannot tell",
				"so the storage limit refuses creates and forks", "w1 (old, octocat's, suspended), and 6 more",
				"resume or start each"}, nil},
		{"unknown with no limit", &config.WorkspacesConfig{}, fakeCharges{charges: unknown},
			[]string{"which a storage limit, once set, refuses every create and fork"}, nil},
		{"an unsized node under a limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{UnsizedNodes: []string{"ubuntu-02", "ubuntu-03"}}},
			[]string{"node(s) ubuntu-02, ubuntu-03 run workspaces and said no size", "upgrade them"}, nil},
		{"an unread golden under a limit", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{charges: alloc.StorageCharges{UnreadGoldens: []string{"g1", "g2"}}},
			[]string{"golden(s) g1, g2: no capture or find has read their disk", "refuses every create from them"},
			nil},
		{"an unread golden with no limit", &config.WorkspacesConfig{},
			fakeCharges{charges: alloc.StorageCharges{UnreadGoldens: []string{"g1"}}}, nil, []string{"g1"}},
		{"an unsized node with no limit", &config.WorkspacesConfig{},
			fakeCharges{charges: alloc.StorageCharges{UnsizedNodes: []string{"ubuntu-02"}}}, nil,
			[]string{"ubuntu-02"}},
		{"a read that failed", &config.WorkspacesConfig{MaxStorage: 2 * config.TiB},
			fakeCharges{err: errors.New("disk I/O error")}, []string{"could not be read: disk I/O error"},
			[]string{"not limited", "charged 0B"}},
	} {
		var out bytes.Buffer

		reportWorkspaceStorage(t.Context(), cli.Env{Stdout: &out},
			&config.Config{Server: &config.ServerConfig{Workspaces: tc.w}}, tc.charges)

		for _, want := range tc.want {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: printed %q, want it to say %q", tc.name, out.String(), want)
			}
		}

		for _, not := range tc.not {
			if strings.Contains(out.String(), not) {
				t.Errorf("%s: printed %q, which says %q", tc.name, out.String(), not)
			}
		}
	}

	// NOTHING FOR A DEPLOYMENT THAT RUNS NO WORKSPACES.
	var out bytes.Buffer

	reportWorkspaceStorage(t.Context(), cli.Env{Stdout: &out}, &config.Config{Server: &config.ServerConfig{}},
		fakeCharges{})

	if out.Len() != 0 {
		t.Errorf("a deployment with no workspaces printed %q", out.String())
	}
}
