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

// ImageNamePattern is every golden image's name as an IAM resource matches it, and every code
// artifact's directory under ArtifactPrefix.
func ImageNamePattern() string { return imagePrefix + "*" }

// GoldenDisks lists the goldens this node's store holds: every image named as billet names a
// builder, by its builder, its deployment as its owner tag says. An image whose tags cannot be read,
// a NotFound for one just listed among them, names no deployment, which the plane leaves alone. The
// listing errors rather than answers short.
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
		case err == nil && (img.State == awsmicrovm.ImageDeleted || img.State == awsmicrovm.ImageDeleting):
			// GOING ALREADY: no golden to reclaim, and no pass asks it again.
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

// ReclaimGolden deletes the image of builder's golden, which the plane asks once its ledger names
// no golden of it, or of a golden it is removing once the ledger counts no session or workspace
// holding it: that holder count is the guard, and what this node checks is a second one. The image
// is proved this deployment's by its own owner tag, read again here, never by the plane's listing.
// One still building, one whose build this node still holds, one being deleted, and one any
// MicroVM of its version has not been seen terminated are ErrGoldenInUse; one in a state billet
// never makes (an update's), or naming no version to check, is could-not-tell; one not listed, or
// deleted, is nothing to reclaim.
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

	_, building, err := p.bs.get(name)

	switch {
	case err != nil:
		return err
	case building:
		return fmt.Errorf("%w: this node still holds %s's build", provider.ErrGoldenInUse, name)
	}

	listed, err := p.cfg.Lambda.ListImages(ctx, name)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: list %s's image: %w", name, err)
	}

	var arn string

	for _, img := range listed {
		if img.Name != name {
			continue
		}

		// ONE IMAGE OF THE NAME, or could-not-tell: which of two to judge is no choice billet makes.
		if arn != "" {
			return fmt.Errorf("lambdamicrovm: %s is listed as more than one image", name)
		}

		arn = img.ARN
	}

	if arn == "" {
		return nil
	}

	// A LISTED IMAGE NOT FOUND IS COULD-NOT-TELL, never one gone: the listing just named it.
	img, err := p.cfg.Lambda.GetImage(ctx, arn)

	switch {
	case err != nil:
		return fmt.Errorf("lambdamicrovm: read %s's image: %w", name, err)
	case img.State == awsmicrovm.ImageDeleted:
		// DELETED DELETES NOTHING, whatever its tags still say.
		return nil
	case img.Tags[OwnerTagKey] != p.cfg.Build.Deployment:
		return fmt.Errorf("lambdamicrovm: %s's image does not carry this deployment's owner tag", name)
	case img.State.Building(), img.State == awsmicrovm.ImageDeleting:
		return fmt.Errorf("%w: %s's image is %s", provider.ErrGoldenInUse, name, img.State)
	case img.State != awsmicrovm.ImageCreated && img.State != awsmicrovm.ImageCreateFailed && img.State != awsmicrovm.ImageDeleteFailed:
		// AN UPDATE'S STATE: billet never updates a golden's image, and one updated may hold
		// versions its latest active and failed do not name.
		return fmt.Errorf("lambdamicrovm: %s's image is %s, which billet never makes", name, img.State)
	}

	versions := 0

	for _, version := range []string{img.Active, img.Failed} {
		if version == "" {
			continue
		}

		versions++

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

	// AN IMAGE NAMING NO VERSION PROVES NOTHING OF ITS MICROVMS, whatever its state says.
	if versions == 0 {
		return fmt.Errorf("lambdamicrovm: %s's image names no version whose MicroVMs could be checked", name)
	}

	// A DELETE ANSWERED NOTFOUND IS COULD-NOT-TELL, as a read is: the listing just named the image.
	if err := p.cfg.Lambda.DeleteImage(ctx, arn); err != nil {
		return fmt.Errorf("lambdamicrovm: delete %s's image: %w", name, err)
	}

	// A FAILED BUILD'S LOG IS LEFT, its lines to expire, as at its end.
	if img.State != awsmicrovm.ImageCreateFailed {
		p.deleteLog(ctx, name)
	}

	return nil
}
