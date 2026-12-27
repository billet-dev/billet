package images

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
)

func TestIncompatibleGuestHasTheDocumentedRefreshExitStatus(t *testing.T) {
	err := incompatibleGuest("ubuntu-2404-x64@g20260815033431", "contract mismatch")
	if got := cli.ExitStatus(err); got != 2 {
		t.Fatalf("exit status = %d, want 2", got)
	}
	if !strings.Contains(err.Error(), "contract mismatch") {
		t.Errorf("the incompatibility reason was lost: %v", err)
	}
}

func TestImportedButUnverifiedGuestStillNeedsACompatibilityBoot(t *testing.T) {
	needsBoot, err := guestNeedsCompatibilityBoot(
		"ubuntu-2404-x64@g20260815033431",
		firecracker.GuestContract,
		true,
		false,
		false,
	)
	if err != nil {
		t.Fatalf("compatibility decision: %v", err)
	}
	if !needsBoot {
		t.Fatal("a manifest contract was accepted without a successful guest boot")
	}
}

func TestVerifiedGuestWithMatchingRecordedContractNeedsNoBoot(t *testing.T) {
	needsBoot, err := guestNeedsCompatibilityBoot(
		"ubuntu-2404-x64@g20260815033431",
		firecracker.GuestContract,
		true,
		true,
		false,
	)
	if err != nil {
		t.Fatalf("compatibility decision: %v", err)
	}
	if needsBoot {
		t.Fatal("a verified guest with the matching contract was scheduled for another boot")
	}
}

func TestExactPinMismatchCannotBeRepairedByPromotingAnotherGeneration(t *testing.T) {
	_, err := guestNeedsCompatibilityBoot(
		"ubuntu-2404-x64@g20260815033431",
		"older-contract",
		true,
		true,
		false,
	)
	if err == nil {
		t.Fatal("an exact incompatible pin was treated as refreshable through promotion")
	}
	if got := cli.ExitStatus(err); got == 2 {
		t.Fatalf("exact-pin mismatch exit status = %d, which asks the role to pull without changing the pin", got)
	}
	if !strings.Contains(err.Error(), "update the exact generation pin") {
		t.Errorf("exact-pin mismatch did not explain the required operator action: %v", err)
	}
}

func TestFailedLegacyExactPinCompatibilityBootRequiresAPinChange(t *testing.T) {
	err := compatibilityBootFailure("ubuntu-2404-x64@g20260815033431", false,
		imageFailed(os.ErrDeadlineExceeded))

	if got := cli.ExitStatus(err); got == 2 {
		t.Fatalf("exact-pin boot failure exit status = %d, which asks the role to pull an unused replacement", got)
	}
	if !strings.Contains(err.Error(), "update the exact generation pin") {
		t.Errorf("exact-pin boot failure did not explain the required config change: %v", err)
	}
}

func TestFailedFloatingCompatibilityBootRequestsAReplacement(t *testing.T) {
	err := compatibilityBootFailure("ubuntu-2404-x64@g20260815033431", true,
		imageFailed(os.ErrDeadlineExceeded))

	if got := cli.ExitStatus(err); got != 2 {
		t.Fatalf("floating boot failure exit status = %d, want replacement status 2", got)
	}
}

func TestImagePullResultIsInstalledOnlyAsAProtectedCompleteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prepared-image")
	if err := os.WriteFile(path, []byte("stale\n"), 0o644); err != nil {
		t.Fatalf("stage stale result: %v", err)
	}

	want := "ubuntu-2404-x64@g20260815033431"
	if err := writeImageResult(path, want); err != nil {
		t.Fatalf("write result: %v", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}
	if string(body) != want+"\n" {
		t.Errorf("result = %q", body)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat result: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("result mode = %o, want 600", got)
	}
}

func TestVerifiedImageResultFailureDoesNotWithdrawFleetPublication(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("file\n"), 0o600); err != nil {
		t.Fatalf("create blocking file: %v", err)
	}

	err := writeImageResult(filepath.Join(parent, "prepared-image"),
		"ubuntu-2404-x64@g20260815033431")
	if err == nil {
		t.Fatal("writing a result below a regular file succeeded")
	}
}

