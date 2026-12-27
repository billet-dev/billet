package images

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/imagesource"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/store/ceph"
)

func TestACompletionInstallsOnlyWhatTheDeploymentAccepts(t *testing.T) {
	m := &imagesource.Manifest{Components: []imagesource.Component{
		{Name: "google-chrome", Space: 1}, {Name: "android-sdk", Space: 2},
		{Name: "some-future-thing", Space: 3}, {Name: "codeql", Space: 4},
	}}

	plan := planCompletion(m, []config.ImageComponent{
		config.ComponentCodeQL, config.ComponentGoogleChrome, config.ComponentFirefox,
	})

	if want := []string{"android-sdk", "codeql", "google-chrome", "some-future-thing"}; !slices.Equal(plan.LeftOut, want) {
		t.Errorf("LeftOut = %v, want %v", plan.LeftOut, want)
	}
	if want := []string{"google-chrome", "codeql"}; !slices.Equal(plan.names(), want) {
		t.Errorf("Install = %v, want %v, in the manifest's order", plan.names(), want)
	}
}

const reportSecret = "s3cr3t"

// testChromeDigest is a digest of Chrome's directory as a guest reports one.
const testChromeDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func completionReport(lines ...string) string {
	return strings.Join(append([]string{"jit=" + reportSecret, "prepared=0", "unmounted=0", "fsck=0"},
		lines...), "\n")
}

func TestACompletionReportIsAcceptedOnlyWhenEveryComponentInstalledCleanly(t *testing.T) {
	plan := completionPlan{
		LeftOut: []string{"codeql", "google-chrome"},
		Install: []imagesource.Component{{Name: "google-chrome"}, {Name: "codeql"}},
	}

	got, err := checkCompletionReport(completionReport(
		"installed=google-chrome 155.0.8059.84", "installed=codeql 2.26.4"), reportSecret, plan)
	if err != nil {
		t.Fatalf("a clean report was refused: %v", err)
	}
	if got.Installed["google-chrome"] != "155.0.8059.84" || got.Installed["codeql"] != "2.26.4" ||
		len(got.Installed) != 2 || got.Chrome != "" {
		t.Fatalf("installed = %+v", got)
	}

	// THE GUEST'S DIGEST OF CHROME, kept once Chrome installed, and only then (#1109).
	got, err = checkCompletionReport(completionReport("installed=google-chrome 1", "installed=codeql 1",
		"chrome="+testChromeDigest), reportSecret, plan)
	if err != nil || got.Chrome != testChromeDigest {
		t.Fatalf("a report with Chrome's digest answered %+v, %v, want the digest kept", got, err)
	}

	got, err = checkCompletionReport(completionReport("installed=codeql 1", "chrome="+testChromeDigest),
		reportSecret, completionPlan{LeftOut: plan.LeftOut, Install: []imagesource.Component{{Name: "codeql"}}})
	if err != nil || got.Chrome != "" || got.Installed["codeql"] != "1" {
		t.Fatalf("a report that installed no Chrome answered %+v, %v, want its digest dropped", got, err)
	}

	// A REFUSED DIGEST, kept once Chrome installed, and only then (#2168).
	got, err = checkCompletionReport(completionReport("installed=google-chrome 1", "installed=codeql 1",
		"chrome_refused=1"), reportSecret, plan)
	if err != nil || !got.ChromeRefused || got.Chrome != "" {
		t.Fatalf("a report of a refused digest answered %+v, %v, want the refusal kept", got, err)
	}

	got, err = checkCompletionReport(completionReport("installed=codeql 1", "chrome_refused=1"),
		reportSecret, completionPlan{LeftOut: plan.LeftOut, Install: []imagesource.Component{{Name: "codeql"}}})
	if err != nil || got.ChromeRefused {
		t.Fatalf("a report that installed no Chrome answered %+v, %v, want its refusal dropped", got, err)
	}

	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"another run's secret": {strings.Replace(completionReport("installed=google-chrome 1",
			"installed=codeql 1"), "jit="+reportSecret, "jit=other", 1), "did not carry this run's secret"},
		"not prepared": {strings.Replace(completionReport("installed=google-chrome 1",
			"installed=codeql 1"), "prepared=0", "prepared=1", 1), "could not be mounted and prepared"},
		"not unmounted": {strings.Replace(completionReport("installed=google-chrome 1",
			"installed=codeql 1"), "unmounted=0", "unmounted=32", 1), "could not be unmounted"},
		"fsck fixed something": {strings.Replace(completionReport("installed=google-chrome 1",
			"installed=codeql 1"), "fsck=0", "fsck=1", 1), "did not check clean"},
		"fsck skipped": {strings.Replace(completionReport("installed=google-chrome 1",
			"installed=codeql 1"), "fsck=0", "fsck=skipped", 1), "did not check clean"},
		"a step reported twice": {completionReport("fsck=0", "installed=google-chrome 1",
			"installed=codeql 1"), "did not check clean"},
		"one failed": {completionReport("installed=google-chrome 1", "failed=codeql"), "codeql did not install"},
		// WHY, IN THIS BUILD'S WORDS, ONLY FROM THE COMPLETER'S CLOSED SET (#1577).
		"one failed, saying why": {completionReport("installed=google-chrome 1", "failed=codeql",
			"why=codeql prerequisites"), "codeql (its prerequisites could not be installed) did not install"},
		"one failed, saying a word no set holds": {completionReport("installed=google-chrome 1", "failed=codeql",
			"why=codeql hello"), "billet images pull: codeql did not install"},
		"one failed, a reason for one not asked for": {completionReport("installed=google-chrome 1",
			"failed=codeql", "why=firefox installer"), "billet images pull: codeql did not install"},
		"one missing":  {completionReport("installed=codeql 1"), "google-chrome did not install"},
		"both missing": {completionReport(), "codeql, google-chrome did not install"},
		"one not asked for": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"installed=firefox 1"), "a component this pull did not ask for"},
		"a failure not asked for": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"failed=firefox"), "a failure of a component this pull did not ask for"},
		"installed twice": {completionReport("installed=google-chrome 1", "installed=google-chrome 2",
			"installed=codeql 1"), "google-chrome installed twice"},
		"no version": {completionReport("installed=google-chrome", "installed=codeql 1"),
			"google-chrome installed with no version"},
		"a version with text in it": {completionReport("installed=google-chrome rm -rf /",
			"installed=codeql 1"), "google-chrome installed with no version"},
		"an unknown field": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"note=hello"), "a field the contract does not name"},
		"a line that is not a field": {completionReport("installed=google-chrome 1",
			"installed=codeql 1", "hello"), "not key=value"},
		"too long": {completionReport(slices.Repeat([]string{"failed=codeql"}, maxReportLines+2)...),
			"lines, past the"},
		// WHAT THE GUEST SAID OF CHROME (#1109): one digest of its shape, or a refusal quoting none.
		"two digests": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome="+testChromeDigest, "chrome="+testChromeDigest), "more than one digest"},
		"a digest that is not one": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome=hello"), "a digest of Chrome's directory that is not one"},
		"a digest in upper case": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome="+strings.ToUpper(testChromeDigest)), "a digest of Chrome's directory that is not one"},
		"two refusals": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome_refused=1", "chrome_refused=1"), "a refused digest of Chrome's directory in a form"},
		"a refusal of another word": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome_refused=hello"), "a refused digest of Chrome's directory in a form"},
		"a digest and its refusal": {completionReport("installed=google-chrome 1", "installed=codeql 1",
			"chrome="+testChromeDigest, "chrome_refused=1"), "both a digest of Chrome's directory and its refusal"},
		"a line past its bound": {completionReport("installed=google-chrome 1",
			"failed=codeql"+strings.Repeat(" ", maxReportLineBytes), "installed=codeql 1"),
			"past the 256 one may be"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := checkCompletionReport(tc.body, reportSecret, plan)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want a refusal containing %q", err, tc.want)
			}
			// NOTHING THE GUEST WROTE IS QUOTED.
			for _, guest := range []string{"rm -rf", "hello", "firefox", testChromeDigest,
				strings.ToUpper(testChromeDigest)} {
				if strings.Contains(err.Error(), guest) {
					t.Fatalf("the refusal quotes the guest's %q: %v", guest, err)
				}
			}
		})
	}
}

