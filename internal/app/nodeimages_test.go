package app

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"io/fs"
	"slices"
	"strings"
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

	if !f.held[image] {
		return ceph.Generation{}, false, nil
	}

	return ceph.Generation{Name: "g1"}, true, nil
}

// fakeKernels answers a launch's kernel by image, recording what it was asked.
type fakeKernels struct {
	missing map[string]bool
	failOn  string
	asked   []string
}

func (f *fakeKernels) BootKernel(_ context.Context, image string) (string, error) {
	f.asked = append(f.asked, image)
	name, _, _ := strings.Cut(image, "@")
	switch {
	case name == f.failOn:
		return "", errors.New("ceph: read the kernel record: timed out")
	case f.missing[name]:
		return "", fmt.Errorf("firecracker: %s was verified against kernel vmlinux-x, which is not on this host: %w",
			image, fs.ErrNotExist)
	}

	return "/var/lib/billet/kernels/vmlinux-x", nil
}

// A FIRECRACKER NODE HOLDS AN IMAGE ONLY WHERE ITS STORE HAS A GENERATION OF IT VERIFIED FOR
// THE NODE'S GUEST CONTRACT (#1544), the question its launch's `@verified` asks, of the store
// its node.ceph names; a store that could not be asked, or opened, is an error and never an
// answer that it holds none.
func TestANodeHoldsTheImagesItsStoreHasVerifiedForItsContract(t *testing.T) {
	t.Parallel()

	store := &fakeVerified{held: map[string]bool{"a": true, "c": true}}
	kernels := &fakeKernels{}
	var opened []config.CephConfig
	cfg := &config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker,
		Ceph: &config.CephConfig{ImagePool: "billet-images"}}}

	read := nodeImagesNow(cfg, func(c config.CephConfig) (verifiedImages, error) {
		opened = append(opened, c)

		return store, nil
	}, kernels)

	got, err := read(t.Context(), []string{"a", "b", "c"})
	if err != nil || !slices.Equal(got, []string{"a", "c"}) {
		t.Fatalf("read = %v, %v; want [a c]", got, err)
	}
	if len(opened) != 1 || opened[0].ImagePool != "billet-images" {
		t.Fatalf("opened %+v, want the node's own Ceph block", opened)
	}
	if len(store.contracts) != 3 {
		t.Fatalf("asked %d times, want once an image", len(store.contracts))
	}
	if !slices.Equal(kernels.asked, []string{"a@g1", "c@g1"}) {
		t.Fatalf("asked the kernels of %v, want each held image's newest verified generation", kernels.asked)
	}

	// A GENERATION WHOSE KERNEL IS NOT ON THIS HOST IS NOT HELD, as its launch would refuse
	// it; a kernel record that could not be read could not tell.
	kernels.missing = map[string]bool{"c": true}
	if got, err := read(t.Context(), []string{"a", "c"}); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("with c's kernel missing: %v, %v; want [a]", got, err)
	}
	kernels.failOn = "a"
	if got, err := read(t.Context(), []string{"a"}); err == nil || !strings.Contains(err.Error(), "read the kernel a@g1 boots") {
		t.Fatalf("a kernel record that could not be read read as %v, %v", got, err)
	}
	kernels.failOn, kernels.missing = "", nil
	for _, c := range store.contracts {
		if c != firecracker.GuestContract {
			t.Fatalf("asked against contract %q, want the node's own %q", c, firecracker.GuestContract)
		}
	}

	store.failOn = "b"
	if got, err := read(t.Context(), []string{"a", "b"}); err == nil ||
		!strings.Contains(err.Error(), "read the verified generations of b") {
		t.Fatalf("a store that could not answer read as %v, %v", got, err)
	}

	broken := nodeImagesNow(cfg, func(config.CephConfig) (verifiedImages, error) {
		return nil, errors.New("no keyring")
	}, kernels)
	if got, err := broken(t.Context(), []string{"a"}); err == nil ||
		!strings.Contains(err.Error(), "open the guest image store") {
		t.Fatalf("a store that could not be opened read as %v, %v", got, err)
	}
}

// ONLY A FIRECRACKER NODE WITH ITS CEPH STORE IS ASKED WHAT IT HOLDS (#1544); any other says
// nothing of its images, and is placed as it was.
func TestOnlyAFirecrackerNodeReadsItsGuestImages(t *testing.T) {
	t.Parallel()

	open := func(config.CephConfig) (verifiedImages, error) { return &fakeVerified{}, nil }

	for kind, want := range map[config.ProviderKind]bool{
		config.ProviderFirecracker: true, config.ProviderDocker: false, config.ProviderTart: false,
	} {
		cfg := &config.Config{Node: &config.NodeConfig{Provider: kind, Ceph: &config.CephConfig{}}}
		if got := nodeImagesNow(cfg, open, &fakeKernels{}) != nil; got != want {
			t.Errorf("%s: reads its images %v, want %v", kind, got, want)
		}
	}
	if nodeImagesNow(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker}}, open,
		&fakeKernels{}) != nil {
		t.Error("a Firecracker node with no store reads its images")
	}
	// A PROVIDER THAT CANNOT SAY WHICH KERNEL A LAUNCH BOOTS cannot say what it can boot.
	if NodeImagesNow(&config.Config{Node: &config.NodeConfig{Provider: config.ProviderFirecracker,
		Ceph: &config.CephConfig{}}}, nil) != nil {
		t.Error("a node whose provider names no kernel reads its images")
	}
}

// THE NODE'S LOOP READS ITS IMAGES THROUGH NodeImagesNow OF ITS OWN CONFIG AND PROVIDER
// (#1544), so the mechanism the tests above prove is the one a node runs, and the provider it
// asks for a launch's kernel is the one that launches.
func TestANodesLoopReadsItsImagesFromItsConfig(t *testing.T) {
	t.Parallel()

	found := false

	ast.Inspect(nodeFunc(t, "node.go", "Run"), func(n ast.Node) bool {
		literal, ok := n.(*ast.CompositeLit)
		if !ok || !namesSelector(literal.Type, "nodeclient", "LoopOptions") {
			return true
		}
		for _, element := range literal.Elts {
			field, ok := element.(*ast.KeyValueExpr)
			if !ok || !isIdent(field.Key, "ImagesNow") {
				continue
			}
			call, ok := field.Value.(*ast.CallExpr)
			found = ok && isIdent(call.Fun, "NodeImagesNow") && len(call.Args) == 2 && isIdent(call.Args[0], "cfg") &&
				namesSelector(call.Args[1], "n", "provider")
		}

		return true
	})

	if !found {
		t.Fatal("Node.Run's LoopOptions does not set ImagesNow to NodeImagesNow(cfg, n.provider)")
	}
}