func TestEveryDistinctConfiguredFirecrackerImageIsChecked(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Node: &config.NodeConfig{
			Name:     "epyc-1",
			Provider: config.ProviderFirecracker,
			Site:     "home",
		},
		Tiers: []config.Tier{
			{Provider: config.ProviderFirecracker, Image: "ubuntu-2404-x64@verified"},
			{Providers: []config.ProviderKind{config.ProviderFirecracker, config.ProviderEC2},
				Launch: map[config.ProviderKind]config.TierLaunch{
					config.ProviderFirecracker: {Image: "ubuntu-2404-arm64@verified"},
					config.ProviderEC2:         {Image: "ami-123"},
				}},
			{Provider: config.ProviderFirecracker, Image: "ubuntu-2404-x64@verified"},
			{Provider: config.ProviderDocker, Image: "golang:1.25"},
		}}

	want := []string{"ubuntu-2404-x64@verified", "ubuntu-2404-arm64@verified"}
	got, err := FirecrackerTierImages(cfg)
	if err != nil {
		t.Fatalf("select configured firecracker images: %v", err)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("configured firecracker images = %v, want %v", got, want)
	}
}

func TestCompatibilityChecksOnlyImagesThisNodeCanRun(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Node: &config.NodeConfig{
			Name:     "epyc-1",
			Provider: config.ProviderFirecracker,
			Site:     "home",
		},
		Tiers: []config.Tier{
			{Provider: config.ProviderFirecracker, Image: "shared@verified"},
			{Provider: config.ProviderFirecracker, Image: "this-node@verified", Node: "epyc-1"},
			{Provider: config.ProviderFirecracker, Image: "other-node@verified", Node: "epyc-2"},
			{Provider: config.ProviderFirecracker, Image: "this-site@verified", Site: "home"},
			{Provider: config.ProviderFirecracker, Image: "other-site@verified", Site: "cloud"},
		},
	}

	want := []string{"shared@verified", "this-node@verified", "this-site@verified"}
	got, err := FirecrackerTierImages(cfg)
	if err != nil {
		t.Fatalf("select eligible firecracker images: %v", err)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("eligible firecracker images = %v, want %v", got, want)
	}
}

func TestCompatibilityChecksNoImagesForANonFirecrackerNode(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Node: &config.NodeConfig{
			Name:     "cloud-1",
			Provider: config.ProviderEC2,
			Site:     "cloud",
		},
		Tiers: []config.Tier{
			{Provider: config.ProviderFirecracker, Image: "other-host@verified", Site: "home"},
			{Providers: []config.ProviderKind{config.ProviderFirecracker, config.ProviderEC2},
				Launch: map[config.ProviderKind]config.TierLaunch{
					config.ProviderFirecracker: {Image: "fallback@verified"},
					config.ProviderEC2:         {Image: "ami-123"},
				}},
		},
	}

	got, err := FirecrackerTierImages(cfg)
	if err != nil {
		t.Fatalf("select non-firecracker node images: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("non-firecracker node images = %v, want none", got)
	}
}

func TestImageResultCanRecordEveryConfiguredRefresh(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "refreshes")
	want := []string{"ubuntu-2404-x64", "ubuntu-2404-arm64"}
	if err := writeImageResults(path, want); err != nil {
		t.Fatalf("write refresh result: %v", err)
	}

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read refresh result: %v", err)
	}
	if string(body) != strings.Join(want, "\n")+"\n" {
		t.Fatalf("refresh result = %q, want one image per line", body)
	}
}

// fakeCompatibleStore answers checkImageCompatible for one exact, verified
// generation speaking this binary's contract, resolving it with resolveErr.
type fakeCompatibleStore struct {
	generation string
	resolveErr error
	resolved   []string
	// store is the store this client binds a check to (#2397), and bound the store each contract read ran bound to.
	store string
	bound []string
	// unverified leaves the generation without its mark.
	unverified bool
	// floats answers the generation as the newest `@verified` could resolve to.
	floats bool
}

// noBootAsked is the boot of a check that needs none.
func noBootAsked(t *testing.T) guestBoot {
	t.Helper()

	return func(_ context.Context, exact string, _ unpromotedProbe) error {
		t.Errorf("%s was booted", exact)

		return nil
	}
}