// THE GUEST'S HALF OF THE CONTRACT IS EXECUTED, against stand-ins for the commands
// it runs, so what it reports for each step is what each step did.
func TestTheCompletionCommandReportsEachStepAsItHappened(t *testing.T) {
	for name, tc := range map[string]struct {
		env        []string
		components []string
		wantPosted []string
		wantRan    []string
		notRan     []string
		// chrome is the one chrome= line the report must carry, none where empty.
		chrome string
		// refused is whether the report carries chrome_refused=1 (#2168).
		refused bool
		// inOrder is what must have run, in this order.
		inOrder []string
	}{
		"everything succeeds": {
			env: []string{"DIGEST=" + testChromeDigest},
			wantPosted: []string{"jit=" + reportSecret, "prepared=0", "unmounted=0", "fsck=0",
				"installed=google-chrome 155.0.8059.84", "failed=codeql", "why=codeql installer"},
			wantRan: []string{"mount /dev/vdz", "resize2fs /dev/vdz", "mount --bind /proc",
				"mount --bind /run", "chroot", "/opt/billet/complete/run google-chrome codeql",
				"/usr/libexec/billet/billet guest browser digest --version 1", "umount -R", "e2fsck -f -y /dev/vdz"},
			// THE DIGEST IS TAKEN AFTER THE COMPLETER AND BEFORE THE IMAGE IS UNMOUNTED.
			inOrder: []string{"/opt/billet/complete/run", "guest browser digest", "umount -R"},
			chrome:  testChromeDigest,
		},
		// AN IMAGE WHOSE BILLET HAS NO DIGEST (#1109) reports none, and its completion goes on.
		"the image's billet cannot digest": {
			env:        []string{"DIGEST=" + testChromeDigest, "DIGEST_STATUS=2"},
			wantPosted: []string{"prepared=0", "unmounted=0", "fsck=0", "installed=google-chrome 155.0.8059.84"},
		},
		// A STATUS SAYS WHICH (#2168): a refusal only on its own, and a billet before the digest,
		// whose usage error is 1 as every failure, or none at all, reports nothing.
		"the digest is refused": {
			env:        []string{"DIGEST=", "DIGEST_STATUS=3"},
			wantPosted: []string{"prepared=0", "unmounted=0", "fsck=0", "installed=google-chrome 155.0.8059.84"},
			refused:    true,
		},
		"the digest is refused having printed one": {
			env:        []string{"DIGEST=" + testChromeDigest, "DIGEST_STATUS=3"},
			wantPosted: []string{"prepared=0", "fsck=0"},
			refused:    true,
		},
		"the image's billet predates the digest": {
			env:        []string{"DIGEST=usage: billet guest browser serve", "DIGEST_STATUS=1"},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the image's billet takes no version 1": {
			env:        []string{"DIGEST=", "DIGEST_STATUS=4"},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the image has no billet": {
			env:        []string{"DIGEST=", "DIGEST_STATUS=127"},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the digest printed is not one": {
			env:        []string{"DIGEST=" + testChromeDigest + " rm -rf"},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the digest printed is its length and not hex": {
			env:        []string{"DIGEST=" + testChromeDigest[:59] + "; rm "},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the digest printed is short": {
			env:        []string{"DIGEST=" + testChromeDigest[:40]},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"the digest printed is two lines": {
			env:        []string{"DIGEST=" + testChromeDigest + "\n" + testChromeDigest},
			wantPosted: []string{"prepared=0", "fsck=0"},
		},
		"Chrome is not asked for": {
			env:        []string{"DIGEST=" + testChromeDigest},
			components: []string{"codeql"},
			// AND THE REST OF THE REPORT FOLLOWS, past the case a digest never asked for reads.
			wantPosted: []string{"prepared=0", "fsck=0", "installed=google-chrome 155.0.8059.84", "why=codeql installer"},
			notRan:     []string{"guest browser digest"},
		},
		"the image does not mount": {
			env:        []string{"FAIL=mount"},
			wantPosted: []string{"prepared=1"},
			notRan:     []string{"chroot", "mount --bind"},
		},
		"the filesystem does not check clean": {
			env:        []string{"FSCK_STATUS=4"},
			wantPosted: []string{"prepared=0", "unmounted=0", "fsck=4"},
		},
		"the completer leaves a mount behind": {
			env:        []string{"UMOUNT_STATUS=32"},
			wantPosted: []string{"prepared=0", "unmounted=32", "fsck=skipped"},
			notRan:     []string{"e2fsck"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			log := filepath.Join(dir, "ran")
			posted := filepath.Join(dir, "posted")
			stub(t, bin, "sudo", `exec "$@"`)
			stub(t, bin, "mount", `echo "mount $*" >>"$LOG"; [ "${FAIL:-}" = mount ] && exit 1; exit 0`)
			stub(t, bin, "umount", `echo "umount $*" >>"$LOG"; exit "${UMOUNT_STATUS:-0}"`)
			stub(t, bin, "resize2fs", `echo "resize2fs $*" >>"$LOG"`)
			stub(t, bin, "e2fsck", `echo "e2fsck $*" >>"$LOG"; exit "${FSCK_STATUS:-0}"`)
			// THE COMPLETER'S OWN REPORT NAMES A DIGEST, which no report may carry from it.
			stub(t, bin, "chroot", `echo "chroot $*" >>"$LOG"
case "$*" in *"guest browser digest"*) printf "$DIGEST\n"; exit "${DIGEST_STATUS:-0}" ;; esac
printf 'installed=google-chrome 155.0.8059.84\nfailed=codeql\nwhy=codeql installer\nnoise\nchrome_refused=1\nchrome=`+
				strings.Repeat("e", 64)+`\n' >"$BILLET_COMPLETION_REPORT"`)
			stub(t, bin, "curl", `cat >"$POSTED"`)

			components := tc.components
			if components == nil {
				components = []string{"google-chrome", "codeql"}
			}

			script := completionScript("127.0.0.1:7719", components,
				"/dev/vdz", filepath.Join(dir, "mnt"), filepath.Join(dir, "report"))

			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
			cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "LOG=" + log, "POSTED=" + posted,
				"ACTIONS_RUNNER_INPUT_JITCONFIG=" + reportSecret}, tc.env...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the command failed: %v\n%s", err, out)
			}

			body, err := os.ReadFile(posted)
			if err != nil {
				t.Fatalf("the command posted nothing: %v", err)
			}
			ran, err := os.ReadFile(log)
			if err != nil {
				t.Fatalf("the command ran nothing: %v", err)
			}
			for _, want := range tc.wantPosted {
				if !slices.Contains(strings.Split(strings.TrimSpace(string(body)), "\n"), want) {
					t.Errorf("the report lacks %q:\n%s", want, body)
				}
			}
			if strings.Contains(string(body), "noise") {
				t.Errorf("the report carried a line the contract does not name:\n%s", body)
			}

			var chrome []string

			for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
				if v, ok := strings.CutPrefix(line, "chrome="); ok {
					chrome = append(chrome, v)
				}
			}

			if got := slices.Contains(strings.Split(strings.TrimSpace(string(body)), "\n"),
				"chrome_refused=1"); got != tc.refused || strings.Count(string(body), "chrome_refused") > 1 {
				t.Errorf("the report says refused=%v of Chrome's digest, want %v:\n%s", got, tc.refused, body)
			}

			if want := []string{tc.chrome}; (tc.chrome == "" && len(chrome) > 0) ||
				(tc.chrome != "" && !slices.Equal(chrome, want)) {
				t.Errorf("the report says %q of Chrome, want %q:\n%s", chrome, tc.chrome, body)
			}
			for _, want := range tc.wantRan {
				if !strings.Contains(string(ran), want) {
					t.Errorf("the command did not run %q:\n%s", want, ran)
				}
			}
			at := 0

			for _, want := range tc.inOrder {
				i := strings.Index(string(ran)[at:], want)
				if i < 0 {
					t.Errorf("%q did not run after what came before it:\n%s", want, ran)

					break
				}

				at += i + len(want)
			}

			for _, unwanted := range tc.notRan {
				if strings.Contains(string(ran), unwanted) {
					t.Errorf("the command ran %q:\n%s", unwanted, ran)
				}
			}
		})
	}
}

