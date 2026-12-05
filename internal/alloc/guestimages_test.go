package alloc

import (
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
)

// WHAT A REGISTRATION SAYS OF ITS GUEST IMAGES IS RECORDED ONLY FROM A FIRECRACKER NODE AT THE
// WIRE THAT SAYS IT, THAT SAID IT (#1544), once each and sorted; anything else is unknown.
func TestARegistrationsGuestImagesAreRecordedOnlyWhereTheyAreSaid(t *testing.T) {
	t.Parallel()

	at := func(kind config.ProviderKind, wire int, known bool, images ...string) NodeRegistration {
		return NodeRegistration{Provider: kind, WireVersion: wire, GuestImagesKnown: known, GuestImages: images}
	}

	for _, tc := range []struct {
		name   string
		reg    NodeRegistration
		images []string
		known  bool
	}{
		{"said at the wire", at(config.ProviderFirecracker, GuestImagesWireVersion, true, "b", "a", "b"),
			[]string{"a", "b"}, true},
		{"none said at the wire", at(config.ProviderFirecracker, GuestImagesWireVersion, true), nil, true},
		{"unsaid at the wire", at(config.ProviderFirecracker, GuestImagesWireVersion, false, "a"), nil, false},
		{"said below the wire", at(config.ProviderFirecracker, GuestImagesWireVersion-1, true, "a"), nil, false},
		{"said by another backend", at(config.ProviderDocker, GuestImagesWireVersion, true, "a"), nil, false},
		// A NAME THE COMMA-JOINED COLUMN COULD NOT HOLD, or that is no image's name, is dropped.
		{"names no tier says", at(config.ProviderFirecracker, GuestImagesWireVersion, true, "a,b", "c@verified", " ", "d"),
			[]string{"d"}, true},
	} {
		images, known := recordedGuestImages(tc.reg)
		if !slices.Equal(images, tc.images) || known != tc.known {
			t.Errorf("%s: recorded %v, %v; want %v, %v", tc.name, images, known, tc.images, tc.known)
		}
	}
}

// A FIRECRACKER TIER'S `@verified` IS PLACED ON A HOST AT THE WIRE THAT SAYS WHICH IMAGES IT
// HOLDS ONLY ONCE IT SAID IT HOLDS THAT ONE (#1544), read back from the ledger its registration
// wrote: a host that has not said, or said it holds another, is placed none; an older host,
// a pinned generation and another backend's tier are placed as before.
func TestAVerifiedFirecrackerTierIsPlacedOnlyOnAHostThatSaidItHoldsTheImage(t *testing.T) {
	t.Parallel()

	verified := tier("verified", 2, 4*config.GiB)
	verified.Image = "ubuntu-2404-x64@verified"
	pinned := tier("pinned", 2, 4*config.GiB)
	pinned.Image = "ubuntu-2404-x64@20261106"

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{verified, pinned})

	register := func(name string, wire int, known bool, images ...string) {
		t.Helper()

		reg := testRegistration(name, config.ProviderFirecracker)
		reg.WireMin, reg.WireVersion, reg.WireMax = 12, wire, wire
		reg.GuestImagesKnown, reg.GuestImages = known, images

		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", name, err)
		}
	}

	waited := func() []ImagesWaited {
		t.Helper()

		got, err := a.NodesWaitingForImages(t.Context())
		if err != nil {
			t.Fatalf("NodesWaitingForImages: %v", err)
		}

		return got
	}

	register("a-importing", GuestImagesWireVersion, false)

	if got := headroom(t, a, "verified"); got != 0 {
		t.Fatalf("verified headroom on a host that has not said what it holds = %d, want 0", got)
	}
	if got := waited(); len(got) != 1 || got[0].Node != "a-importing" || !got[0].Unsaid ||
		!slices.Equal(got[0].Lacking, []string{"ubuntu-2404-x64"}) {
		t.Fatalf("status reads %+v of a host that has not said, want it unsaid, lacking ubuntu-2404-x64", got)
	}
	if got := headroom(t, a, "pinned"); got == 0 {
		t.Fatal("a pinned generation could not use a host that has not said what it holds")
	}

	register("a-importing", GuestImagesWireVersion, true, "ubuntu-2404-arm64")

	if got := headroom(t, a, "verified"); got != 0 {
		t.Fatalf("verified headroom on a host holding another image = %d, want 0", got)
	}
	if got := waited(); len(got) != 1 || got[0].Unsaid || !slices.Equal(got[0].Lacking, []string{"ubuntu-2404-x64"}) {
		t.Fatalf("status reads %+v of a host holding another image, want it said, lacking ubuntu-2404-x64", got)
	}

	register("a-importing", GuestImagesWireVersion, true, "ubuntu-2404-arm64", "ubuntu-2404-x64")

	if got := headroom(t, a, "verified"); got == 0 {
		t.Fatal("a host that said it holds the image was placed none of its work")
	}
	if got := waited(); len(got) != 0 {
		t.Fatalf("status reads %+v waiting once the host holds its image", got)
	}
}