// WITH --no-boot NOTHING IS BOOTED OR PROMOTED (#2558): an image only a boot can judge is
// could-not-tell, never compatible and never a replacement asked.
func TestACompatibilityCheckToldNotToBootDoesNot(t *testing.T) {
	const generation = "g20260815033431"

	restore := openCompatibleStore
	t.Cleanup(func() { openCompatibleStore = restore })

	for name, unverified := range map[string]bool{"needs a boot": true, "needs none": false} {
		t.Run(name, func(t *testing.T) {
			openCompatibleStore = func(*config.Config) (compatibleStore, error) {
				return &fakeCompatibleStore{generation: generation, store: "ceph:a/billet-cache", unverified: unverified}, nil
			}

			err := cmdImagesCompatible(t.Context(), quietEnv(), []string{"--no-boot",
				"--config", newPullFixture(t).cfgPath, "ubuntu-2404-x64@" + generation})
			if unverified && (!errors.Is(err, errNoBoot) || cli.ExitStatus(err) == 2) {
				t.Errorf("an image that needs a boot answered %v (exit %d), want could-not-tell", err, cli.ExitStatus(err))
			}
			if !unverified && err != nil {
				t.Errorf("an image that needs no boot answered %v", err)
			}
		})
	}
}

// compatiblePin marks a context a fakeCompatibleStore bound, by that client.
type compatiblePin struct{ client *fakeCompatibleStore }

func (f *fakeCompatibleStore) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if expected != "" && expected != f.store {
		return ctx, "", errors.New("the store is " + f.store + ", not " + expected)
	}

	return context.WithValue(ctx, compatiblePin{f}, f.store), f.store, nil
}

func (f *fakeCompatibleStore) NewestVerifiedForContract(context.Context, string, string) (ceph.Generation, bool, error) {
	return ceph.Generation{}, false, nil
}

func (f *fakeCompatibleStore) NewestForContract(context.Context, string, string) (ceph.Generation, bool, error) {
	if !f.floats {
		return ceph.Generation{}, false, nil
	}

	gen, _ := ceph.ParseGeneration(f.generation)

	return gen, true, nil
}

func (f *fakeCompatibleStore) NewestVerified(context.Context, string) (ceph.Generation, bool, error) {
	return ceph.Generation{}, false, nil
}

func (f *fakeCompatibleStore) Generations(context.Context, string) ([]ceph.Generation, error) {
	gen, _ := ceph.ParseGeneration(f.generation)

	return []ceph.Generation{gen}, nil
}

func (f *fakeCompatibleStore) VerifiedGenerations(context.Context, string) (map[string]bool, error) {
	return map[string]bool{f.generation: !f.unverified}, nil
}

func (f *fakeCompatibleStore) GuestContract(ctx context.Context, _, _ string) (string, bool, error) {
	bound := ""
	if store, ok := ctx.Value(compatiblePin{f}).(string); ok {
		bound = store
	}

	f.bound = append(f.bound, bound)

	return firecracker.GuestContract, true, nil
}

func (f *fakeCompatibleStore) ResolveGeneration(_ context.Context, image, _ string) (string, error) {
	f.resolved = append(f.resolved, image)

	return image, f.resolveErr
}

// AN EXACT PIN OF ANOTHER MACHINE'S GENERATION IS NOT COMPATIBLE, though it exists,
// is verified and speaks this binary's contract: every launch of the tier would
// refuse it after the upgrade committed. A record that could not be read is said
// as could-not-tell, with no advice to move the pin; and this host's own is
// compatible with no download.
func TestImagesCompatibleRefusesAnExactPinOfAnotherMachine(t *testing.T) {
	const generation = "g20260815033431"

	exact := "ubuntu-2404-x64@" + generation

	for _, tc := range []struct {
		name       string
		resolveErr error
		want       []string
		refused    bool
	}{
		{
			name:       "another machine's",
			resolveErr: fmt.Errorf("%w: built for aarch64", ceph.ErrOtherMachine),
			want:       []string{"cannot be launched on this host", "update the exact pin"},
			refused:    true,
		},
		{
			name:       "a record that could not be read",
			resolveErr: errors.New("rbd timed out"),
			want:       []string{"could not tell whether this host can launch"},
			refused:    true,
		},
		{name: "this host's"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeCompatibleStore{generation: generation, resolveErr: tc.resolveErr}

			var out strings.Builder
			err := checkImageCompatible(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, store,
				exact, noBootAsked(t))

			if len(store.resolved) != 1 || store.resolved[0] != exact {
				t.Fatalf("the command resolved %v, want the exact pin %s once", store.resolved, exact)
			}

			if !tc.refused {
				if err != nil || !strings.Contains(out.String(), "no image download is needed") {
					t.Fatalf("checkImageCompatible = %v (%s), want this host's pin compatible", err, out.String())
				}

				return
			}

			if err == nil {
				t.Fatal("the pin was reported compatible")
			}

			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q: %v", want, err)
				}
			}

			if tc.resolveErr != nil && !errors.Is(tc.resolveErr, ceph.ErrOtherMachine) &&
				strings.Contains(err.Error(), "update the exact pin") {
				t.Errorf("a record that could not be read was answered with advice to move the pin: %v", err)
			}
		})
	}
}