func stub(t *testing.T, dir, name, body string) {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := forkSafeWriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeCompletionStore answers which generation is verified and which kernel it is
// paired with.
type fakeCompletionStore struct {
	verified ceph.Generation
	found    bool
	kernel   string
	removed  []string
	// onRemove runs inside each removal, so a test can ask what is true then.
	onRemove func()
	// store is the store a completion is bound to (#2397), "ceph:a/billet-cache" when empty, and bound the store
	// each removal, selection and kernel read ran bound to, "" for none.
	store string
	bound []string
}

// completionPin marks a context a completion's fake client bound, by that very client, as production's pins are.
type completionPin struct{ client any }

// boundBy is the store ctx bound client to, "" for none.
func boundBy(ctx context.Context, client any) string {
	if store, ok := ctx.Value(completionPin{client}).(string); ok {
		return store
	}

	return ""
}

// completionStoreA is the store a fakeCompletionStore binds a completion to by default.
const completionStoreA = "ceph:a/billet-cache"

// PinStore binds a completion to the store this fake is in (#2397), as the Ceph client does.
func (f *fakeCompletionStore) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	store := f.store
	if store == "" {
		store = completionStoreA
	}

	if expected != "" && expected != store {
		return ctx, "", errors.New("the store is " + store + ", not " + expected)
	}

	return context.WithValue(ctx, completionPin{f}, store), store, nil
}

func (f *fakeCompletionStore) RemoveCompletionRoots(ctx context.Context, image, owner string) error {
	f.bound = append(f.bound, "remove@"+boundBy(ctx, f))
	f.removed = append(f.removed, image+" by "+owner)
	if f.onRemove != nil {
		f.onRemove()
	}

	return nil
}

func (f *fakeCompletionStore) NewestVerifiedForContract(ctx context.Context, _, _ string,
) (ceph.Generation, bool, error) {
	f.bound = append(f.bound, "newest@"+boundBy(ctx, f))

	return f.verified, f.found, nil
}

func (f *fakeCompletionStore) Kernel(ctx context.Context, _, _ string) (string, bool, error) {
	f.bound = append(f.bound, "kernel@"+boundBy(ctx, f))

	return f.kernel, f.kernel != "", nil
}

// completionBackend is the provider a completion launches on. It posts its report
// when launched, records each step in order, and knows whether its microVM is
// live, so a detach under a live guest fails the test.
type completionBackend struct {
	provider.Provider

	t        *testing.T
	report   string
	reports  chan<- string
	launched []provider.Spec
	events   []string
	live     bool

	destroyErr      error
	destroyTeardown provider.Teardown

	// launchErr, where set, is what a launch answers, its guest never started.
	launchErr error
	// onLaunch runs at the launch, so a test can ask what is true then.
	onLaunch func()

	// store is the store this provider's disk binds to (#2397), "ceph:a/billet-cache" when empty, and bound the
	// store each destroy and launch was handed bound to.
	store string
	bound []string
}

// PinStore binds the provider's disk to its store, as the Firecracker provider's does (#2397).
func (b *completionBackend) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	store := b.store
	if store == "" {
		store = completionStoreA
	}

	if expected != "" && expected != store {
		return ctx, "", errors.New("the provider's store is " + store + ", not " + expected)
	}

	return context.WithValue(ctx, completionPin{b}, store), store, nil
}

