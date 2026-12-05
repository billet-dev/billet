package app

import (
	"context"
	"fmt"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// verifiedImages answers which generation of an image passed verification for a guest
// contract, as a launch's `@verified` resolves it.
type verifiedImages interface {
	NewestVerifiedForContract(ctx context.Context, image, contract string) (ceph.Generation, bool, error)
}

// NodeImagesNow is how a Firecracker node reads which of the guest images named it holds a
// generation of that passed verification for its guest contract (#1544), the same
// question its launch's `@verified` asks of its store; nil for any other node, which says
// nothing of its images.
func NodeImagesNow(cfg *config.Config) func(ctx context.Context, names []string) ([]string, error) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Ceph == nil {
		return nil
	}
	cephCfg := *cfg.Node.Ceph

	return imagesHeld(func() (verifiedImages, error) { return ceph.New(cephCfg) }, firecracker.GuestContract)
}

// imagesHeld reads, of names, those open's store holds a generation of verified for
// contract. An image the store has none of is not held; a store that could not be asked
// is an error, never an empty answer.
func imagesHeld(open func() (verifiedImages, error), contract string,
) func(ctx context.Context, names []string) ([]string, error) {
	return func(ctx context.Context, names []string) ([]string, error) {
		if len(names) == 0 {
			return nil, nil
		}
		store, err := open()
		if err != nil {
			return nil, fmt.Errorf("open the guest image store: %w", err)
		}
		var held []string
		for _, name := range names {
			_, ok, err := store.NewestVerifiedForContract(ctx, name, contract)
			if err != nil {
				return nil, fmt.Errorf("read the verified generations of %s: %w", name, err)
			}
			if ok {
				held = append(held, name)
			}
		}

		return held, nil
	}
}