// EVERY IMAGE OF ONE COMPATIBILITY CHECK IS ASKED OF ONE CLUSTER (#2397): the store is opened and bound once, so a
// configuration that moves between two images leaves the second asked of the first's.
func TestEveryImageOfACompatibilityCheckIsAskedOfOneCluster(t *testing.T) {
	const generation = "g20260815033431"

	a := &fakeCompatibleStore{generation: generation, store: "ceph:a/billet-cache"}
	b := &fakeCompatibleStore{generation: generation, store: "ceph:b/billet-cache"}
	opened := 0

	restore := openCompatibleStore
	t.Cleanup(func() { openCompatibleStore = restore })
	openCompatibleStore = func(*config.Config) (compatibleStore, error) {
		opened++
		if opened > 1 {
			return b, nil
		}

		return a, nil
	}

	var out strings.Builder

	refresh, err := checkImagesCompatible(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, &config.Config{},
		[]string{"one@" + generation, "two@" + generation}, noBootAsked(t))
	if err != nil || len(refresh) != 0 {
		t.Fatalf("checkImagesCompatible = %v, %v; want both images compatible", refresh, err)
	}

	if !slices.Equal(a.bound, []string{a.store, a.store}) || len(b.bound) != 0 {
		t.Errorf("the images were asked of A bound to %v and of B %v, want both of A, bound", a.bound, b.bound)
	}
}

// A STORE A VERIFICATION COULD NOT BE HELD TO ASKS FOR NO REPLACEMENT (#2397), measured to be another or unreadable, or
// a leftover probe's root in another: a host upgrade reads exit 2 as leave to pull, and none of these says anything of the
// guest.
func TestAStoreNotHeldNeverAsksForAReplacement(t *testing.T) {
	bound, err := pinStore(t.Context(), bindingStore{"ceph:a/billet-cache"})
	if err != nil {
		t.Fatal(err)
	}

	_, elsewhere := pinTo(bound, bindingStore{"ceph:b/billet-cache"})
	_, unread := pinStore(t.Context(), unreadableStore{})

	for name, cause := range map[string]error{"elsewhere": elsewhere, "unreadable": unread,
		"a leftover probe elsewhere":   fmt.Errorf("destroy the probe: %w", probeElsewhere{}),
		"a leftover probe not cleared": errors.New("release the claims: no space left"),
		"a launch refused its store":   imageFailed(probeElsewhere{})} {
		if cause == nil {
			t.Errorf("%s: the store was held to", name)

			continue
		}

		err := compatibilityBootFailure("ubuntu-2404-x64@g20260815033431", true,
			fmt.Errorf("billet images verify: %w", cause))
		if got := cli.ExitStatus(err); got == 2 || !errors.Is(err, cause) {
			t.Errorf("%s: the refusal exits %d (%v), want could-not-tell, never a replacement asked", name, got, err)
		}
	}
}

// unreadableStore is a store whose cluster cannot be read.
type unreadableStore struct{}

func (unreadableStore) PinStore(ctx context.Context, _ string) (context.Context, string, error) {
	return ctx, "", errors.New("ceph: read the monitor map: timed out")
}

// probeElsewhere is a disk's refusal of a root another store holds, as the Ceph client says it.
type probeElsewhere struct{}

func (probeElsewhere) Error() string {
	return "ceph: this node's store is not the one the operation expects"
}
func (probeElsewhere) StoreElsewhere() bool { return true }