func (b *completionBackend) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	b.bound = append(b.bound, "launch@"+boundBy(ctx, b))

	if b.onLaunch != nil {
		b.onLaunch()
	}
	b.launched = append(b.launched, spec)
	b.events = append(b.events, "launch")

	if b.launchErr != nil {
		return nil, b.launchErr
	}

	b.live = true
	if b.report != "" {
		b.reports <- strings.ReplaceAll(b.report, "SECRET", spec.JITConfig)
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

func (b *completionBackend) Destroy(ctx context.Context, _ string) (provider.Teardown, error) {
	b.bound = append(b.bound, "destroy@"+boundBy(ctx, b))

	b.events = append(b.events, "destroy")
	if b.destroyErr != nil {
		return provider.TeardownRequested, b.destroyErr
	}
	if b.destroyTeardown == provider.TeardownStopped {
		b.live = false
	}

	return b.destroyTeardown, nil
}

// completionPull is a sideloaded schema 3 pull on a deployment accepting accept,
// with every completion seam replaced.
type completionPull struct {
	fixture *pullFixture
	backend *completionBackend
	store   *fakeCompletionStore
	grownTo int64
	// providerOwner and providerDeployment are what the microVM's provider was built with.
	providerOwner, providerDeployment string
	// providerKernels is the directory it launches with kernels from.
	providerKernels string
	// markedAtAttach and markedAtDetach are whether the staging was marked kept when its
	// file was attached and when it was detached.
	markedAtAttach, markedAtDetach bool
	// attachErr and detachErr are what the fake attach and detach answer.
	attachErr, detachErr error
	// stillAttached is whether the loop device says it backs the image after its detach,
	// for ever or (attachedFor) for that many asks; runningDown how many asks its open
	// refuses with ENXIO first; backsOther that it backs another file, and askErr what
	// asking it answers.
	stillAttached bool
	attachedFor   int
	runningDown   int
	backsOther    bool
	askErr        error
	attachedPath  string
}

func newCompletionPull(t *testing.T, accept string, report string, store *fakeCompletionStore) *completionPull {
	t.Helper()

	fixture := newPullFixture(t, leavingOut)
	part := fixture.manifest.RootfsMultipart.Parts[0].Name
	writeAsset(t, filepath.Join(fixture.from, part), []byte("a root filesystem, for the purposes of this test"))

	cfg, err := os.ReadFile(fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(cfg), "  firecracker:\n",
		"  lock_dir: "+t.TempDir()+"\n  firecracker:\n    kernel_dir: "+fixture.kernelDir+
			"\n    chroot_base: "+t.TempDir()+"\n", 1) + "images:\n  accept: [" + accept + "]\n"
	if err := os.WriteFile(fixture.cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	usePullSeams(t, fixture.publisher, durablefile.Installer{}, currentRunner)

	run := &completionPull{
		fixture: fixture,
		backend: &completionBackend{t: t, report: report, destroyTeardown: provider.TeardownStopped},
		store:   store,
	}

	listen := listenGuestReport
	prov, attach, open := newCompletionProvider, attachLoop, openCompletionStore
	backing, settle := loopBacking, detachSettle
	t.Cleanup(func() {
		listenGuestReport = listen
		newCompletionProvider, attachLoop, openCompletionStore = prov, attach, open
		loopBacking, detachSettle = backing, settle
	})
	detachSettle = 100 * time.Millisecond
	loopBacking = func(name string) (loopFile, bool, error) {
		if name != "loop7" {
			t.Errorf("asked %s, not the device attached", name)
		}
		if run.askErr != nil {
			return loopFile{}, false, run.askErr
		}
		if run.runningDown > 0 {
			run.runningDown--

			return loopFile{}, false, &os.PathError{Op: "open", Path: "/dev/" + name, Err: syscall.ENXIO}
		}
		if run.backsOther {
			return loopFile{dev: 1, ino: 1}, true, nil
		}
		if run.attachedFor > 0 {
			run.attachedFor--
		} else if !run.stillAttached {
			return loopFile{}, false, nil
		}
		info, err := os.Stat(run.attachedPath)
		if err != nil {
			return loopFile{}, false, err
		}
		id, _ := fileIdentity(info)

		return id, true, nil
	}
	listenGuestReport = func(_ context.Context, _ string, _ int, _ string, report chan<- string,
	) (*http.Server, string, <-chan error, error) {
		run.backend.reports = report

		return &http.Server{ReadHeaderTimeout: time.Second}, "127.0.0.1:7719", nil, nil
	}
	newCompletionProvider = func(cfg *config.Config, owner, deployment string) (provider.Provider, error) {
		run.providerOwner, run.providerDeployment = owner, deployment
		run.providerKernels = cfg.Node.Firecracker.KernelDir

		return run.backend, nil
	}
	openCompletionStore = func(*config.Config) (completionStore, error) { return store, nil }
	attachLoop = func(_ context.Context, path string) (string, func(context.Context) error, error) {
		info, err := os.Stat(path)
		if err != nil {
			return "", nil, err
		}
		run.grownTo = info.Size()
		_, marked := os.Lstat(filepath.Dir(path) + pullKeptSuffix)
		run.markedAtAttach = marked == nil
		run.attachedPath = path
		run.backend.events = append(run.backend.events, "attach")
		if run.attachErr != nil {
			return "", nil, run.attachErr
		}

		return "/dev/loop7", func(context.Context) error {
			run.backend.events = append(run.backend.events, "detach")
			if run.backend.live {
				t.Error("the loop device was detached while the completion microVM was live")
			}
			_, marked := os.Lstat(filepath.Dir(path) + pullKeptSuffix)
			run.markedAtDetach = marked == nil

			return run.detachErr
		}, nil
	}

	return run
}

func (r *completionPull) pull(t *testing.T) error {
	t.Helper()

	return cmdImagesPull(t.Context(), processEnv(), []string{
		"--config", r.fixture.cfgPath,
		"--from", r.fixture.from,
		"--staging-dir", r.fixture.staging,
		"--kernel-dir", r.fixture.kernelDir,
		"--skip-signature-verification",
		"--completion-wait", "1m",
		"ubuntu-2404-x64",
	})
}

// A PULL OF AN IMAGE THAT LEAVES CHROME OUT, ON A DEPLOYMENT THAT ACCEPTS IT,
// installs it through a completion microVM booted from the newest verified
// generation, with the image attached as its second disk, and imports the image
// recording what it left out and the version installed.
func TestAPullCompletesAnImageBeforeImportingIt(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	if len(run.backend.launched) != 1 {
		t.Fatalf("launched %d microVMs, want one", len(run.backend.launched))
	}
	spec := run.backend.launched[0]
	if spec.Image != "ubuntu-2404-x64@g20260901000000" || spec.CompletionRoot || spec.Trust != provider.TrustTrusted ||
		len(spec.Volumes) != 1 || spec.Volumes[0].Device != "/dev/loop7" ||
		spec.VCPU != completionVCPU || spec.Memory != completionMemory {
		t.Fatalf("launched %+v", spec)
	}
	if !strings.Contains(strings.Join(spec.Command, " "), "/opt/billet/complete/run google-chrome") {
		t.Fatalf("the microVM was not asked to complete google-chrome: %v", spec.Command)
	}

	// THE ORDER IS THE PROPERTY: the image attached, an earlier probe cleared, the
	// microVM launched and destroyed, and only then is the image detached.
	if want := []string{"attach", "destroy", "launch", "destroy", "detach"}; !slices.Equal(run.backend.events, want) {
		t.Fatalf("the completion ran %v, want %v", run.backend.events, want)
	}

	// THE PROBE'S OWN IDENTITY, ITS DISCARDS RECORDED FOR THE NODE'S DEPLOYMENT (#1518): recorded for
	// the probe's, no purge would ever delete its root disks.
	cfg, err := config.Load(run.fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	if deployment, err := verifyDeploymentID(cfg); err != nil || run.providerDeployment != deployment ||
		run.providerOwner != probeDeployment(deployment) {
		t.Fatalf("the probe's provider was built for %q recording for %q (%v), want the probe's identity and the "+
			"node's deployment", run.providerOwner, run.providerDeployment, err)
	}

	// MARKED KEPT WHILE ATTACHED, and no longer once detached (#1577).
	if !run.markedAtAttach || !run.markedAtDetach {
		t.Fatalf("the staging was marked kept at its attach %v and at its detach %v, want both",
			run.markedAtAttach, run.markedAtDetach)
	}
	if kept := keptMarks(t, run.fixture.staging); len(kept) != 0 {
		t.Fatalf("a mark outlived its detach: %v", kept)
	}

	content := int64(len("a root filesystem, for the purposes of this test"))
	if run.grownTo != content+600<<20 {
		t.Fatalf("the image was attached at %d bytes, want it grown by google-chrome's space to %d",
			run.grownTo, content+600<<20)
	}

	if got := run.fixture.publisher.calls(); got != 1 {
		t.Fatalf("ImportGeneration was reached %d times, want once", got)
	}
	got := run.fixture.publisher.last().components
	if got == nil || !slices.Equal(got.LeftOut, []string{"google-chrome"}) ||
		got.Installed["google-chrome"] != "155.0.8059.84" {
		t.Fatalf("the generation records %+v", got)
	}

	// ONLY THIS NODE'S LEFTOVERS, and none made, so one removal before.
	if want := []string{"ubuntu-2404-x64 by epyc-1"}; !slices.Equal(store.removed, want) {
		t.Fatalf("removed completion roots %v, want %v", store.removed, want)
	}
}

// A COMPLETION THAT FAILS IMPORTS NOTHING, so the generation every tier boots is
// unchanged.
func TestAPullWhoseCompletionFailsImportsNothing(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("failed=google-chrome"), store)

	err := run.pull(t)
	if err == nil || !strings.Contains(err.Error(), "google-chrome did not install") {
		t.Fatalf("got %v, want the failed completion refused", err)
	}
	if got := run.fixture.publisher.calls(); got != 0 {
		t.Fatalf("ImportGeneration was reached %d times after a failed completion", got)
	}
	if want := []string{"attach", "destroy", "launch", "destroy", "detach"}; !slices.Equal(run.backend.events, want) {
		t.Fatalf("the completion ran %v, want %v", run.backend.events, want)
	}
}

// A COMPLETION MICROVM THAT IS NOT PROVED GONE KEEPS WHAT IT WAS GIVEN: the loop
// device is not detached and the staging directory holding the file it backs is
// not removed, whether the destroy failed or the backend would not confirm it.
func TestACompletionNotProvedGoneLeavesItsDiskInPlace(t *testing.T) {
	for name, configure := range map[string]func(*completionBackend){
		"the destroy failed": func(b *completionBackend) { b.destroyErr = errors.New("the jail is busy") },
		"the backend did not confirm it": func(b *completionBackend) {
			b.destroyTeardown = provider.TeardownRequested
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
			run := newCompletionPull(t, "google-chrome",
				completionReportFor("installed=google-chrome 155.0.8059.84"), store)

			// The pre-launch cleanup of an earlier probe must still succeed, so the
			// failure is configured on the destroy after the launch.
			wrapped := &launchThenFail{completionBackend: run.backend, configure: configure}
			newCompletionProvider = func(*config.Config, string, string) (provider.Provider, error) { return wrapped, nil }

			err := run.pull(t)
			if !errors.Is(err, errCompletionLeftRunning) {
				t.Fatalf("got %v, want the completion reported as not proved gone", err)
			}
			if slices.Contains(run.backend.events, "detach") {
				t.Fatalf("the loop device was detached from a microVM not proved gone: %v", run.backend.events)
			}
			if got := run.fixture.publisher.calls(); got != 0 {
				t.Fatalf("ImportGeneration was reached %d times", got)
			}
			if !stagingHolds(t, run.fixture.staging, "/rootfs.img") {
				t.Fatal("the staging directory holding the attached file was removed")
			}
			// AND MARKED KEPT, so no later pull's sweep removes it (#1577).
			if kept := keptMarks(t, run.fixture.staging); len(kept) != 1 {
				t.Fatalf("the staging under a microVM not proved gone is marked kept %d times: %v", len(kept), kept)
			}
		})
	}
}

// keptMarks are the marks of kept staging in staging.
func keptMarks(t *testing.T, staging string) []string {
	t.Helper()

	entries, err := os.ReadDir(staging)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), pullKeptSuffix) {
			kept = append(kept, e.Name())
		}
	}

	return kept
}

