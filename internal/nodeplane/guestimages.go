package nodeplane

import (
	"slices"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// guestImagesAsked is the guest images a Firecracker node registering as req is asked
// whether it holds (#1544): those a tier placement could put on it names by `@verified`,
// once each and sorted. A tier pinned to another node or confined to another site is none
// of its work, and one naming an architecture it did not report neither; a node that
// reported no architecture runs only tiers naming none.
func guestImagesAsked(tiers []config.Tier, req nodeapi.RegisterRequest) []string {
	mine := make([]config.Tier, 0, len(tiers))
	for i := range tiers {
		t := &tiers[i]
		if (t.Node != "" && t.Node != req.Node) || (t.Site != "" && t.Site != req.Site) {
			continue
		}
		mine = append(mine, *t)
	}
	if len(req.Architectures) == 0 {
		return config.CatalogueFirecrackerVerifiedImages(mine, "")
	}
	var out []string
	for _, arch := range req.Architectures {
		for _, name := range config.CatalogueFirecrackerVerifiedImages(mine, arch) {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)

	return out
}

// negotiatedGuestImages is what of a registration's guest images is recorded (#1544): of
// the images it was asked about, those it said it holds, once each and sorted, and that it
// said, only where the wire carrying them was negotiated and the node vouched for the list;
// otherwise nothing, unknown. A name it was not asked about is no placement's business, and
// keeping only asked names bounds what one registration can write.
func negotiatedGuestImages(req nodeapi.RegisterRequest, negotiated int, asked []string) ([]string, bool) {
	if negotiated < nodeapi.VersionGuestImages || !req.ImagesKnown {
		return nil, false
	}
	var out []string
	for _, name := range asked {
		if slices.Contains(req.Images, name) {
			out = append(out, name)
		}
	}

	return out, true
}
