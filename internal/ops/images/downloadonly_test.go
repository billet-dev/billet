package images

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/store/ceph"
)

// roomy gives the test a disk with room, whatever the machine it runs on has.
func roomy(t *testing.T) {
	t.Helper()

	restore := freeIn
	t.Cleanup(func() { freeIn = restore })

	freeIn = func(string) (int64, error) { return 1 << 50, nil }
}

// downloadable is a node that imports the image s serves, and has pulled nothing yet.
func downloadable(t *testing.T) *servedImage {
	t.Helper()
	roomy(t)

	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"),
		&fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true})

	return serveImage(t, run.fixture, func(string) {})
}

// wantNoStaging fails if a download left its own directory beside the parts it kept.
func wantNoStaging(t *testing.T, f *pullFixture) {
	t.Helper()

	if left, err := filepath.Glob(filepath.Join(f.staging, "pull-*")); err != nil || len(left) != 0 {
		t.Errorf("the download left its own staging: %v, %v", left, err)
	}
}

// A DOWNLOAD AHEAD IS THE NEXT PULL'S (#2558): it fetches the whole image and imports and
// installs nothing, and the pull after it asks the source for the manifest alone.
func TestADownloadOnlyPullLeavesTheNextPullNothingToDownload(t *testing.T) {
	served := downloadable(t)
	f := served.fixture

	out, err := served.pull(t, "--download-only")
	if err != nil {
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

	// ITS TIME IS THE DOWNLOAD'S, with nothing for a completion it does not run.
	if want := fmt.Sprintf("this pull may run %s,", pullBudget(f.manifest, 0).Round(time.Minute)); !strings.Contains(out, want) ||
		pullBudget(f.manifest, 0) == pullBudget(f.manifest, time.Hour) {
		t.Errorf("the download said %q, want %q", out, want)
	}

	if !strings.Contains(out, "nothing was imported") {
		t.Errorf("the download said %q, want that nothing was imported", out)
	}
	wantNoStaging(t, f)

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
	wantNoStaging(t, served.fixture)
}

// BEFORE A NODE HAS REGISTERED THE NEXT PULL TAKES THE KERNEL ALONE, so that is all this
// downloads, and it is a success: what the next pull needs is here.
func TestADownloadOnlyPullOfAFirstPullTakesTheKernelAlone(t *testing.T) {
	roomy(t)

	f := firstPull(t, "google-chrome").fixture
	served := serveImage(t, f, func(string) {})

	if out, err := served.pull(t, "--download-only"); err != nil {
		t.Fatalf("the download: %v\n%s", err, out)
	}

	if asked := served.asked(); !slices.Contains(asked, f.manifest.Kernel.Name) ||
		slices.Contains(asked, f.manifest.RootfsMultipart.Parts[0].Name) {
		t.Errorf("the download asked for %q, want the kernel and no root filesystem", asked)
	}
}

// THE HOST IS STILL SERVING, so a download ahead never takes the last of its disk: it is
// refused before a byte, and what is kept already counts for nothing.
func TestADownloadOnlyPullLeavesTheHostItsDisk(t *testing.T) {
	served := downloadable(t)
	f := served.fixture

	freeIn = func(string) (int64, error) { return 0, errors.New("no such disk") }

	if out, err := served.pull(t, "--download-only"); err == nil || !strings.Contains(err.Error(), "could not read how much") {
		t.Fatalf("a disk that could not say answered %v, want nothing downloaded\n%s", err, out)
	}
	if slices.Contains(served.asked(), f.manifest.Kernel.Name) {
		t.Error("it downloaded onto a disk that could not say what it has free")
	}

	var need int64
	for _, a := range f.manifest.Downloads() {
		need += a.Size
	}

	freeIn = func(string) (int64, error) { return downloadSpare + need - 1, nil }

	out, err := served.pull(t, "--download-only")
	if err == nil || !strings.Contains(err.Error(), "ahead must leave") {
		t.Fatalf("a download with too little room answered %v\n%s", err, out)
	}
	if slices.Contains(served.asked(), f.manifest.Kernel.Name) {
		t.Error("it downloaded before it refused")
	}
	wantNoStaging(t, f)

	freeIn = func(string) (int64, error) { return downloadSpare + need, nil }
	if out, err := served.pull(t, "--download-only"); err != nil {
		t.Fatalf("a download with just enough room: %v\n%s", err, out)
	}

	freeIn = func(string) (int64, error) { return 0, nil }
	if out, err := served.pull(t, "--download-only"); err != nil {
		t.Errorf("a download of what is kept already: %v\n%s", err, out)
	}
}

// THE ROOM IS ASKED AGAIN BEFORE EACH PART, since the host goes on filling its disk while one
// downloads.
func TestADownloadOnlyPullStopsWhenTheHostFillsItsDisk(t *testing.T) {
	served := downloadable(t)
	f := served.fixture

	asked := 0
	freeIn = func(string) (int64, error) {
		// THE WHOLE IMAGE'S ROOM, then the first part's, then a disk something else filled.
		asked++
		if asked <= 2 {
			return 1 << 50, nil
		}

		return downloadSpare, nil
	}

	out, err := served.pull(t, "--download-only")
	if err == nil || !strings.Contains(err.Error(), "ahead must leave") {
		t.Fatalf("a disk that filled answered %v\n%s", err, out)
	}

	got := 0
	for _, a := range f.manifest.Downloads() {
		if slices.Contains(served.asked(), a.Name) {
			got++
		}
	}
	if got != 1 {
		t.Errorf("%d parts were downloaded, want the one there was room for", got)
	}
	wantNoStaging(t, f)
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
	// A CALLER'S FILE IS NOT TOUCHED by a command that was refused.
	result := filepath.Join(t.TempDir(), "result")
	if err := os.WriteFile(result, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := os.Stat(result); err != nil {
			t.Errorf("a refused download removed the result file it was given: %v", err)
		}
	}()

	for _, args := range [][]string{{"--from", "x"}, {"--verify"}, {"--result-file", result}, {"--keep-staging"},
		{"--allow-stale"}, {"--completion-wait", "1h"}} {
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
	wantNoStaging(t, f)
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
