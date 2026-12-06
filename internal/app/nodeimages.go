package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// verifiedImages answers which generation of an image passed verification for a guest
// contract, as a launch's `@verified` resolves it.
type verifiedImages interface {
	NewestVerifiedForContract(ctx context.Context, image, contract string) (ceph.Generation, bool, error)
}

// bootKernels is what tells a node which kernel a launch of a generation boots: the
// Firecracker provider's BootKernel.
type bootKernels interface {
	BootKernel(ctx context.Context, image string) (string, error)
}

// THE FIRECRACKER PROVIDER IS ONE, or NodeImagesNow's assertion fails quietly and every node
// says nothing of its images, held from every `@verified` tier.
var _ bootKernels = (*firecracker.Provider)(nil)

// NodeImagesNow is how a Firecracker node reads which of the guest images named it can boot
// (#1544): those its store holds a generation of that passed verification for its guest
// contract, whose kernel is on this host, as its launch's `@verified` resolves them; nil
// for any other node, which says nothing of its images.
func NodeImagesNow(cfg *config.Config, p provider.Provider) func(ctx context.Context, names []string) ([]string, error) {
	kernels, ok := p.(bootKernels)
	if !ok {
		return nil
	}

	return nodeImagesNow(cfg, func(c config.CephConfig) (verifiedImages, error) { return ceph.New(c) }, kernels)
}

// nodeImagesNow is NodeImagesNow over the store open makes of the node's Ceph block.
func nodeImagesNow(cfg *config.Config, open func(config.CephConfig) (verifiedImages, error), kernels bootKernels,
) func(ctx context.Context, names []string) ([]string, error) {
	if cfg.Node == nil || cfg.Node.Provider != config.ProviderFirecracker || cfg.Node.Ceph == nil || kernels == nil {
		return nil
	}
	cephCfg := *cfg.Node.Ceph

	return imagesHeld(func() (verifiedImages, error) { return open(cephCfg) }, firecracker.GuestContract, kernels)
}

// imagesHeld reads, of names, those open's store holds a generation of verified for
// contract whose kernel kernels finds on this host. An image the store has none of, or
// whose kernel is not here, is not held; a store or a kernel record that could not be read
// is an error, never an empty answer.
func imagesHeld(open func() (verifiedImages, error), contract string, kernels bootKernels,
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
			generation, ok, err := store.NewestVerifiedForContract(ctx, name, contract)
			if err != nil {
				return nil, fmt.Errorf("read the verified generations of %s: %w", name, err)
			}
			if !ok {
				continue
			}
			// AND ITS KERNEL HERE, as its launch asks: on a site cluster several hosts share,
			// another may have imported the image this one has not.
			switch _, err := kernels.BootKernel(ctx, name+"@"+generation.Name); {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				return nil, fmt.Errorf("read the kernel %s@%s boots: %w", name, generation.Name, err)
			default:
				held = append(held, name)
			}
		}

		return held, nil
	}
}