// A COMMAND ANOTHER RUNS IS REFUSED BEFORE ITS BACKEND WHERE THE CONFIGURATION MOVED (#2397): a refresh's pull and
// reap, and a pull's verification, open no store and dispatch to no other backend once the file names another
// provider or image pool, or cannot be read; the file it began with is taken.
func TestANestedImageCommandIsRefusedWhereTheConfigurationMoved(t *testing.T) {
	path := firecrackerRefreshConfig(t, "")

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	held, _, err := loadHeldConfig(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := loadHeldConfig(held, path); err != nil {
		t.Fatalf("a nested command of the same configuration was refused: %v", err)
	}

	opened := 0
	publisher, reaper := openGenerationPublisher, openReapStore
	t.Cleanup(func() { openGenerationPublisher, openReapStore = publisher, reaper })
	openGenerationPublisher = func(*config.Config) (generationPublisher, error) {
		opened++

		return nil, errors.New("opened")
	}
	openReapStore = func(*config.Config) (reapStore, error) {
		opened++

		return nil, errors.New("opened")
	}

	cephBlock := "  ceph:\n    image_pool: billet-images\n    cache_pool: billet-cache\n"
	firecrackerBlock := "  firecracker:\n    kernel_image: /var/lib/billet/kernels/vmlinux\n    bridge: billet0\n"
	docker := strings.NewReplacer("provider: firecracker", "provider: docker", cephBlock, "", firecrackerBlock, "",
		"image: ubuntu-2404-x64@verified", "image: ubuntu:24.04").
		Replace(string(body))

	for name, moved := range map[string]string{
		"another node name":  strings.Replace(string(body), "name: epyc-1", "name: epyc-2", 1),
		"another image pool": strings.Replace(string(body), "image_pool: billet-images", "image_pool: others", 1),
		"another provider":   docker,
		"unreadable":         "node: [",
	} {
		if moved == string(body) {
			t.Fatalf("%s: the configuration did not change", name)
		}

		if err := os.WriteFile(path, []byte(moved), 0o600); err != nil {
			t.Fatal(err)
		}

		if name == "unreadable" {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}

			if _, _, err := loadHeldConfig(held, path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a file that is gone answered %v, want its read's own error kept", err)
			}
		} else {
			if _, err := config.Load(path); err != nil {
				t.Fatalf("%s: the configuration does not load, so it proves nothing: %v", name, err)
			}
		}

		for command, run := range map[string]func() error{
			"pull": func() error {
				return cmdImagesPull(held, processEnv(), []string{"--config", path, "ubuntu-2404-x64"})
			},
			"verify": func() error {
				return cmdImagesVerify(held, processEnv(), []string{"--config", path, "ubuntu-2404-x64@g20260815033431"})
			},
			"reap": func() error {
				return cmdImagesReap(held, processEnv(), []string{"--config", path, "ubuntu-2404-x64"})
			},
		} {
			if err := run(); !errors.Is(err, errStoreNotHeld) {
				t.Errorf("%s: a nested %s answered %v, want it refused as not held", name, command, err)
			}
		}
	}

	if opened != 0 {
		t.Errorf("the refused commands opened a store %d times, want none", opened)
	}
}

// A REFRESH WHOSE CONFIGURATION CHANGES DURING ITS PULL REAPS NOTHING (#2397), driven through the refresh itself: the
// reap would keep only what the new file pins, so a generation a tier was pinned to when the refresh began could go.
func TestARefreshWhoseConfigurationChangedReapsNothing(t *testing.T) {
	reap, reaper := refreshReap, openReapStore
	run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)
	refreshReap = reap

	t.Cleanup(func() { openReapStore = reaper })

	opened := 0
	openReapStore = func(*config.Config) (reapStore, error) {
		opened++

		return nil, errors.New("opened")
	}

	path := firecrackerRefreshConfig(t, "")

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	refreshPull = func(_ context.Context, _ cli.Env, _, image string) error {
		run.pulled = append(run.pulled, image)

		return os.WriteFile(path, []byte(strings.Replace(string(body), "vcpu: 2", "vcpu: 4", 1)), 0o600)
	}

	err = cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", path})
	if !errors.Is(err, errStoreNotHeld) || len(run.pulled) != 1 || opened != 0 {
		t.Errorf("the refresh answered %v having pulled %v and opened the reap's store %d times; want its reap "+
			"refused, nothing opened", err, run.pulled, opened)
	}
}

