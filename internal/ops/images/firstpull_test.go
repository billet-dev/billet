package images

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/imageaccept"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// firstPull is a pull on a node that has not registered, of an image that leaves
// google-chrome out, on a node whose own list accepts accept.
func firstPull(t *testing.T, accept string) *completionPull {
	t.Helper()

	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, accept, completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	if err := imageaccept.Remove(filepath.Join(filepath.Dir(run.fixture.cfgPath), "node")); err != nil {
		t.Fatal(err)
	}

	return run
}

// wantKernelAlone fails unless err is the kernel-only answer and the kernel is installed.
func wantKernelAlone(t *testing.T, f *pullFixture, err error) {
	t.Helper()

	kernel := filepath.Join(f.kernelDir, kernelFileName(f.manifest))

	if cli.ExitStatus(err) != 2 || !strings.Contains(err.Error(), "installed the kernel "+kernel+", and imported no generation") {
		t.Fatalf("the pull answered %v, want the kernel installed and nothing imported (exit 2)", err)
	}

	if got, err := os.ReadFile(kernel); err != nil || !bytes.Equal(got, f.kernelBytes) {
		t.Fatalf("the kernel holds %d bytes (%v), want the image's own", len(got), err)
	}

	if got := f.publisher.calls(); got != 0 {
		t.Fatalf("ImportGeneration was reached %d times, want never", got)
	}
}

// A PULL THAT WILL IMPORT NOTHING STAGES THE KERNEL ALONE, for each reason it may have:
// the root filesystem is not there to stage, so a pull that wanted it fails naming it.
func TestAPullThatImportsNothingStagesTheKernelAlone(t *testing.T) {
	for name, stage := range map[string]func(t *testing.T) *pullFixture{
		"the acceptance is not recorded": func(t *testing.T) *pullFixture {
			t.Helper()

			return firstPull(t, "google-chrome").fixture
		},
		"the architectures cannot be told": func(t *testing.T) *pullFixture {
			t.Helper()

			f := firstPull(t, everyComponent()).fixture
			f.publisher.learnErr = errors.New("rbd: the cluster could not be reached")

			return f
		},
		"the store cannot be bound": func(t *testing.T) *pullFixture {
			t.Helper()

			f := newPullFixture(t)
			f.publisher.pinErr = errors.New("ceph: read the monitor map: timed out")
			usePullSeams(t, f.publisher, durablefile.Installer{}, currentRunner)

			if err := imageaccept.Remove(filepath.Join(filepath.Dir(f.cfgPath), "node")); err != nil {
				t.Fatal(err)
			}

			return f
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := stage(t)
			removeRootfs(t, f)

			var out strings.Builder

			env := processEnv()
			env.Stdout = &out

			wantKernelAlone(t, f, cmdImagesPull(t.Context(), env, []string{"--config", f.cfgPath, "--from", f.from,
				"--staging-dir", f.staging, "--kernel-dir", f.kernelDir, "--skip-signature-verification",
				"ubuntu-2404-x64"}))

			for _, want := range []string{"so it fetches the image's kernel alone",
				"this pull may run " + pullBudgetBase.String() + ","} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("the pull said %q, want %q", out.String(), want)
				}
			}
		})
	}
}

// AND ONE THAT MAY IMPORT STAGES THE WHOLE IMAGE, registered or not.
func TestAPullThatMayImportStagesTheWholeImage(t *testing.T) {
	for name, stage := range map[string]func(t *testing.T) *pullFixture{
		"registered": func(t *testing.T) *pullFixture {
			t.Helper()

			return newCompletionPull(t, "google-chrome",
				completionReportFor("installed=google-chrome 155.0.8059.84"), &fakeCompletionStore{}).fixture
		},
		"accepts everything": func(t *testing.T) *pullFixture {
			t.Helper()

			return firstPull(t, everyComponent()).fixture
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := stage(t)
			part := removeRootfs(t, f)

			if err := f.pull(t); err == nil || !strings.Contains(err.Error(), "the manifest names "+part) {
				t.Fatalf("a pull without its root filesystem answered %v, want it to have asked for %s", err, part)
			}
		})
	}
}

// AN IMAGE THAT LEAVES NOTHING OUT IS IMPORTED BEFORE THE NODE HAS REGISTERED: what the
// deployment accepts says nothing about it.
func TestAFirstPullOfAnImageThatLeavesNothingOutImportsIt(t *testing.T) {
	f := newPullFixture(t)
	usePullSeams(t, f.publisher, durablefile.Installer{}, currentRunner)

	if err := imageaccept.Remove(filepath.Join(filepath.Dir(f.cfgPath), "node")); err != nil {
		t.Fatal(err)
	}

	if err := f.pull(t); err != nil {
		t.Fatal(err)
	}

	if got := f.publisher.calls(); got != 1 {
		t.Errorf("ImportGeneration was reached %d times, want once", got)
	}
}

