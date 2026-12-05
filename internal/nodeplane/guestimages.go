package nodeplane

import (
	"slices"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeapi"
)

// guestImagesAsked is the guest images a Firecracker node reporting archs is asked whether
// it holds: those a tier it could run names by `@verified`, once each and sorted. A node
// that reported no architecture runs only tiers naming none.
func guestImagesAsked(tiers []config.Tier, archs []config.Arch) []string {
	if len(archs) == 0 {
		return config.CatalogueFirecrackerVerifiedImages(tiers, "")
	}
	var out []string
	for _, arch := range archs {
		for _, name := range config.CatalogueFirecrackerVerifiedImages(tiers, arch) {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)

	return out
}

// negotiatedGuestImages is what of a registration's guest images is recorded (#1544): what
// it said, once each and sorted, and that it said, only where the wire carrying them was
// negotiated and the node vouched for the list; otherwise nothing, unknown.
func negotiatedGuestImages(req nodeapi.RegisterRequest, negotiated int) ([]string, bool) {
	if negotiated < nodeapi.VersionGuestImages || !req.ImagesKnown {
		return nil, false
	}
	var out []string
	for _, name := range req.Images {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)

	return out, true
}