// THE NODE A NESTED COMMAND ACTS AS IS THE ONE THE OPERATION BEGAN AS (#2397), though its file is the same: a file
// naming none takes the host's name, by which a completion removes roots; and the same bytes refused on a later
// load are could-not-tell.
func TestANestedImageCommandActsAsTheSameNode(t *testing.T) {
	path := firecrackerRefreshConfig(t, "")

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	digest := sha256.Sum256(body)

	other := context.WithValue(t.Context(), heldConfigKey{}, heldConfig{digest: digest, node: "epyc-2"})
	if _, _, err := loadHeldConfig(other, path); !errors.Is(err, errStoreNotHeld) {
		t.Errorf("a nested command as another node answered %v, want it refused as not held", err)
	}

	same := context.WithValue(t.Context(), heldConfigKey{}, heldConfig{digest: digest, node: "epyc-1"})
	if _, _, err := loadHeldConfig(same, path); err != nil {
		t.Errorf("a nested command as the same node was refused: %v", err)
	}

	invalid := []byte("node: [")
	if err := os.WriteFile(path, invalid, 0o600); err != nil {
		t.Fatal(err)
	}

	refused := context.WithValue(t.Context(), heldConfigKey{}, heldConfig{digest: sha256.Sum256(invalid)})
	if _, _, err := loadHeldConfig(refused, path); !errors.Is(err, errStoreNotHeld) {
		t.Errorf("the same bytes refused on a later load answered %v, want could-not-tell", err)
	}
}

// A VERIFICATION THAT LOST ITS PROBE LOCK BEFORE ITS LAUNCH BOOTED NOTHING (#2397), and says so, so a compatibility
// check asks for no replacement.
func TestAProbeWhoseLockIsLostBootsNothing(t *testing.T) {
	listen := listenGuestReport
	t.Cleanup(func() { listenGuestReport = listen })
	listenGuestReport = func(context.Context, string, int, string, chan<- string,
	) (*http.Server, string, <-chan error, error) {
		return &http.Server{ReadHeaderTimeout: time.Second}, "127.0.0.1:7719", nil, nil
	}

	backend := &completionBackend{t: t}

	err := verifyGuestImage(t.Context(), processEnv(), backend, "billet0", 0, "ubuntu-2404-x64@g20260815033431",
		"lease", 1<<30, time.Second, func() error { return errProbeLockContended }, nil)
	if err == nil || errors.Is(err, errImageFailed) || len(backend.launched) != 0 {
		t.Fatalf("a probe whose lock is lost answered %v and launched %d, want nothing booted", err,
			len(backend.launched))
	}

	if got := cli.ExitStatus(compatibilityBootFailure("ubuntu-2404-x64@g20260815033431", true, err)); got == 2 {
		t.Error("a lost lock asked for a replacement image")
	}
}

