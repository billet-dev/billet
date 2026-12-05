package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
)

// fakeVerified answers by image name, recording the contract it was asked against.
type fakeVerified struct {
	held      map[string]bool
	failOn    string
	contracts []string
}

func (f *fakeVerified) NewestVerifiedForContract(_ context.Context, image, contract string) (ceph.Generation, bool, error) {
	f.contracts = append(f.contracts, contract)
	if image == f.failOn {
		return ceph.Generation{}, false, errors.New("rbd: timed out")
	}

	return ceph.Generation{}, f.held[image], nil
}

// A FIRECRACKER NODE HOLDS AN IMAGE ONLY WHERE ITS STORE HAS A GENERATION OF IT VERIFIED FOR
// THE NODE'S GUEST CONTRACT (#1544), the question its launch's `@verified` asks; a store that
// could not be asked, or opened, is an error and never an answer that it holds none.
func TestANodeHoldsTheImagesItsStoreHasVerifiedForItsContract(t *testing.T) {
	t.Parallel()

	store := &fakeVerified{held: map[string]bool{"a": true, "c": true}}
	read := imagesHeld(func() (verifiedImages, error) { return store, nil }, firecracker.GuestContract)

	got, err := read(t.Context(), []string{"a", "b", "c"})
	if err != nil || !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("read = %v, %v; want [a c]", got, err)
	}
	for _, c := range store.contracts {
		if c != firecracker.GuestContract {
			t.Fatalf("asked against contract %q, want the node's own %q", c, firecracker.GuestContract)
		}
	}

	store.failOn = "b"
	if got, err := read(t.Context(), []string{"a", "b"}); err == nil {
		t.Fatalf("a store that could not answer read as holding %v", got)
	}

	broken := imagesHeld(func() (verifiedImages, error) { return nil, errors.New("no keyring") }, firecracker.GuestContract)
	if got, err := broken(t.Context(), []string{"a"}); err == nil {
		t.Fatalf("a store that could not be opened read as holding %v", got)
	}
}

// ONLY A FIRECRACKER NODE WITH ITS CEPH STORE IS ASKED WHAT IT HOLDS (#1544); any other says
// nothing of its images, and is placed as it was.
func TestOnlyAFirecrackerNodeReadsItsGuestImages(t *testing.T) {
	t.Parallel()

	for kind, want := range map[config.ProviderKind]bool{
		config.ProviderFirecracker: true, config.ProviderDocker: false, config.ProviderTart: false,
	} {
		cfg := &config.Config{Node: &config.NodeConfig{Provider: kind, Ceph: &config.CephConfig{}}}
		if got := NodeImagesNow(cfg) != nil; got != want {
			t.Errorf("%s: reads its images %v, want %v", kind, got, want)
		}
	}
	if NodeImagesNow(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}) != nil {
		t.Error("a Firecracker node with no store reads its images")
	}
}