// A LOOP DEVICE THAT COULD NOT BE DETACHED KEEPS WHAT IT BACKS (#1577): the file is left
// in place and its staging marked kept, since unlinking it frees nothing.
func TestACompletionWhoseLoopDeviceStaysAttachedKeepsItsStaging(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.detachErr = errors.New("losetup: device busy")

	err := run.pull(t)
	if !errors.Is(err, errCompletionLeftAttached) {
		t.Fatalf("got %v, want the loop device reported attached", err)
	}
	if got := run.fixture.publisher.calls(); got != 0 {
		t.Fatalf("ImportGeneration was reached %d times", got)
	}
	if !stagingHolds(t, run.fixture.staging, "/rootfs.img") {
		t.Fatal("the staging holding the file a loop device backs was removed")
	}
	if kept := keptMarks(t, run.fixture.staging); len(kept) != 1 {
		t.Fatalf("the staging is marked kept %d times: %v", len(kept), kept)
	}
}

// A DETACH THAT ONLY ASKED FOR ONE KEEPS WHAT IT BACKS (#1577): the kernel defers a busy
// loop device's detach to its last close, and its losetup says it succeeded.
func TestACompletionWhoseDetachDidNotTakeKeepsItsStaging(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.stillAttached = true

	err := run.pull(t)
	if !errors.Is(err, errCompletionLeftAttached) {
		t.Fatalf("got %v, want the loop device reported attached", err)
	}
	if !stagingHolds(t, run.fixture.staging, "/rootfs.img") {
		t.Fatal("the staging holding the file a loop device still backs was removed")
	}
	if kept := keptMarks(t, run.fixture.staging); len(kept) != 1 {
		t.Fatalf("the staging is marked kept %d times: %v", len(kept), kept)
	}
}

// A DETACH DEFERRED FOR A MOMENT, by udev's probe of a device its VMM closed, comes about
// and is proved; and a device another pull has since attached to another file, or that
// cannot be asked, is judged as such (#1577).
func TestACompletionsDetachIsAskedAgainUntilItTakes(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*completionPull)
		attached  bool
	}{
		"deferred, then detached": {func(r *completionPull) {
			r.attachedFor = 3
			detachSettle = 10 * time.Second
		}, false},
		"running down, then detached": {func(r *completionPull) {
			r.runningDown = 2
			detachSettle = 10 * time.Second
		}, false},
		"attached to another file": {func(r *completionPull) { r.backsOther = true }, false},
		"cannot be asked":          {func(r *completionPull) { r.askErr = errors.New("permission denied") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
			run := newCompletionPull(t, "google-chrome",
				completionReportFor("installed=google-chrome 155.0.8059.84"), store)
			tc.configure(run)

			err := run.pull(t)
			if got := errors.Is(err, errCompletionLeftAttached); got != tc.attached {
				t.Fatalf("got %v, want left attached %v", err, tc.attached)
			}
			if !tc.attached && err != nil {
				t.Fatalf("a detach that took failed the pull: %v", err)
			}
		})
	}
}

// AN ATTACH THAT FAILED TAKES ITS MARK BACK (#1577), so the staging is removed as any
// failed pull's is.
func TestACompletionWhoseAttachFailedLeavesNoMark(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.attachErr = errors.New("losetup: no free loop device")

	if err := run.pull(t); err == nil || !strings.Contains(err.Error(), "no free loop device") {
		t.Fatalf("got %v, want the attach's failure", err)
	}
	if !run.markedAtAttach {
		t.Fatal("the staging was not marked kept before the attach")
	}
	if kept := keptMarks(t, run.fixture.staging); len(kept) != 0 {
		t.Fatalf("a failed attach left its mark: %v", kept)
	}
}

// A PULL PAST ITS BUDGET SAYS SO (#1577), a sideload's too.
func TestAPullPastItsBudgetSaysSo(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.backend.onLaunch = func() { time.Sleep(50 * time.Millisecond) }

	err := cmdImagesPull(t.Context(), processEnv(), []string{
		"--config", run.fixture.cfgPath,
		"--from", run.fixture.from,
		"--staging-dir", run.fixture.staging,
		"--kernel-dir", run.fixture.kernelDir,
		"--skip-signature-verification",
		"--completion-wait", "1m",
		"--budget", "1ns",
		"ubuntu-2404-x64",
	})
	// THE BUDGET'S CANCELLATION, named, and not some other failure merely labelled.
	if !errors.Is(err, errPullBudget) || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want the pull's budget named over its cancellation", err)
	}
	if got := run.fixture.publisher.calls(); got != 0 {
		t.Fatalf("ImportGeneration was reached %d times past the budget", got)
	}
}

// A PULL THAT READS NO USABLE MANIFEST WITHIN ITS BOUND SAYS SO (#1577).
func TestAPullWithNoManifestWithinItsBoundSaysSo(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	bound, open := manifestBound, openGenerationPublisher
	t.Cleanup(func() { manifestBound, openGenerationPublisher = bound, open })
	manifestBound = time.Nanosecond
	// THE CLUSTER FAILS ONLY ONCE THE BOUND HAS RUN OUT, which counts from before it is
	// asked: a bound armed after it would name nothing.
	openGenerationPublisher = func(*config.Config) (generationPublisher, error) {
		time.Sleep(50 * time.Millisecond)

		return nil, errors.New("the cluster did not answer")
	}

	err := run.pull(t)
	if !errors.Is(err, errNoManifest) {
		t.Fatalf("got %v, want the manifest's bound named", err)
	}
	if got := run.fixture.publisher.calls(); got != 0 {
		t.Fatalf("ImportGeneration was reached %d times", got)
	}
}