// AN OLDER FIRECRACKER HOST IS PLACED A VERIFIED TIER AS BEFORE (#1544), since it cannot say
// which images it holds, and NAMED TO SORT AFTER the host that has not said, so a placement
// that still counted the importing host would choose it first.
func TestAnOlderFirecrackerHostIsPlacedAVerifiedTierAsBefore(t *testing.T) {
	t.Parallel()

	verified := tier("verified", 2, 4*config.GiB)
	verified.Image = "ubuntu-2404-x64@verified"

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{verified})

	importing := testRegistration("a-importing", config.ProviderFirecracker)
	importing.WireMin, importing.WireVersion, importing.WireMax = 12, GuestImagesWireVersion, GuestImagesWireVersion

	older := testRegistration("b-older", config.ProviderFirecracker)
	older.WireMin, older.WireVersion, older.WireMax = 12, GuestImagesWireVersion-1, GuestImagesWireVersion-1
	// SAID BELOW THE WIRE, which is not recorded, so it cannot be what places it.
	older.GuestImagesKnown = true

	for _, reg := range []NodeRegistration{importing, older} {
		if _, err := a.RegisterNode(t.Context(), reg); err != nil {
			t.Fatalf("RegisterNode(%s): %v", reg.Name, err)
		}
	}

	leases, err := a.Escrow(t.Context(), "verified", 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("Escrow = %v, %v", leases, err)
	}
	if leases[0].TargetNode != "b-older" {
		t.Fatalf("verified lease placed on %q, want b-older", leases[0].TargetNode)
	}
}

// A TIER SPANNING BACKENDS IS JUDGED BY THE HOST'S IMAGE (#1544): its Firecracker image names
// `@verified` and its Docker image is plain, so a Docker host at the wire still serves it, and
// only the Firecracker host that has not said is passed over.
func TestAVerifiedFirecrackerImageExcludesOnlyTheFirecrackerHostOfAMixedTier(t *testing.T) {
	t.Parallel()

	mixed := config.Tier{
		Label: "mixed", Providers: []config.ProviderKind{config.ProviderDocker, config.ProviderFirecracker},
		GuestOS: config.GuestLinux, VCPU: 2, Memory: 4 * config.GiB,
		Launch: map[config.ProviderKind]config.TierLaunch{
			config.ProviderDocker:      {Image: "ubuntu-2404-x64"},
			config.ProviderFirecracker: {Image: "ubuntu-2404-x64@verified"},
		},
	}

	a := newBareAllocator(t, Limits{MaxVCPU: 64, MaxMemory: 128 * config.GiB}, []config.Tier{mixed})

	host := func(name string, kind config.ProviderKind, known bool, images ...string) nodeRow {
		return nodeRow{name: name, provider: kind, vcpu: 64, memory: 128 * config.GiB, wire: GuestImagesWireVersion,
			backend: &nodeBackend{imagesKnown: known, guestImages: images}}
	}

	rows := []nodeRow{
		host("a-docker", config.ProviderDocker, false),
		host("b-firecracker-unsaid", config.ProviderFirecracker, false),
		host("c-firecracker-other", config.ProviderFirecracker, true, "browser-base"),
		host("d-firecracker-holding", config.ProviderFirecracker, true, "browser-base", "ubuntu-2404-x64"),
	}

	var got []string
	for _, n := range a.eligibleFrom(rows, mixed, 0) {
		got = append(got, n.name)
	}

	if want := []string{"a-docker", "d-firecracker-holding"}; !slices.Equal(got, want) {
		t.Fatalf("a mixed tier is eligible on %v, want %v", got, want)
	}
}
