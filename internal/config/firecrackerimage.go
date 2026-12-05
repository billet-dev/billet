package config

import (
	"slices"
	"strings"
	"unicode"
)

// firecrackerVerifiedSuffix asks a Firecracker tier for the newest generation of its
// guest image that passed verification for the node's guest contract.
const firecrackerVerifiedSuffix = "@verified"

// FirecrackerVerifiedImage is the guest image a Firecracker tier's `<name>@verified`
// names, and whether image is one. A pinned generation, `<name>@<generation>`, names
// itself and is not one: its launch resolves it or refuses it. Nor is a name a node could
// not say back whole in the ledger's comma-joined list (a comma, a space, a second `@`):
// such a tier is placed as it was before nodes said which images they hold (#1544).
func FirecrackerVerifiedImage(image string) (string, bool) {
	base, verified := strings.CutSuffix(strings.TrimSpace(image), firecrackerVerifiedSuffix)
	if !verified || base == "" || strings.ContainsAny(base, "@,") || strings.ContainsFunc(base, unicode.IsSpace) {
		return "", false
	}

	return base, true
}

// FirecrackerVerifiedName is the guest image this tier's `@verified` names on
// Firecracker, and whether it names one.
func (t Tier) FirecrackerVerifiedName() (string, bool) {
	return FirecrackerVerifiedImage(t.ImageFor(ProviderFirecracker))
}

// CatalogueFirecrackerVerifiedImages is every guest image a tier a Firecracker node of
// arch could launch names by `@verified`, once each and sorted: what such a node is
// asked whether it holds (#1544). A tier naming no architecture may run on any node, and
// an empty arch is a node that reported none, which is placed only such tiers.
func CatalogueFirecrackerVerifiedImages(tiers []Tier, arch Arch) []string {
	var out []string
	for i := range tiers {
		t := &tiers[i]
		if !t.AcceptsProvider(ProviderFirecracker) || (t.Arch != "" && t.Arch != arch) {
			continue
		}
		if name, ok := t.FirecrackerVerifiedName(); ok && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)

	return out
}