// launchThenFail applies configure once the probe has launched, so the pre-launch
// cleanup of an earlier probe succeeds and the destroy after the launch does not.
type launchThenFail struct {
	*completionBackend

	configure func(*completionBackend)
}

func (l *launchThenFail) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	instance, err := l.completionBackend.Launch(ctx, spec)
	l.configure(l.completionBackend)

	return instance, err
}

func stagingHolds(t *testing.T, dir, suffix string) bool {
	t.Helper()

	found := false
	walkErr := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, suffix) {
			found = true
		}

		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
		t.Fatalf("read the staging directory: %v", walkErr)
	}

	return found
}

// WITH NO VERIFIED GENERATION, the pull imports the image as published as a
// completion root this node owns, boots the completion from it, imports the
// completed image as a generation, and removes the root.
func TestAFirstPullCompletesOnTheImageAsPublished(t *testing.T) {
	store := &fakeCompletionStore{}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	assertCompletedOnTheImageAsPublished(t, run)
}

// A VERIFIED GENERATION WHOSE KERNEL THIS NODE HAS NEVER INSTALLED IS NOT BOOTED,
// because the launch would refuse it; the image as published is, with the kernel
// this pull installed.
func TestACompletionDoesNotBootAGenerationWhoseKernelIsNotHere(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true,
		kernel: "vmlinux-6.1.140-aaaaaaaaaaaa"}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	assertCompletedOnTheImageAsPublished(t, run)
}

func assertCompletedOnTheImageAsPublished(t *testing.T, run *completionPull) {
	t.Helper()

	if got := run.fixture.publisher.calls(); got != 2 {
		t.Fatalf("the cluster was published to %d times, want the completion root and the completed image", got)
	}
	root := run.fixture.publisher.seen[0]
	if root.image != "ubuntu-2404-x64" || root.completionRootOwner != "epyc-1" || root.components != nil {
		t.Fatalf("the first import was %+v, want the image as published as epyc-1's completion root", root)
	}
	if spec := run.backend.launched[0]; spec.Image != "ubuntu-2404-x64@c20260831000000" || !spec.CompletionRoot {
		t.Fatalf("the completion booted %s (completion root %v), want the completion root", spec.Image,
			spec.CompletionRoot)
	}
	if got := run.fixture.publisher.last(); got.completionRootOwner != "" || got.components == nil ||
		got.components.Installed["google-chrome"] != "155.0.8059.84" {
		t.Fatalf("the completed image was imported as %+v", got)
	}
	if want := []string{"ubuntu-2404-x64 by epyc-1", "ubuntu-2404-x64 by epyc-1"}; !slices.Equal(run.store.removed, want) {
		t.Fatalf("removed completion roots %v, want this node's leftovers before and its root after", run.store.removed)
	}
}

// THE PROBE LOCK IS HELD WITHOUT A BREAK from the removal of leftovers, through the
// root's publication and the launch, to the root's removal, so a second pull on
// this node cannot remove a root before this one has cloned it. Each point asks
// for the lock and must be refused for the reason a held lock gives.
func TestTheProbeLockIsHeldThroughoutACompletionOnARoot(t *testing.T) {
	store := &fakeCompletionStore{}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	cfg, err := config.Load(run.fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := verifyDeploymentID(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var points []string
	probe := func(point string) func() {
		return func() {
			lock, err := takeProbeLock(cfg.Node.LockDir, cfg.Node.Firecracker.ChrootBase, deployment)
			if err == nil {
				if releaseErr := lock.release(); releaseErr != nil {
					t.Error(releaseErr)
				}
				points = append(points, point+" unheld")

				return
			}
			if !strings.Contains(err.Error(), "another verification is already running") {
				t.Errorf("at %s the lock was refused for another reason: %v", point, err)
			}
			points = append(points, point)
		}
	}
	store.onRemove = probe("removal")
	run.fixture.publisher.onImport = probe("publication")
	atLaunch := probe("launch")
	run.backend.onLaunch = func() {
		// THE LOCK DIRECTORY REPLACED UNDER IT lets no other in (#2421).
		if err := os.RemoveAll(cfg.Node.LockDir); err != nil {
			t.Error(err)
		}
		atLaunch()
	}

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	// The completed image's own import comes after the lock is released.
	if want := []string{"removal", "publication", "launch", "removal", "publication unheld"}; !slices.Equal(points, want) {
		t.Fatalf("the probe lock was held at %v, want %v", points, want)
	}
}

// A PULL THAT LOST THE PROBE LOCK LEAVES THIS NODE'S COMPLETION ROOTS ALONE, since
// the pull that now holds the lock may have published one of its own under the
// same owner. The lock's name is moved under it, as a node unit's stop moves it.
func TestAPullThatLostTheProbeLockLeavesTheRootsAlone(t *testing.T) {
	store := &fakeCompletionStore{}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)

	cfg, err := config.Load(run.fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := verifyDeploymentID(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// THE NAME MOVES AND ANOTHER PULL TAKES THE NEW ONE, which is what makes the
	// loss real: a moved name nobody else holds is simply taken again.
	run.backend.onLaunch = func() {
		path := filepath.Join(cfg.Node.LockDir, "billet-imageverify-"+deployment+".lock")
		if err := os.Remove(path); err != nil {
			t.Fatalf("move the lock's name: %v", err)
		}

		// A billet before the lock beside the microVMs, the one that still can (#2421).
		other, err := takeNamedLock(path)
		if err != nil {
			t.Fatalf("the other pull could not take the lock: %v", err)
		}
		t.Cleanup(func() {
			if err := other.release(); err != nil {
				t.Error(err)
			}
		})
	}

	if err := run.pull(t); err == nil {
		t.Fatal("a pull that lost its lock reported success")
	}
	if want := []string{"ubuntu-2404-x64 by epyc-1"}; !slices.Equal(store.removed, want) {
		t.Fatalf("removed completion roots %v, want only the leftovers removed before the loss", store.removed)
	}
	if got := run.fixture.publisher.calls(); got != 1 {
		t.Fatalf("the cluster was published to %d times, want only the completion root", got)
	}
}

// A FAILED COMPLETION ON A COMPLETION ROOT IMPORTS NOTHING AND STILL REMOVES THE
// ROOT, so a failing completion retried every day leaves nothing behind.
func TestAFailedCompletionOnACompletionRootRemovesIt(t *testing.T) {
	store := &fakeCompletionStore{}
	run := newCompletionPull(t, "google-chrome", completionReportFor("failed=google-chrome"), store)

	err := run.pull(t)
	if err == nil || !strings.Contains(err.Error(), "google-chrome did not install") {
		t.Fatalf("got %v, want the failed completion refused", err)
	}
	if got := run.fixture.publisher.calls(); got != 1 || run.fixture.publisher.last().completionRootOwner == "" {
		t.Fatalf("the cluster was published to %d times, want only the completion root", got)
	}
	if want := []string{"ubuntu-2404-x64 by epyc-1", "ubuntu-2404-x64 by epyc-1"}; !slices.Equal(store.removed, want) {
		t.Fatalf("removed completion roots %v, want the root removed after the failure", store.removed)
	}
}

// A DEPLOYMENT THAT ACCEPTS NOTHING IMPORTS THE IMAGE WITHOUT THE COMPONENTS, with
// no completion, and records what it left out so a later acceptance completes it.
func TestAPullThatAcceptsNothingImportsTheImageAsPublished(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "", "", store)

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}
	if len(run.backend.launched) != 0 || len(run.backend.events) != 0 {
		t.Fatalf("a deployment that accepts nothing ran %v", run.backend.events)
	}
	got := run.fixture.publisher.last().components
	if got == nil || !slices.Equal(got.LeftOut, []string{"google-chrome"}) || len(got.Installed) != 0 {
		t.Fatalf("the generation records %+v, want google-chrome left out and nothing installed", got)
	}
}

// completionReportFor is a report from a completion that prepared, unmounted and
// checked the image cleanly, under the secret the backend substitutes.
func completionReportFor(lines ...string) string {
	return strings.Join(append([]string{"jit=SECRET", "prepared=0", "unmounted=0", "fsck=0"}, lines...), "\n")
}

func TestTheGapNamesWhatIsMissingAndWhatIsNoLongerAccepted(t *testing.T) {
	record := ceph.GenerationComponents{LeftOut: []string{"android-sdk", "codeql", "google-chrome"},
		Installed: map[string]string{"codeql": "2.26.4", "android-sdk": "36"}}
	accepted := []config.ImageComponent{config.ComponentCodeQL, config.ComponentGoogleChrome}

	missing, unaccepted := completionGap(record, true, accepted)
	if !slices.Equal(missing, []string{"google-chrome"}) || !slices.Equal(unaccepted, []string{"android-sdk"}) {
		t.Fatalf("missing %v, unaccepted %v", missing, unaccepted)
	}

	if missing, unaccepted := completionGap(ceph.GenerationComponents{}, false, accepted); missing != nil || unaccepted != nil {
		t.Fatalf("a generation that left nothing out has a gap: %v %v", missing, unaccepted)
	}
}

type fakeComponentsReader struct {
	record ceph.GenerationComponents
	found  bool
}

func (f fakeComponentsReader) Components(context.Context, string, string) (ceph.GenerationComponents, bool, error) {
	return f.record, f.found, nil
}

// A GENERATION THAT LACKS WHAT THIS DEPLOYMENT ACCEPTS IS NEVER MARKED VERIFIED,
// so the image as published that a completion boots from never becomes @verified.
func TestAnIncompleteGenerationIsNotMarkedVerified(t *testing.T) {
	asPublished := fakeComponentsReader{record: ceph.GenerationComponents{LeftOut: []string{"google-chrome"}}, found: true}
	accepted := []config.ImageComponent{config.ComponentGoogleChrome}

	err := refuseIncomplete(t.Context(), asPublished, "billet images promote", "ubuntu-2404-x64",
		"g20260901000000", accepted, false)
	if err == nil || !strings.Contains(err.Error(), "lacks google-chrome, which this deployment accepts") {
		t.Fatalf("got %v, want the incomplete generation refused", err)
	}

	for name, reader := range map[string]fakeComponentsReader{
		"completed": {record: ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
			Installed: map[string]string{"google-chrome": "155"}}, found: true},
		"left nothing out": {},
	} {
		if err := refuseIncomplete(t.Context(), reader, "billet images promote", "ubuntu-2404-x64",
			"g20260901000000", accepted, false); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}

	// ONE CARRYING WHAT THE DEPLOYMENT STOPPED ACCEPTING is refused where no person asked for it (#2416), which
	// says nothing of the image.
	carries := fakeComponentsReader{record: ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
		Installed: map[string]string{"google-chrome": "155"}}, found: true}

	for _, exact := range []bool{true, false} {
		err := refuseIncomplete(t.Context(), carries, "billet images verify", "ubuntu-2404-x64", "g20260901000000", nil, exact)
		if (err != nil) != exact || errors.Is(err, errImageFailed) {
			t.Errorf("exact %t: a generation carrying what is no longer accepted answered %v", exact, err)
		}
	}
}

