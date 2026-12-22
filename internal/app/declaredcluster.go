package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// holdDeclaredCluster refuses a node whose configuration declares its cluster (node.ceph.fsid, #2398) and reaches
// another. A cluster that does not answer is could-not-tell and refuses nothing, since a host's node and its Ceph
// start together: every command of the node's is held to the declared cluster all the same.
func holdDeclaredCluster(ctx context.Context, cfg *config.Config, log *slog.Logger) error {
	if cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Ceph == nil || cfg.Node.Ceph.FSID == "" {
		return nil
	}

	client, err := ceph.New(*cfg.Node.Ceph)
	if err != nil {
		return err
	}

	switch _, err := client.StoreID(ctx); {
	case provider.IsStoreElsewhere(err):
		return fmt.Errorf("billet: %s reaches another cluster than node.ceph.fsid declares, so this node does not "+
			"start: point it at that cluster, or, if this node's storage was moved on purpose, declare the new one: %w",
			cfg.Node.Ceph.ConfPathOrDefault(), err)
	case err != nil:
		log.Warn("could not tell whether the cluster this node reaches is the one node.ceph.fsid declares; every "+
			"operation is refused on any other", "fsid", cfg.Node.Ceph.FSID, "error", err)
	}

	return nil
}