// A GUEST THAT PASSED WHOSE PROBE COULD NOT BE CLEANED UP, AND A LISTENER THAT COULD NOT START, SAY NOTHING OF THE
// IMAGE (#2397), while a guest that never reported does: only the last asks for a replacement.
func TestOnlyTheImagesOwnFailureAsksForAReplacement(t *testing.T) {
	const image = "ubuntu-2404-x64@g20260815033431"

	listen := listenGuestReport
	t.Cleanup(func() { listenGuestReport = listen })

	run := func(backend *completionBackend, listenErr error, check func(string, string) error,
		hold, kept func() error, verdict, cleanup string,
	) error {
		t.Helper()

		listenGuestReport = func(_ context.Context, _ string, _ int, _ string, report chan<- string,
		) (*http.Server, string, <-chan error, error) {
			backend.reports = report

			return &http.Server{ReadHeaderTimeout: time.Second}, "127.0.0.1:7719", nil, listenErr
		}

		probe := verificationProbe(processEnv(), image, "lease", 1<<30, 50*time.Millisecond)
		probe.check, probe.kept = check, kept
		result := runGuestProbe(t.Context(), processEnv(), backend, "billet0", 0, probe, hold)

		// EACH FAILS FOR ITS OWN REASON, or the classification below judges another.
		for _, part := range []struct {
			got  error
			want string
		}{{result.verdict, verdict}, {result.cleanup, cleanup}} {
			if (part.got == nil) != (part.want == "") ||
				(part.got != nil && !strings.Contains(part.got.Error(), part.want)) {
				t.Fatalf("the probe answered %v, cleaned up %v; want %q and %q", result.verdict, result.cleanup,
					verdict, cleanup)
			}
		}

		return compatibilityBootFailure(image, true, errors.Join(result.verdict, result.cleanup))
	}

	passes := func(string, string) error { return nil }
	stopped := func(report string) *completionBackend {
		return &completionBackend{t: t, report: report, destroyTeardown: provider.TeardownStopped}
	}

	asked := 0
	lostAfter := func() error {
		asked++
		if asked == 1 {
			return nil
		}

		return errProbeLockContended
	}

	// THE LOCK MOVED UNDER THE RUN, though hold took its name again since: another verification's cleanup may have
	// ended this run's guest, but never written its report.
	stillHeld := func() error { return nil }
	moved := func() error { return errors.New("now names a different file") }

	// MOVED ONCE LAUNCHED, AND TAKEN AGAIN BY THE CLEANUP'S HOLD, as lock.hold does: asked after it, the lock looks kept.
	retaking := func(backend *completionBackend) (*completionBackend, func() error, func() error) {
		lost := false
		backend.onLaunch = func() { lost = true }

		return backend, func() error {
				lost = false

				return nil
			}, func() error {
				if lost {
					return moved()
				}

				return nil
			}
	}

	silent, silentHold, silentKept := retaking(stopped(""))
	killed, killedHold, killedKept := retaking(stopped(""))
	killed.launchErr = errors.New("the jailer was killed")

	unlaunched := stopped("")
	unlaunched.launchErr = errors.New("the jailer was killed")

	for name, c := range map[string]struct {
		err         error
		replacement bool
	}{
		"silent, its lock moved": {run(silent, nil, passes, silentHold, silentKept, "now names a different file", ""),
			false},
		"not launched, its lock moved": {run(killed, nil, passes, killedHold, killedKept, "now names a different file", ""),
			false},
		"not launched": {run(unlaunched, nil, passes, nil, stillHeld, "the jailer was killed", ""), true},
		"passed, its lock lost before its cleanup": {run(stopped("ok"), nil, passes, lostAfter, nil, "",
			errProbeLockContended.Error()), false},
		"its listener could not start": {run(stopped("ok"), errors.New("address in use"), passes, nil, nil,
			"address in use", ""), false},
		"never reported": {run(stopped(""), nil, passes, nil, stillHeld, "never reported back", ""), true},
		"reported broken": {run(stopped("ok"), nil,
			func(string, string) error { return errors.New("docker is not running") }, nil, moved,
			"docker is not running", ""), true},
	} {
		if got := cli.ExitStatus(c.err) == 2; got != c.replacement {
			t.Errorf("%s: answered %v, asking for a replacement %t, want %t", name, c.err, got, c.replacement)
		}
	}
}

// SILENCE IS SAID OF A GUEST ONLY WHERE NOTHING ELSE EXPLAINS IT (#2397): a wait already over beside a listener that
// died, a cancelled command or a report is theirs, however the select picks among what is ready.
func TestAWaitOverBlamesTheGuestLast(t *testing.T) {
	probe := verificationProbe(processEnv(), "image@g1", "lease", 1<<30, 0)
	probe.check = func(string, string) error { return nil }

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	for range 200 {
		died := make(chan error, 1)
		died <- errors.New("accept failed")

		if err := awaitProbeReport(t.Context(), nil, died, probe, ""); err == nil || errors.Is(err, errImageFailed) {
			t.Fatalf("a listener that died answered %v, want could-not-tell", err)
		}

		if err := awaitProbeReport(cancelled, nil, nil, probe, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled wait answered %v, want its cancellation", err)
		}

		report := make(chan string, 1)
		report <- "ok"

		if err := awaitProbeReport(t.Context(), report, nil, probe, ""); err != nil {
			t.Fatalf("a report in hand answered %v, want its pass", err)
		}

		// AND JUDGED, never passed for having come.
		broken := errors.New("docker is not running")
		judging := probe
		judging.check = func(body, secret string) error {
			if body != "broken" || secret != "the secret" {
				t.Errorf("the report was judged as %q under %q", body, secret)
			}

			return broken
		}

		report <- "broken"

		if err := awaitProbeReport(t.Context(), report, nil, judging, "the secret"); !errors.Is(err, broken) ||
			!errors.Is(err, errImageFailed) {
			t.Fatalf("a failing report in hand answered %v, want the image's failure", err)
		}
	}

	if err := awaitProbeReport(t.Context(), nil, nil, probe, ""); !errors.Is(err, errImageFailed) {
		t.Fatalf("a silent guest answered %v, want the image's failure", err)
	}
}