// THE VERIFY COMMAND ASKS BEFORE IT BOOTS ANYTHING.
func TestImagesVerifyRefusesToRecordAnIncompleteGeneration(t *testing.T) {
	fixture := newPullFixture(t)
	cfg, err := os.ReadFile(fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.cfgPath, append(cfg, []byte("images:\n  accept: [google-chrome]\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	open := openComponentsReader
	t.Cleanup(func() { openComponentsReader = open })
	stageDebts(t, &fakeDebts{})
	openComponentsReader = func(*config.Config) (componentsReader, error) {
		return fakeComponentsReader{record: ceph.GenerationComponents{LeftOut: []string{"google-chrome"}}, found: true}, nil
	}

	err = cmdImagesVerify(t.Context(), processEnv(), []string{"--config", fixture.cfgPath,
		"ubuntu-2404-x64@g20260901000000"})
	if err == nil || !strings.Contains(err.Error(), "billet images verify: ubuntu-2404-x64@g20260901000000 "+
		"lacks google-chrome") {
		t.Fatalf("got %v, want the verification refused before it boots", err)
	}
}

// AND THE PROMOTE COMMAND ASKS BEFORE IT MARKS ANYTHING.
func TestImagesPromoteRefusesAnIncompleteGeneration(t *testing.T) {
	fixture := newPullFixture(t)
	cfg, err := os.ReadFile(fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.cfgPath, append(cfg, []byte("images:\n  accept: [google-chrome]\n")...), 0o600); err != nil {
		t.Fatal(err)
	}

	open := openComponentsReader
	t.Cleanup(func() { openComponentsReader = open })
	stageDebts(t, &fakeDebts{})
	openComponentsReader = func(*config.Config) (componentsReader, error) {
		return fakeComponentsReader{record: ceph.GenerationComponents{LeftOut: []string{"google-chrome"}}, found: true}, nil
	}

	err = cmdImagesPromote(t.Context(), processEnv(), []string{"--config", fixture.cfgPath,
		"ubuntu-2404-x64@g20260901000000"}, true)
	if err == nil || !strings.Contains(err.Error(), "billet images promote: ubuntu-2404-x64@g20260901000000 "+
		"lacks google-chrome") {
		t.Fatalf("got %v, want the promotion refused", err)
	}
}

// A REPORT PAST THE BOUND IS REFUSED BY THE LISTENER, not cut to it, so padding
// cannot push a failure out of what is judged.
func TestTheReportListenerRefusesAReportPastItsBound(t *testing.T) {
	loopback := ""
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 {
			loopback = iface.Name
		}
	}
	if loopback == "" {
		t.Skip("no loopback interface")
	}

	report := make(chan string, 1)
	srv, addr, _, err := listenForGuestReport(t.Context(), loopback, 0, reportSecret, report)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	post := func(body string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/report",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := ownClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()

		return resp.StatusCode
	}

	padded := "jit=" + reportSecret + "\ninstalled=google-chrome 1" +
		strings.Repeat(" ", maxGuestReportBytes) + "\nfailed=google-chrome\n"
	if status := post(padded); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("a padded report was answered %d, want %d", status, http.StatusRequestEntityTooLarge)
	}
	select {
	case got := <-report:
		t.Fatalf("a report past the bound was delivered (%d bytes)", len(got))
	default:
	}

	if status := post("jit=" + reportSecret + "\nprepared=0\n"); status != http.StatusNoContent {
		t.Fatalf("a report within the bound was answered %d", status)
	}
	select {
	case <-report:
	case <-time.After(5 * time.Second):
		t.Fatal("a report within the bound was not delivered")
	}
}

// A COMPLETION HOLDS ITS PROBE AND ITS IMPORT TO THE STORE IT IS BOUND TO (#2397): the image as published is
// imported, through the pull's own client, into the store the completion bound itself to, and the microVM that
// completes it boots its root from that store alone, so no client of the pull acts on another cluster.
func TestACompletionHoldsItsProbeAndItsImportToItsStore(t *testing.T) {
	store := &fakeCompletionStore{}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.publisher.store = completionStoreA

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	if len(run.backend.launched) != 1 || run.backend.launched[0].ExpectedStore != completionStoreA {
		t.Fatalf("the completion launched %+v, want one microVM held to %s", run.backend.launched, completionStoreA)
	}

	// EVERY STEP UNDER ITS CLIENT'S BINDING: the store's removal, selection and kernel read, and the provider's
	// cleanup of an earlier probe, its launch and its teardown.
	for _, step := range append(slices.Clone(store.bound), run.backend.bound...) {
		if !strings.HasSuffix(step, "@"+completionStoreA) {
			t.Errorf("the completion's %s ran unbound", step)
		}
	}

	if len(store.bound) == 0 || len(run.backend.bound) < 2 {
		t.Errorf("the completion asked its store %v and its provider %v, want both asked", store.bound,
			run.backend.bound)
	}

	run.fixture.publisher.mu.Lock()
	pinned, imported := slices.Clone(run.fixture.publisher.pinnedTo), slices.Clone(run.fixture.publisher.importedBound)
	run.fixture.publisher.mu.Unlock()

	if !slices.Equal(imported, []string{completionStoreA}) {
		t.Errorf("the completion root was imported bound to %v, want the completion's store alone", imported)
	}

	// THE PULL BOUND THROUGH ITS PUBLISHER FIRST, AND ITS IMPORT HELD TO THAT STORE.
	if !slices.Equal(pinned, []string{"", completionStoreA}) {
		t.Errorf("the pull's client was bound %v, want bound first and then held to %s", pinned, completionStoreA)
	}
}

// A COMPLETION WHOSE PULL'S CLIENT IS IN ANOTHER STORE TOUCHES NOTHING (#2397): bound through the pull's
// publisher, the completion's own client in another store is refused before its leftovers are removed or a root is
// chosen, whether a verified generation would boot it or the image as published would be imported for it.
func TestACompletionWhosePullIsElsewhereImportsNothing(t *testing.T) {
	for name, store := range map[string]*fakeCompletionStore{
		"the image as published": {},
		"a verified generation":  {verified: ceph.Generation{Name: "g20260901000000"}, found: true},
	} {
		t.Run(name, func(t *testing.T) { completionElsewhere(t, store) })
	}
}

func completionElsewhere(t *testing.T, store *fakeCompletionStore) {
	t.Helper()

	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.publisher.store = "ceph:b/billet-cache"

	if err := run.pull(t); err == nil {
		t.Fatal("a pull whose client is in another store than its completion's imported")
	}

	run.fixture.publisher.mu.Lock()
	seen := len(run.fixture.publisher.seen)
	run.fixture.publisher.mu.Unlock()

	if seen != 0 || len(run.backend.launched) != 0 || len(store.removed) != 0 {
		t.Errorf("the refused completion imported %d, launched %d and removed %v, want nothing", seen,
			len(run.backend.launched), store.removed)
	}
}

// A COMPLETION WHOSE PROVIDER IS IN ANOTHER STORE CLEANS UP AND LAUNCHES NOTHING (#2397), though every other client
// is in the completion's own.
func TestACompletionWhoseProviderIsElsewhereTouchesNoProbe(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.publisher.store = completionStoreA
	run.backend.store = "ceph:b/billet-cache"

	if err := run.pull(t); !errors.Is(err, errStoreNotHeld) {
		t.Fatalf("a completion whose provider is in another store answered %v, want it refused as not held", err)
	}

	if len(run.backend.bound) != 0 || len(run.backend.launched) != 0 {
		t.Errorf("the refused completion asked its provider %v and launched %d, want nothing", run.backend.bound,
			len(run.backend.launched))
	}
}

// A COMPLETION ON A VERIFIED GENERATION READS ITS KERNEL UNDER THE SAME BINDING (#2397), every step in its order.
func TestACompletionOnAVerifiedGenerationIsBoundAtEveryStep(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.publisher.store = completionStoreA

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	at := "@" + completionStoreA
	if want := []string{"remove" + at, "newest" + at, "kernel" + at}; !slices.Equal(store.bound, want) {
		t.Errorf("the completion asked its store %v, want %v", store.bound, want)
	}

	if want := []string{"destroy" + at, "launch" + at, "destroy" + at}; !slices.Equal(run.backend.bound, want) {
		t.Errorf("the completion asked its provider %v, want %v", run.backend.bound, want)
	}
}

// A PULL WHOSE KERNEL GOES ELSEWHERE THAN THE NODE LAUNCHES FROM (#2476) completes with a kernel it installed there: its
// microVM launches from that directory, and a verified generation that records no kernel, which would boot with the
// node's configured one, is passed over for the image as published.
func TestAPullWithItsKernelElsewhereCompletesWithIt(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.kernelDir = filepath.Join(t.TempDir(), "elsewhere")

	there := false
	run.backend.onLaunch = func() {
		there = regularFileExists(filepath.Join(run.fixture.kernelDir, kernelFileName(run.fixture.manifest)))
	}

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	if run.providerKernels != run.fixture.kernelDir {
		t.Errorf("the completion launches with kernels from %q, want the pull's own %q", run.providerKernels,
			run.fixture.kernelDir)
	}

	if len(run.backend.launched) != 1 || !run.backend.launched[0].CompletionRoot {
		t.Fatalf("launched %+v, want one microVM on the image as published", run.backend.launched)
	}

	if !there {
		t.Error("the kernel was not where the microVM launched from when it launched")
	}

	if root := run.fixture.publisher.seen[0]; root.kernel != kernelFileName(run.fixture.manifest) {
		t.Errorf("the image as published names the kernel %q, want the one this pull installed", root.kernel)
	}
}

// ONE WHOSE KERNEL IS ALREADY THERE is booted, and nothing is imported to complete from.
func TestAPullWithItsKernelElsewhereBootsAGenerationPairedWithOneThere(t *testing.T) {
	store := &fakeCompletionStore{verified: ceph.Generation{Name: "g20260901000000"}, found: true,
		kernel: "vmlinux-6.1.140-aaaaaaaaaaaa"}
	run := newCompletionPull(t, "google-chrome", completionReportFor("installed=google-chrome 155.0.8059.84"), store)
	run.fixture.kernelDir = filepath.Join(t.TempDir(), "elsewhere")

	if err := os.MkdirAll(run.fixture.kernelDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(run.fixture.kernelDir, store.kernel), []byte("a kernel"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run.pull(t); err != nil {
		t.Fatalf("images pull: %v", err)
	}

	if len(run.backend.launched) != 1 || run.backend.launched[0].CompletionRoot ||
		run.backend.launched[0].Image != "ubuntu-2404-x64@g20260901000000" || run.fixture.publisher.calls() != 1 {
		t.Fatalf("launched %+v after %d imports, want the verified generation and the completed image's import alone",
			run.backend.launched, run.fixture.publisher.calls())
	}
}
