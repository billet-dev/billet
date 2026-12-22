package setup

import (
	"context"
	"fmt"
	"io"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// readCephFSID is the id of the cluster cfg reaches on this host, or a test's.
var readCephFSID = func(ctx context.Context, cfg config.CephConfig) (string, error) {
	client, err := ceph.New(cfg)
	if err != nil {
		return "", err
	}

	return client.ReachedFSID(ctx)
}

// chooseCephFSID is the node.ceph.fsid `billet init` writes (#2398), and says which on notes: the one the operator gave;
// else the one the config being regenerated declares, never replaced by what this host reaches now, which is what it
// was declared against; else, where the config is for this host, the cluster it reaches. Empty writes none.
func chooseCephFSID(
	ctx context.Context, notes io.Writer, given, declared string, thisHost bool, user, keyring string,
) string {
	switch {
	case given != "":
		return given
	case declared != "":
		return declared
	case !thisHost:
		fmt.Fprintf(notes, "NOTE: node.ceph.fsid is not written, because this config is not measured on its host; "+
			"give --ceph-fsid what `ceph fsid` prints there, and the node refuses every other cluster\n")

		return ""
	}

	cfg := config.CephConfig{User: user, KeyringPath: keyring, ImagePool: "billet-images", CachePool: "billet-cache"}
	if cfg.User == "" {
		cfg.User = config.DefaultCephUser
	}

	fsid, err := readCephFSID(ctx, cfg)
	if err != nil {
		fmt.Fprintf(notes, "NOTE: node.ceph.fsid is not written, because the cluster this host reaches could not be "+
			"read (%v); add it once Ceph answers (`billet check` prints it), and the node refuses every other cluster\n",
			err)

		return ""
	}

	fmt.Fprintf(notes, "NOTE: node.ceph.fsid is %s, the cluster this host reaches; the node refuses every other\n", fsid)

	return fsid
}
