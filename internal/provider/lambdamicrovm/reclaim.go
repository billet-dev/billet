package lambdamicrovm

import (
	"context"
	"errors"
	"fmt"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/provider"
)

// OwnerTagKey is the tag every browser golden's image carries, its value the deployment that
// built it: what a reclaim proves an image its own by, read from the image itself, and what an
// IAM policy may hold a delete to.
const OwnerTagKey = "sh.billet.owner"

// ownerTags are an image's tags, for the deployment that builds it.
func ownerTags(deployment string) map[string]string {
	return map[string]string{OwnerTagKey: deployment}
}

// imagePrefix is every golden image's name's beginning, a builder's instance name.
var imagePrefix = provider.InstanceName("")

// GoldenDisks lists the goldens this node's store holds: every image named as billet names a
// builder, by its builder, its deployment as its owner tag says. An image whose tags cannot be read
// names no deployment, which the plane leaves alone; one gone between its listing and its read is
// left out. The listing errors rather than answers short.
func (p *Provider) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	images, err := p.cfg.Lambda.ListImages(ctx, imagePrefix)
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: list the golden images: %w", err)
	}

	var out []provider.GoldenDisk

	for _, listed := range images {
		builder, ok := provider.LeaseOf(listed.Name)
		if !ok {
			continue
		}

		disk := provider.GoldenDisk{Builder: builder, Disk: true, Shared: true}

		img, err := p.cfg.Lambda.GetImage(ctx, listed.ARN)

		switch {
		case errors.Is(err, awsmicrovm.ErrNotFound):
			continue
		case err == nil:
			disk.Deployment, disk.Read = img.Tags[OwnerTagKey], true
		default:
			p.cfg.Log.Warn("could not read a golden image's owner; it is left alone", "image", listed.Name,
				"error", err)
		}

		out = append(out, disk)
	}

	return out, nil
}

// ReclaimGolden deletes the image of builder's golden, which the plane asks only once its ledger
// names no golden of it. The image is proved this deployment's by its own owner tag, read again
// here, never by the plane's listing; one still building, one whose build this node still holds,
// and one any MicroVM still runs from are ErrGoldenInUse; one not listed is nothing to reclaim.
func (p *Provider) ReclaimGolden(ctx context.Context, builder string) error {
	// A DEPLOYMENT TO PROVE AGAINST, never the empty one an untagged image's missing tag would equal.
	if p.cfg.Build == nil || p.cfg.Build.Deployment == "" {
		return errors.New("lambdamicrovm: this node is configured for no golden build, so it proves no image its own")
	}

	name := provider.InstanceName(builder)
	if !recordRe.MatchString(name + ".json") {
		return fmt.Errorf("lambdamicrovm: %q names no builder billet makes", builder)
	}

	unlock := p.lock(name)
	defer unlock()

	if _, building, err := p.bs.get(name); err != nil || building {
		return errors.Join(err, fmt.Errorf("%w: this node still holds %s's build", provider.ErrGoldenInUse, name))
	}

	listed, err := p.cfg.Lambda.ListImages(ctx, name)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: list %s's image: %w", name, err)
	}

	var arn string

	for _, img := range listed {
		if img.Name == name {
			arn = img.ARN
		}
	}

	if arn == "" {
		return nil
	}

	img, err := p.cfg.Lambda.GetImage(ctx, arn)

	switch {
	case errors.Is(err, awsmicrovm.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("lambdamicrovm: read %s's image: %w", name, err)
	case img.Tags[OwnerTagKey] != p.cfg.Build.Deployment:
		return fmt.Errorf("lambdamicrovm: %s's image is not this deployment's", name)
	case img.State.Building():
		return fmt.Errorf("%w: %s's image is %s", provider.ErrGoldenInUse, name, img.State)
	}

	for _, version := range []string{img.Active, img.Failed} {
		if version == "" {
			continue
		}

		vms, err := p.cfg.Lambda.List(ctx, arn, version)
		if err != nil {
			return fmt.Errorf("lambdamicrovm: list the MicroVMs of %s's image: %w", name, err)
		}

		for i := range vms {
			if vms[i].State != awsmicrovm.StateTerminated {
				return fmt.Errorf("%w: a MicroVM still runs from %s's image", provider.ErrGoldenInUse, name)
			}
		}
	}

	if err := p.cfg.Lambda.DeleteImage(ctx, arn); err != nil && !errors.Is(err, awsmicrovm.ErrNotFound) {
		return fmt.Errorf("lambdamicrovm: delete %s's image: %w", name, err)
	}

	return nil
}
