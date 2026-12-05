package config

import (
	"slices"
	"testing"
)

// A FIRECRACKER TIER'S `@verified` NAMES ITS IMAGE, and nothing else is one: a pinned
// generation names itself, and an empty name names nothing.
func TestAFirecrackerVerifiedImageIsItsName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ image, want string }{
		{"ubuntu-2404-x64@verified", "ubuntu-2404-x64"},
		{" ubuntu-2404-x64@verified ", "ubuntu-2404-x64"},
		{"ubuntu-2404-x64@g20261205", ""},
		{"ubuntu-2404-x64", ""},
		{"@verified", ""},
		{"a@b@verified", ""},
		{"a,b@verified", ""},
		{"a b@verified", ""},
		{"a\tb@verified", ""},
	} {
		got, ok := FirecrackerVerifiedImage(tc.image)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%q: %q, %v; want %q", tc.image, got, ok, tc.want)
		}
	}
}

// THE CATALOGUE A FIRECRACKER NODE IS ASKED ABOUT is the images its tiers name by
// `@verified`, once each and sorted: a tier of another architecture or another backend,
// or one pinning a generation, is no part of it; a tier naming no architecture is.
func TestTheCatalogueAFirecrackerNodeIsAskedAboutIsItsTiersVerifiedImages(t *testing.T) {
	t.Parallel()
	tiers := []Tier{
		{Label: "a", Provider: ProviderFirecracker, Arch: ArchX64, Image: "ubuntu-2404-x64@verified"},
		{Label: "b", Provider: ProviderFirecracker, Arch: ArchX64, Image: "ubuntu-2404-x64@verified"},
		{Label: "c", Provider: ProviderFirecracker, Image: "browser-base@verified"},
		{Label: "d", Provider: ProviderFirecracker, Arch: ArchARM64, Image: "ubuntu-2404-arm64@verified"},
		{Label: "e", Provider: ProviderFirecracker, Arch: ArchX64, Image: "ubuntu-2404-x64@g20261205"},
		{Label: "f", Provider: ProviderDocker, Arch: ArchX64, Image: "docker-only@verified"},
	}
	if got, want := CatalogueFirecrackerVerifiedImages(tiers, ArchX64), []string{"browser-base", "ubuntu-2404-x64"}; !slices.Equal(got, want) {
		t.Errorf("x64: %v, want %v", got, want)
	}
	if got, want := CatalogueFirecrackerVerifiedImages(tiers, ""), []string{"browser-base"}; !slices.Equal(got, want) {
		t.Errorf("a node reporting no architecture: %v, want %v", got, want)
	}
}