// AN ACCEPTANCE THAT CANNOT BE READ REFUSES BEFORE ANYTHING IS STAGED, never the kernel
// alone: it is not a node that has not registered.
func TestAnUnreadableAcceptanceRefusesBeforeAnythingIsStaged(t *testing.T) {
	run := firstPull(t, "google-chrome")
	part := removeRootfs(t, run.fixture)

	node := filepath.Join(filepath.Dir(run.fixture.cfgPath), "node")
	if err := os.WriteFile(imageaccept.Path(node), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	wantUnreadable(t, run.fixture, run.pull(t))

	served := serveImage(t, run.fixture, func(string) {})
	_, err := served.pull(t)
	wantUnreadable(t, run.fixture, err)

	if asked := served.asked(); slices.Contains(asked, run.fixture.manifest.Kernel.Name) || slices.Contains(asked, part) {
		t.Errorf("a refused pull asked for %q, want the manifest alone", asked)
	}
}

// wantUnreadable fails unless err is the refusal of a record that could not be read, and
// nothing was installed.
func wantUnreadable(t *testing.T, f *pullFixture, err error) {
	t.Helper()

	record := imageaccept.Path(filepath.Join(filepath.Dir(f.cfgPath), "node"))
	if err == nil || cli.ExitStatus(err) == 2 || !strings.Contains(err.Error(), record) {
		t.Fatalf("the pull answered %v, want it refused for the record it could not read", err)
	}

	if _, err := os.Stat(f.kernelDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused pull made the kernel directory: %v", err)
	}
}

// OVER THE NETWORK TOO, within the bound of a pull of no image, and the parts an earlier
// pull verified are kept for the pull that imports.
func TestAFirstPullDownloadsTheKernelAloneAndKeepsVerifiedParts(t *testing.T) {
	f := firstPull(t, "google-chrome").fixture
	served := serveImage(t, f, func(string) {})
	part := f.manifest.RootfsMultipart.Parts[0]

	if err := os.MkdirAll(f.staging, 0o700); err != nil {
		t.Fatal(err)
	}

	parts, err := openPartStore(f.staging)
	if err != nil {
		t.Fatal(err)
	}

	kept := filepath.Join(parts.dir, part.SHA256)
	writeAsset(t, kept, []byte("a root filesystem, for the purposes of this test"))

	// ANOTHER IMAGE'S GOES, or superseded images' gigabytes would gather.
	superseded := filepath.Join(parts.dir, strings.Repeat("e", 64))
	writeAsset(t, superseded, []byte("a superseded image's part"))
	parts.release()

	out, err := served.pull(t)
	wantKernelAlone(t, f, err)

	if asked := served.asked(); !slices.Contains(asked, f.manifest.Kernel.Name) || slices.Contains(asked, part.Name) {
		t.Errorf("the pull asked for %q, want the kernel and no part of the root filesystem", asked)
	}

	if strings.Contains(out, part.Name) {
		t.Errorf("the pull said %q, want the part neither downloaded nor taken from the ones kept", out)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("the part an earlier pull verified was not kept: %v", err)
	}

	if _, err := os.Stat(superseded); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a part of no image published now was kept: %v", err)
	}

	if want := "this pull may run " + pullBudgetBase.String() + ","; !strings.Contains(out, want) {
		t.Errorf("the pull said %q, want %q: it waits for no completion", out, want)
	}
}

// WHAT IS ACCEPTED IS ASKED AGAIN ONCE THE IMAGE IS HERE: a record that went during the
// download imports nothing, one that cannot be read by then refuses, and neither runs a
// completion.
func TestAnAcceptanceThatChangesDuringTheDownloadIsAskedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		during func(node string) error
		want   func(t *testing.T, f *pullFixture, err error)
	}{
		"gone": {during: imageaccept.Remove, want: wantKernelAlone},
		"unreadable": {during: func(node string) error {
			return os.WriteFile(imageaccept.Path(node), []byte("{"), 0o600)
		}, want: wantUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"),
				&fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true})
			f := run.fixture
			part := f.manifest.RootfsMultipart.Parts[0].Name

			served := serveImage(t, f, func(name string) {
				if name != part {
					return
				}

				if err := tc.during(filepath.Join(filepath.Dir(f.cfgPath), "node")); err != nil {
					t.Error(err)
				}
			})

			_, err := served.pull(t)
			tc.want(t, f, err)

			if len(run.backend.launched) != 0 {
				t.Errorf("a completion ran for a pull that imports nothing: %+v", run.backend.launched)
			}

			if asked := served.asked(); !slices.Contains(asked, part) {
				t.Errorf("the pull asked for %q, so its record never changed during its download", asked)
			}
		})
	}
}

// servedImage is a fixture's image served over the network, and what was asked of it.
type servedImage struct {
	fixture *pullFixture
	url     string

	mu    sync.Mutex
	names []string
}

func (s *servedImage) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.names)
}

// pull pulls the image as served, and returns what the pull said.
func (s *servedImage) pull(t *testing.T, extra ...string) (string, error) {
	t.Helper()

	var out strings.Builder

	env := processEnv()
	env.Stdout = &out

	err := cmdImagesPull(t.Context(), env, append(extra, "--config", s.fixture.cfgPath, "--source", s.url,
		"--staging-dir", s.fixture.staging, "--kernel-dir", s.fixture.kernelDir,
		"--skip-signature-verification", "ubuntu-2404-x64"))

	return out.String(), err
}

// serveImage serves f's directory, telling during each name before it is answered.
func serveImage(t *testing.T, f *pullFixture, during func(name string)) *servedImage {
	t.Helper()

	served := &servedImage{fixture: f}
	files := http.FileServer(http.Dir(f.from))

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")

		served.mu.Lock()
		served.names = append(served.names, name)
		served.mu.Unlock()

		during(name)

		// BY EITHER MACHINE'S NAME, whichever this test runs on.
		if strings.HasPrefix(name, "manifest") {
			r.URL.Path = "/manifest.json"
		}

		files.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	was := imageHTTP
	imageHTTP = srv.Client()
	t.Cleanup(func() { imageHTTP = was })

	served.url = srv.URL

	return served
}

// removeRootfs takes the root filesystem out of the fixture's directory, and names it.
func removeRootfs(t *testing.T, f *pullFixture) string {
	t.Helper()

	name := f.manifest.RootfsImage().Parts[0].Name
	if err := os.Remove(filepath.Join(f.from, name)); err != nil {
		t.Fatal(err)
	}

	return name
}
