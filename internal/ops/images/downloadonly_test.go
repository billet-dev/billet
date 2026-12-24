package images

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/store/ceph"
)

// downloadable is a node that imports the image s serves, and has pulled nothing yet.
func downloadable(t *testing.T) *servedImage {
	t.Helper()

	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"),
		&fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true})

	return serveImage(t, run.fixture, func(string) {})
}

// A DOWNLOAD AHEAD IS THE NEXT PULL'S (#2558): it fetches the whole image and imports and
// installs nothing, and the pull after it asks the source for the manifest alone.
func TestADownloadOnlyPullLeavesTheNextPullNothingToDownload(t *testing.T) {
	served := downloadable(t)
	f := served.fixture

	if out, err := served.pull(t, "--download-only"); err != nil {
		t.Fatalf("the download: %v\n%s", err, out)
	}

	wanted := []string{f.manifest.Kernel.Name}
	for _, part := range f.manifest.RootfsMultipart.Parts {
		wanted = append(wanted, part.Name)
	}

	for _, name := range wanted {
		if !slices.Contains(served.asked(), name) {
			t.Errorf("the download asked for %q, want %s among them", served.asked(), name)
		}
	}

	if f.publisher.calls() != 0 {
		t.Errorf("a download imported %d generations", f.publisher.calls())
	}

	if _, err := os.Stat(f.kernelDir); !os.IsNotExist(err) {
		t.Errorf("a download installed a kernel: %v", err)
	}

	if left, err := filepath.Glob(filepath.Join(f.staging, "pull-*")); err != nil || len(left) != 0 {
		t.Errorf("the download left its own staging: %v, %v", left, err)
	}

	before := len(served.asked())
	if out, err := served.pull(t); err != nil {
		t.Fatalf("the pull after it: %v\n%s", err, out)
	}

	for _, name := range served.asked()[before:] {
		if slices.Contains(wanted, name) {
			t.Errorf("the pull downloaded %s again", name)
		}
	}

	if f.publisher.calls() == 0 {
		t.Error("the pull after the download imported nothing")
	}
}

// A DOWNLOAD THAT COULD KEEP NOTHING IS A FAILURE, never one that says it is ready.
func TestADownloadOnlyPullThatKeepsNothingFails(t *testing.T) {
	served := downloadable(t)

	if err := os.MkdirAll(served.fixture.staging, 0o700); err != nil {
		t.Fatal(err)
	}

	held, err := openPartStore(served.fixture.staging)
	if err != nil {
		t.Fatal(err)
	}
	defer held.release()

	out, err := served.pull(t, "--download-only")
	if err == nil || !strings.Contains(err.Error(), errPartsHeld.Error()) {
		t.Fatalf("the download answered %v, want it refused for the parts another holds\n%s", err, out)
	}

	if slices.Contains(served.asked(), served.fixture.manifest.Kernel.Name) {
		t.Error("it downloaded what it could not keep")
	}
}

// ONE PART MISSING FROM THE STORE is a download that was not kept.
func TestThePartsKeptAreEveryPartAsked(t *testing.T) {
	staging := t.TempDir()
	assets, bodies := someParts(2)

	parts, err := openPartStore(staging)
	if err != nil {
		t.Fatal(err)
	}
	defer parts.release()

	for i, a := range assets {
		if err := parts.holds(assets); err == nil || !strings.Contains(err.Error(), a.Name) {
			t.Errorf("with %d of %d parts kept the store answered %v, want %s missing", i, len(assets), err, a.Name)
		}

		if err := os.WriteFile(filepath.Join(parts.dir, a.SHA256), bodies[a.Name], 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := parts.holds(assets); err != nil {
		t.Errorf("with every part kept: %v", err)
	}
}

// IT IMPORTS NOTHING, so a flag about an import is refused by name before anything is read.
func TestADownloadOnlyPullRefusesTheFlagsOfAnImport(t *testing.T) {
	for _, args := range [][]string{{"--from", "x"}, {"--verify"}, {"--result-file", "x"}, {"--keep-staging"}} {
		err := cmdImagesPull(t.Context(), quietEnv(), append([]string{"--download-only", "--config", "absent"}, args...))
		if err == nil || !strings.Contains(err.Error(), "goes with none of "+args[0]) {
			t.Errorf("--download-only %v answered %v, want the flag named", args, err)
		}
	}
}

// A PART LOST AS IT WAS KEPT is said by the download itself, not found by the pull after it.
func TestADownloadOnlyPullSaysAPartWasNotKept(t *testing.T) {
	served := downloadable(t)
	f := served.fixture
	kernel := f.manifest.Kernel.Name

	served = serveImage(t, f, func(name string) {
		if name == kernel {
			if err := os.RemoveAll(filepath.Join(f.staging, partsDirName)); err != nil {
				t.Error(err)
			}
		}
	})

	out, err := served.pull(t, "--download-only")
	if err == nil || !strings.Contains(err.Error(), "not everything it downloaded was kept") {
		t.Fatalf("the download answered %v, want the part it did not keep\n%s", err, out)
	}
}

// ONLY A FIRECRACKER NODE'S PULL HAS AN IMPORT TO LEAVE OUT, so the others refuse the flag
// rather than pull a whole image under its name.
func TestADownloadOnlyPullIsAFirecrackerNodes(t *testing.T) {
	// NOWHERE TO FETCH FROM, or a pull this failed to refuse would be of the published image.
	pull := func(cfg string) error {
		return cmdImagesPull(t.Context(), quietEnv(), []string{"--download-only", "--config", cfg,
			"--source", "https://127.0.0.1:1", "--staging-dir", t.TempDir()})
	}

	if err := pull(newDockerPull(t, "google-chrome").fixture.cfgPath); err == nil ||
		!strings.Contains(err.Error(), "--download-only") {
		t.Errorf("a docker node answered %v, want the flag refused", err)
	}

	mac := filepath.Join(t.TempDir(), "billet.yaml")
	body := "node:\n  name: mac-1\n  server_addr: 127.0.0.1:7717\n  provider: tart\n  state_dir: " + t.TempDir() + "\n" +
		"tiers:\n  - label: a\n    provider: tart\n    guest_os: linux\n    vcpu: 2\n    memory: 8GiB\n" +
		"    image: ghcr.io/example/image:latest\n"
	if err := os.WriteFile(mac, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := pull(mac); err == nil ||
		!strings.Contains(err.Error(), "--download-only is for a firecracker node") {
		t.Errorf("a tart node answered %v, want the flag refused", err)
	}
}
