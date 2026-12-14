package nodeplane

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// A NODE'S GUEST IMAGES ARE RECORDED AS ITS REGISTRATION SAID THEM ONLY AT THE WIRE THAT SAYS
// THEM, AND ONLY WHERE IT VOUCHED FOR THE LIST (#1544): below it, or unvouched, unknown
// whatever it sent; at it, once each and sorted, an empty list a node that holds none.
func TestANodesGuestImagesAreReadOnlyAtTheWireThatSaysThem(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		version int
		images  []string
		known   bool
		want    []string
		wantSet bool
	}{
		{"said at the wire", nodeapi.VersionGuestImages, []string{"b", "a", "b", ""}, true, []string{"a", "b"}, true},
		// A NAME IT WAS NOT ASKED ABOUT is no placement's business, and is not written.
		{"said beside one not asked", nodeapi.VersionGuestImages, []string{"a", "z"}, true, []string{"a"}, true},
		{"none at the wire", nodeapi.VersionGuestImages, nil, true, nil, true},
		{"unvouched at the wire", nodeapi.VersionGuestImages, []string{"a"}, false, nil, false},
		{"said below the wire", nodeapi.VersionGuestImages - 1, []string{"a"}, true, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			reg := &recordingRegistrar{}
			p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithRegistrar(reg),
				WithTierCatalog([]config.Tier{
					{Label: "a", Provider: config.ProviderFirecracker, Image: "a@verified"},
					{Label: "b", Provider: config.ProviderFirecracker, Image: "b@verified"},
				}))

			node := releasedNode()
			node.Provider = config.ProviderFirecracker
			node.Version, node.MinVersion = tc.version, nodeapi.MinVersion
			node.Images, node.ImagesKnown = tc.images, tc.known

			if _, err := p.Register(t.Context(), node); err != nil {
				t.Fatalf("Register: %v", err)
			}

			reg.mu.Lock()
			got, calls := reg.last, reg.calls
			reg.mu.Unlock()

			if calls != 1 {
				t.Fatalf("the registrar was called %d times, want once", calls)
			}
			if !slices.Equal(got.GuestImages, tc.want) || got.GuestImagesKnown != tc.wantSet {
				t.Errorf("recorded %v, %v; want %v, %v", got.GuestImages, got.GuestImagesKnown, tc.want, tc.wantSet)
			}
		})
	}
}

// A REGISTRATION'S ANSWER ASKS A FIRECRACKER NODE AT THE WIRE ABOUT THE IMAGES ITS TIERS NAME
// BY `@verified` ON THE ARCHITECTURES IT REPORTED (#1544), and no other node, nor one below
// the wire, whose answer is byte for byte as before.
func TestARegistrationAsksAFirecrackerNodeAboutItsTiersVerifiedImages(t *testing.T) {
	t.Parallel()

	p := New(slog.New(slog.DiscardHandler), deployment, time.Minute, WithTierCatalog([]config.Tier{
		{Label: "x", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "ubuntu-2404-x64@verified"},
		{Label: "y", Provider: config.ProviderFirecracker, Arch: config.ArchARM64, Image: "ubuntu-2404-arm64@verified"},
		{Label: "z", Provider: config.ProviderFirecracker, Image: "browser-base@verified"},
		{Label: "p", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "pinned@20261106"},
		{Label: "d", Provider: config.ProviderDocker, Arch: config.ArchX64, Image: "docker@verified"},
		// PINNED TO ANOTHER NODE, AND CONFINED TO ANOTHER SITE: no work of either is ever
		// placed on n1 at site s1, so it is never asked about them.
		{Label: "q", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "pinned-elsewhere@verified",
			Node: "n2"},
		{Label: "r", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "other-site@verified",
			Site: "s2"},
		{Label: "s", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "mine@verified",
			Node: "n1", Site: "s1"},
		// #1541: A TIER LISTING s1 AMONG ITS SITES may run here; one listing only others never.
		{Label: "t", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "listed@verified",
			Sites: []string{"s2", "s1"}},
		{Label: "u", Provider: config.ProviderFirecracker, Arch: config.ArchX64, Image: "unlisted@verified",
			Sites: []string{"s2", "s3"}},
	}))

	ask := func(version int, kind config.ProviderKind, archs ...config.Arch) nodeapi.RegisterResponse {
		return p.wireResponse(version, nodeapi.RegisterRequest{Node: "n1", Site: "s1", Provider: kind,
			Architectures: archs})
	}

	if got, want := ask(nodeapi.VersionGuestImages, config.ProviderFirecracker, config.ArchX64).GuestImages,
		[]string{"browser-base", "listed", "mine", "ubuntu-2404-x64"}; !slices.Equal(got, want) {
		t.Errorf("an x64 node is asked about %v, want %v", got, want)
	}
	if got, want := ask(nodeapi.VersionGuestImages, config.ProviderFirecracker, config.ArchARM64, config.ArchX64).GuestImages,
		[]string{"browser-base", "listed", "mine", "ubuntu-2404-arm64", "ubuntu-2404-x64"}; !slices.Equal(got, want) {
		t.Errorf("a node of both is asked about %v, want %v", got, want)
	}
	if got, want := ask(nodeapi.VersionGuestImages, config.ProviderFirecracker).GuestImages,
		[]string{"browser-base"}; !slices.Equal(got, want) {
		t.Errorf("a node reporting no architecture is asked about %v, want %v", got, want)
	}
	if got := ask(nodeapi.VersionGuestImages, config.ProviderDocker, config.ArchX64).GuestImages; got != nil {
		t.Errorf("a Docker node is asked about %v", got)
	}

	// LITERAL, so moving the constant cannot move the boundary a fleet already runs.
	raw, err := json.Marshal(ask(92, config.ProviderFirecracker, config.ArchX64))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "guest_images") {
		t.Errorf("an answer at wire 92 carries what wire 93 added: %s", raw)
	}
}
