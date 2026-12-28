package images

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/imagesource"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/runnerrelease"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// fakeRefreshStore answers with one newest generation, or none, and its
// components record, or none.
type fakeRefreshStore struct {
	newest     ceph.Generation
	found      bool
	components *ceph.GenerationComponents
	// store is the store this client binds a refresh to (#2397), none when empty, and reads the store each read
	// of it ran bound to, when kept.
	store string
	reads *[]string
	// owed answers what the node owes a verification, nothing when nil.
	owed func(contract, node string) (ceph.Generation, bool)
	// debts is where a verification it is owed is forgotten, nowhere when nil.
	debts *fakeDebts
	// runner is the runner version every generation records, none when empty.
	runner string
}

func (s fakeRefreshStore) Probing(ctx context.Context, image, generation string) (ceph.Probed, error) {
	s.read(ctx)

	return ceph.Probed{Image: image, Generation: generation, Snapshot: probedSnapshot}, nil
}

func (s fakeRefreshStore) ForgiveVerification(ctx context.Context, probed ceph.Probed) error {
	s.read(ctx)

	if s.debts == nil {
		return errors.New("nothing here is owed a verification")
	}

	recordHolds.Lock()
	held := recordHolds.n
	recordHolds.Unlock()

	if held == 0 {
		return errors.New("the publish lock this takes is recorded nowhere")
	}

	return s.debts.ForgiveVerification(ctx, probed)
}

func (s fakeRefreshStore) RunnerVersion(ctx context.Context, _ string) (string, bool, error) {
	s.read(ctx)

	return s.runner, s.runner != "", nil
}

func (s fakeRefreshStore) OwedVerification(ctx context.Context, _, contract, node string,
) (ceph.Generation, bool, error) {
	s.read(ctx)

	if s.owed == nil {
		return ceph.Generation{}, false, nil
	}

	owed, found := s.owed(contract, node)

	return owed, found, nil
}

// refreshPin marks a context a fakeRefreshStore bound, by the client, which is its record of reads.
type refreshPin struct{ client *[]string }

func (s fakeRefreshStore) read(ctx context.Context) {
	if s.reads == nil {
		return
	}

	bound := ""
	if store, ok := ctx.Value(refreshPin{s.reads}).(string); ok {
		bound = store
	}

	*s.reads = append(*s.reads, bound)
}

// PinStore binds a refresh to the store this fake is in, where it is in one.
func (s fakeRefreshStore) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if expected != "" && expected != s.store {
		return ctx, "", errors.New("the store is " + s.store + ", not " + expected)
	}

	return context.WithValue(ctx, refreshPin{s.reads}, s.store), s.store, nil
}

func (s fakeRefreshStore) NewestGeneration(ctx context.Context, _ string) (ceph.Generation, bool, error) {
	s.read(ctx)

	return s.newest, s.found, nil
}

func (s fakeRefreshStore) Components(ctx context.Context, _, _ string) (ceph.GenerationComponents, bool, error) {
	s.read(ctx)

	if s.components == nil {
		return ceph.GenerationComponents{}, false, nil
	}

	return *s.components, true, nil
}

// THE SAME IMAGE IS PULLED AGAIN WHEN ITS NEWEST GENERATION IS NOT WHAT THIS
// DEPLOYMENT ACCEPTS, though nothing newer is published: a component accepted
// since, a completion that failed and left the image as published newest, or an
// acceptance withdrawn.
func TestARefreshPullsAgainWhenTheNewestGenerationIsNotWhatIsAccepted(t *testing.T) {
	for name, tc := range map[string]struct {
		accept  string
		record  ceph.GenerationComponents
		due     bool
		because string
	}{
		"a component accepted since": {"google-chrome",
			ceph.GenerationComponents{LeftOut: []string{"google-chrome"}}, true,
			"lacks google-chrome, which this deployment accepts"},
		"an acceptance withdrawn": {"",
			ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
				Installed: map[string]string{"google-chrome": "155"}}, true,
			"carries google-chrome, which this deployment no longer accepts"},
		"completed as accepted": {"google-chrome",
			ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
				Installed: map[string]string{"google-chrome": "155"}}, false, "after the channel's image"},
		"left out and not accepted": {"",
			ceph.GenerationComponents{LeftOut: []string{"google-chrome"}}, false, "after the channel's image"},
	} {
		t.Run(name, func(t *testing.T) {
			record := tc.record
			store := fakeRefreshStore{newest: newer, found: true, components: &record}
			var accepted []config.ImageComponent
			if tc.accept != "" {
				accepted = []config.ImageComponent{config.ImageComponent(tc.accept)}
			}

			due, why, err := refreshDue(t.Context(), store, "ubuntu-2404-x64", refreshManifest(channelBuilt), accepted)
			if err != nil {
				t.Fatal(err)
			}
			if due != tc.due || !strings.Contains(why, tc.because) {
				t.Fatalf("due = %v (%s), want %v because %q", due, why, tc.due, tc.because)
			}
		})
	}
}

// refreshRun stages the seams a refresh runs through and records what it did.
type refreshRun struct {
	pulled   []string
	reaped   []string
	pullErr  error
	manifest *imagesource.Manifest
	// bound is the store each pull and reap was handed bound to (#2397).
	bound []string
}

// refreshManifest is a channel image this build can import, built at builtAt.
func refreshManifest(builtAt time.Time) *imagesource.Manifest {
	return &imagesource.Manifest{
		Schema:        imagesource.SchemaV1,
		GuestContract: firecracker.GuestContract,
		Arch:          hostArch(),
		RunnerVersion: fixtureRunner,
		BuiltAt:       builtAt,
		Rootfs:        imagesource.Asset{Name: "rootfs.img", SHA256: strings.Repeat("a", 64), Size: 1},
		Kernel: imagesource.Asset{Name: "vmlinux-billet", SHA256: strings.Repeat("b", 64), Size: 1,
			Version: "6.1.155"},
	}
}

// leavingOut turns a manifest into a schema 3 image that leaves components out.
func leavingOut(m *imagesource.Manifest) {
	m.Schema = imagesource.SchemaV3
	m.RootfsMultipart = &imagesource.Multipart{
		Name: m.Rootfs.Name, SHA256: m.Rootfs.SHA256, Size: m.Rootfs.Size,
		Parts: []imagesource.Asset{{Name: m.Rootfs.Name + ".000", SHA256: m.Rootfs.SHA256,
			Size: m.Rootfs.Size}},
	}
	m.Rootfs = imagesource.Asset{}
	m.CompletionContract = imagesource.CompletionContractV1
	m.Components = []imagesource.Component{{Name: "google-chrome", Space: 600 << 20}}
}

// underAnotherContract makes an image's completer speak a contract this build
// cannot run.
func underAnotherContract(m *imagesource.Manifest) { m.CompletionContract = "999" }

// AN IMAGE THIS BUILD CANNOT COMPLETE IS REFUSED BY THE REFRESH, once and by name,
// and nothing is pulled.
func TestARefreshRefusesAnImageThisBuildCannotComplete(t *testing.T) {
	cfgPath := firecrackerRefreshConfig(t, "")
	run := stageRefresh(t, fakeRefreshStore{}, time.Now().UTC().Truncate(time.Second))
	leavingOut(run.manifest)
	underAnotherContract(run.manifest)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", cfgPath})
	if err == nil || !strings.Contains(err.Error(), "the channel's image cannot be imported by "+
		"this billet") || !strings.Contains(err.Error(), "leaves out google-chrome") {
		t.Fatalf("got %v, want the refresh to refuse the image as one it cannot complete", err)
	}
	if len(run.pulled) != 0 {
		t.Fatalf("the refresh pulled %v", run.pulled)
	}
}

// firecrackerRefreshConfig writes a config for a firecracker node with one tier
// naming one image, and returns its path.
func firecrackerRefreshConfig(t *testing.T, automatic string) string {
	t.Helper()

	body := strings.Replace(firecrackerNodeConfig, "node:", automatic+"node:", 1)

	serverDir, nodeDir := t.TempDir(), t.TempDir()
	body = strings.Replace(body, "state_dir: /var/lib/billet/server", "state_dir: "+serverDir, 1)
	body = strings.Replace(body, "state_dir: /var/lib/billet/node", "state_dir: "+nodeDir, 1)
	recordSilentControlPlane(t, serverDir, nodeDir)

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	return path
}

// firecrackerNodeConfig is the smallest firecracker node config the refresh
// accepts: a loopback control plane beside it, one tier naming @verified.
const firecrackerNodeConfig = `
server:
  listen: 127.0.0.1:7717
  state_dir: /var/lib/billet/server
  max_vcpu: 8
  max_memory: 32GiB
github:
  org: acme
  app_id: 1
  installation_id: 2
  private_key_path: /etc/billet/app-private-key.pem
node:
  name: epyc-1
  server_addr: 127.0.0.1:7717
  provider: firecracker
  state_dir: /var/lib/billet/node
  firecracker:
    kernel_image: /var/lib/billet/kernels/vmlinux
    bridge: billet0
  ceph:
    image_pool: billet-images
    cache_pool: billet-cache
tiers:
  - label: small
    provider: firecracker
    vcpu: 2
    memory: 4GiB
    image: ubuntu-2404-x64@verified
`

func stageRefresh(t *testing.T, store fakeRefreshStore, builtAt time.Time) *refreshRun {
	t.Helper()

	run := &refreshRun{manifest: refreshManifest(builtAt)}

	restoreStore, restoreFetch, restorePull, restoreReap :=
		openRefreshStore, fetchImageManifest, refreshPull, refreshReap

	t.Cleanup(func() {
		openRefreshStore, fetchImageManifest, refreshPull, refreshReap =
			restoreStore, restoreFetch, restorePull, restoreReap
	})

	openRefreshStore = func(*config.Config) (refreshStore, error) { return store, nil }
	fetchImageManifest = func(context.Context, cli.Env, *config.Config) (*imagesource.Manifest, error) {
		return run.manifest, nil
	}
	refreshPull = func(ctx context.Context, _ cli.Env, _, image string) error {
		run.pulled = append(run.pulled, image)
		run.bound = append(run.bound, boundStoreOf(ctx))

		return run.pullErr
	}
	refreshReap = func(ctx context.Context, _ cli.Env, _, image string, keep int) error {
		run.reaped = append(run.reaped, image)
		run.bound = append(run.bound, boundStoreOf(ctx))

		if keep != 3 {
			t.Errorf("reap asked to keep %d, want 3", keep)
		}

		return nil
	}

	return run
}

var (
	channelBuilt = time.Date(2026, 9, 1, 4, 17, 0, 0, time.UTC)
	older        = ceph.Generation{Name: "g20260825120000", Built: channelBuilt.Add(-7 * 24 * time.Hour)}
	newer        = ceph.Generation{Name: "g20260902120000", Built: channelBuilt.Add(32 * time.Hour)}
)

// A CHANNEL THAT CANNOT BE SERVED IS ASKED AGAIN MINUTES LATER, since the next run is a day away; one
// that answered is not, nor is one a person asked about.
func TestARefreshAsksAgainForAChannelThatCouldNotBeServed(t *testing.T) {
	down := fmt.Errorf("%w: 503", imagesource.ErrUnavailable)

	for name, tc := range map[string]struct {
		answers []error // one per ask, the last for every one after it
		args    []string
		stop    time.Duration // when the refresh is told to stop, never when zero
		asked   int
		took    time.Duration
		pulled  bool
		wantErr error
	}{
		"served at once":           {answers: []error{nil}, asked: 1, pulled: true},
		"served the second time":   {answers: []error{down, nil}, asked: 2, took: 5 * time.Minute, pulled: true},
		"served the third time":    {answers: []error{down, down, nil}, asked: 3, took: 20 * time.Minute, pulled: true},
		"never served":             {answers: []error{down}, asked: 3, took: 20 * time.Minute, wantErr: down},
		"answered with no release": {answers: []error{imagesource.ErrNotFound}, asked: 1, wantErr: imagesource.ErrNotFound},
		"then no release":          {answers: []error{down, imagesource.ErrNotFound}, asked: 2, took: 5 * time.Minute, wantErr: imagesource.ErrNotFound},
		"a dry run":                {answers: []error{down}, args: []string{"--dry-run"}, asked: 1, wantErr: down},
		"stopped while it waits":   {answers: []error{down}, stop: time.Minute, asked: 1, took: time.Minute, wantErr: down},
	} {
		t.Run(name, func(t *testing.T) {
			run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)
			cfgPath := firecrackerRefreshConfig(t, "")

			asked := 0
			fetchImageManifest = func(context.Context, cli.Env, *config.Config) (*imagesource.Manifest, error) {
				asked++

				if err := tc.answers[min(asked, len(tc.answers))-1]; err != nil {
					return nil, err
				}

				return run.manifest, nil
			}

			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.stop > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.stop)
					defer cancel()
				}

				began := time.Now()
				err := cmdImagesRefresh(ctx, processEnv(), append([]string{"--config", cfgPath}, tc.args...))

				if !errors.Is(err, tc.wantErr) {
					t.Errorf("the refresh answered %v, want %v", err, tc.wantErr)
				}
				if took := time.Since(began); asked != tc.asked || took != tc.took {
					t.Errorf("it asked %d times over %s, want %d over %s", asked, took, tc.asked, tc.took)
				}
			})

			if (len(run.pulled) > 0) != tc.pulled {
				t.Errorf("it pulled %v, want a pull: %v", run.pulled, tc.pulled)
			}
		})
	}
}

// scripted answers each request with the status its path's last element is given, 503 when it has none.
type scripted struct {
	statuses map[string]int
	asked    int
}

func (s *scripted) RoundTrip(req *http.Request) (*http.Response, error) {
	s.asked++

	code, ok := s.statuses[filepath.Base(req.URL.Path)]
	if !ok {
		code = http.StatusServiceUnavailable
	}

	return &http.Response{StatusCode: code, Status: strconv.Itoa(code), Body: http.NoBody, Request: req}, nil
}

// THE REAL LOOKUP'S FAILURE REACHES THE WAIT as what it was, from the channel and from a manifest: a lookup
// that lost it on the way would end a refresh at its first try.
func TestARefreshWaitsOnWhatTheRealLookupSays(t *testing.T) {
	const mirror = "images:\n  source: https://mirror.test/images\n  signing_identity: https://example.test/publish\n" +
		"  signing_issuer: https://issuer.example.test\n"

	// A MACHINE WHOSE MANIFEST HAS A NAME OF ITS OWN, so a mirror has one to fall back from.
	standOn(t, "aarch64")
	own, _ := imagesource.ManifestNamesFor("aarch64")

	for name, tc := range map[string]struct {
		images   string
		statuses map[string]int
		asked    int
		waited   bool
	}{
		"a channel that answers 503":  {asked: 9, waited: true},
		"a channel that answers 429":  {statuses: map[string]int{"current.json": 429}, asked: 9, waited: true},
		"a channel that is not there": {statuses: map[string]int{"current.json": 404}, asked: 1},
		"a mirror's manifest at 503":  {images: mirror, asked: 9, waited: true},
		"a mirror with none of its own, and then a 503": {images: mirror, statuses: map[string]int{own: 404},
			asked: 12, waited: true},
		"a mirror with neither": {images: mirror,
			statuses: map[string]int{own: 404, imagesource.ManifestName: 404}, asked: 2},
	} {
		t.Run(name, func(t *testing.T) {
			lookup := fetchImageManifest
			stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)
			fetchImageManifest = lookup

			source := &scripted{statuses: tc.statuses}
			was := imageHTTP
			imageHTTP = &http.Client{Transport: source}
			t.Cleanup(func() { imageHTTP = was })

			cfgPath := firecrackerRefreshConfig(t, tc.images)

			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				if err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", cfgPath}); err == nil {
					t.Error("the refresh passed over a source that served nothing")
				} else if errors.Is(err, imagesource.ErrUnavailable) != tc.waited {
					t.Errorf("the refresh answered %v; a source that could not serve it: want %v", err, tc.waited)
				}

				if waited := time.Since(began) >= 20*time.Minute; source.asked != tc.asked || waited != tc.waited {
					t.Errorf("it asked %d times and waited %v, want %d and %v", source.asked, waited, tc.asked, tc.waited)
				}
			})
		})
	}
}

// A REFRESH'S LAST LINE NAMES THE IMAGE THAT FAILED AND WHY, though the next one's pull went well after it:
// it is what a failed unit's journal ends with.
func TestARefreshEndsByNamingTheImageThatFailed(t *testing.T) {
	const failed, fine = "ubuntu-2404-x64", "ubuntu-2604-x64"

	notSigned := errors.New("the guest-image channel is not authentic")

	for _, backend := range []string{"firecracker", "docker"} {
		t.Run(backend, func(t *testing.T) {
			var pulled []string

			pull := func(_ context.Context, _ cli.Env, _, image string) error {
				if pulled = append(pulled, image); image == failed {
					return notSigned
				}

				return nil
			}

			var cfgPath string

			if backend == "docker" {
				d := newDockerPull(t, "")
				m := refreshManifest(channelBuilt)
				leavingOut(m)
				useDockerRefresh(t, m)
				refreshDockerPull = pull
				cfgPath = d.fixture.cfgPath
			} else {
				stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)
				refreshPull = pull
				cfgPath = firecrackerRefreshConfig(t, "")
			}

			addSecondTier(t, cfgPath, failed, fine)

			var out strings.Builder

			env := processEnv()
			env.Stdout, env.Stderr = &out, &out

			tree := func(*cli.Lifecycle) []cli.Command { return []cli.Command{{Name: "images", Run: Run}} }
			if code := cli.Main([]string{"images", "refresh", "--config", cfgPath, "--keep", "0"}, env, tree,
				func(int) {}); code != 1 {
				t.Errorf("the refresh ended %d, want 1", code)
			}

			if !slices.Equal(pulled, []string{failed, fine}) {
				t.Fatalf("it pulled %v, want the one that fails and then the other\n%s", pulled, out.String())
			}

			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			if last := lines[len(lines)-1]; !strings.Contains(last, "refresh "+failed+":") ||
				!strings.Contains(last, notSigned.Error()) {
				t.Errorf("its last line is %q, want the image that failed and why", last)
			}
		})
	}
}

// addSecondTier writes the config's one tier again under another label, booting another image.
func addSecondTier(t *testing.T, cfgPath, image, other string) {
	t.Helper()

	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	before, tier, ok := strings.Cut(string(body), "\ntiers:\n")

	// THE TIER ENDS AT THE NEXT BLOCK, or with the file.
	after := ""
	if i := strings.Index(tier, "\nimages:"); i >= 0 {
		tier, after = tier[:i+1], tier[i+1:]
	}

	if !ok || strings.Count(tier, "- label: ") != 1 || !strings.Contains(tier, image+"@verified") {
		t.Fatalf("the config does not hold one tier of %s:\n%s", image, body)
	}

	second := strings.Replace(tier, "- label: ", "- label: second-", 1)
	second = strings.Replace(second, image+"@verified", other+"@verified", 1)

	if err := os.WriteFile(cfgPath, []byte(before+"\ntiers:\n"+tier+second+after), 0o600); err != nil {
		t.Fatal(err)
	}
}

// endedUnseen is a context that has ended and whose end a select did not choose.
type endedUnseen struct{ context.Context }

func (endedUnseen) Done() <-chan struct{} { return nil }
func (endedUnseen) Err() error            { return context.Canceled }

// A REFRESH STOPPED AS ITS WAIT ENDS says what failed, and does not ask again under an ended context.
func TestARefreshStoppedAsItsWaitEndsKeepsWhatFailed(t *testing.T) {
	stageRefresh(t, fakeRefreshStore{}, channelBuilt)

	asked := 0
	fetchImageManifest = func(context.Context, cli.Env, *config.Config) (*imagesource.Manifest, error) {
		asked++

		return nil, imagesource.ErrUnavailable
	}

	synctest.Test(t, func(t *testing.T) {
		_, err := awaitImageManifest(endedUnseen{t.Context()}, processEnv(), nil, false)
		if !errors.Is(err, imagesource.ErrUnavailable) || asked != 1 {
			t.Errorf("it asked %d times and answered %v, want once and what failed", asked, err)
		}
	})
}

// A GENERATION OLDER THAN THE CHANNEL'S BUILD IS REFRESHED, THEN REAPED. A
// generation is named for the moment it was imported, which is after the build
// it came from, so the comparison is the whole decision.
func TestARefreshPullsWhenTheChannelIsNewerThanWhatIsImported(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, "")})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.pulled) != 1 || run.pulled[0] != "ubuntu-2404-x64" {
		t.Errorf("pulled %v, want the bare image name once", run.pulled)
	}

	if len(run.reaped) != 1 || run.reaped[0] != "ubuntu-2404-x64" {
		t.Errorf("reaped %v, want the image once after its pull", run.reaped)
	}
}

// A GENERATION IMPORTED AFTER THE CHANNEL'S BUILD IS UP TO DATE, and nothing is
// pulled or reaped — the same image must never be imported twice.
func TestARefreshDoesNothingWhenTheImportedGenerationIsNewer(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{newest: newer, found: true}, channelBuilt)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, "")})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.pulled) != 0 || len(run.reaped) != 0 {
		t.Errorf("pulled %v and reaped %v for an image already newer than the channel",
			run.pulled, run.reaped)
	}
}

// NO GENERATION AT ALL IS A PULL. A fresh node has nothing to boot until one is
// imported, and the channel is where it comes from.
func TestARefreshPullsWhenNothingIsImported(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{}, channelBuilt)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, "")})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.pulled) != 1 {
		t.Errorf("pulled %v, want one pull for a node with no generation", run.pulled)
	}
}

// A FAILED PULL REAPS NOTHING, and is reported. Reaping after a pull that left
// nothing new would be a cleanup nobody asked for on a day something went wrong.
func TestAFailedPullIsReportedAndReapsNothing(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)
	run.pullErr = errors.New("the channel expired")

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, "")})
	if err == nil || !strings.Contains(err.Error(), "the channel expired") {
		t.Fatalf("a failed pull was not reported: %v", err)
	}

	if len(run.reaped) != 0 {
		t.Errorf("reaped %v after a failed pull", run.reaped)
	}
}

// `automatic: false` LEAVES IMAGES TO AN OPERATOR: nothing is fetched, nothing
// is pulled, and the exit is clean because a timer exiting red on every healthy
// opted-out host is noise.
func TestARefreshDoesNothingWhenAutomaticUpdatesAreOff(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config",
		firecrackerRefreshConfig(t, "release:\n  automatic: false\n")})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.pulled) != 0 {
		t.Errorf("pulled %v with automatic updates off", run.pulled)
	}
}

// A DRY RUN DECIDES AND DOES NOTHING.
func TestARefreshDryRunPullsNothing(t *testing.T) {
	run := stageRefresh(t, fakeRefreshStore{newest: older, found: true}, channelBuilt)

	err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, ""),
		"--dry-run"})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.pulled) != 0 || len(run.reaped) != 0 {
		t.Errorf("a dry run pulled %v and reaped %v", run.pulled, run.reaped)
	}
}

// A HOST WITH NO NODE HAS NOTHING TO REFRESH, AND SAYS SO WITH EXIT 0. The package
// enables the timer on every host and the Mac installs the agent beside every
// server, so this runs daily on control-plane-only hosts; an error there is a red
// unit on every healthy one.
func TestARefreshOnAHostWithNoNodeHasNothingToDo(t *testing.T) {
	head, _, _ := strings.Cut(firecrackerNodeConfig, "node:")
	_, tiers, _ := strings.Cut(firecrackerNodeConfig, "tiers:")
	body := head + "tiers:" + tiers

	path := filepath.Join(t.TempDir(), "billet.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", path}); err != nil {
		t.Fatalf("a control-plane-only host was refused: %v", err)
	}
}

// A REFRESH IS ONE CLUSTER'S FROM WHAT IS DUE TO WHAT IS REAPED (#2397): its pull and its reap are handed the
// binding its store took, which every client they open is held to.
func TestARefreshIsBoundFromWhatIsDueToWhatIsReaped(t *testing.T) {
	var reads []string

	run := stageRefresh(t, fakeRefreshStore{newest: newer, found: true, store: "ceph:a/billet-cache", reads: &reads,
		components: &ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
			Installed: map[string]string{"google-chrome": "155"}}}, channelBuilt)

	if err := cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", firecrackerRefreshConfig(t, "")}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(run.bound) != 2 || run.bound[0] != "ceph:a/billet-cache" || run.bound[1] != "ceph:a/billet-cache" {
		t.Errorf("the refresh's pull and reap were handed bound to %v, want both to its store", run.bound)
	}

	// AND WHAT DECIDED IT WAS DUE: what is owed, the newest generation, and the components it was completed with.
	if len(reads) != 3 || slices.ContainsFunc(reads, func(s string) bool { return s != "ceph:a/billet-cache" }) {
		t.Errorf("what was due was read bound to %q, want every read to its store", reads)
	}
}

// A GENERATION A REFRESH IMPORTED AND COULD NOT VERIFY IS VERIFIED BY THE NEXT (#2416), and not
// pulled again. The first refresh runs the real pull, whose verification cannot read its store.
func TestTheNextRefreshVerifiesWhatAnInterruptedOneImported(t *testing.T) {
	fixture := newPullFixture(t)
	usePullSeams(t, fixture.publisher, durablefile.Installer{}, currentRunner)
	fixture.configureKernelDir(t)

	reader, verify := openComponentsReader, refreshVerify
	t.Cleanup(func() { openComponentsReader, refreshVerify = reader, verify })

	unread := errors.New("the monitors could not be read")
	openComponentsReader = func(*config.Config) (componentsReader, error) { return nil, unread }

	imported := ceph.Generation{Name: "g20260902120000", Built: channelBuilt.Add(32 * time.Hour)}
	verified := []string{}
	owedBy := func() string {
		if len(fixture.publisher.seen) == 0 || len(verified) != 0 {
			return ""
		}

		return fixture.publisher.seen[0].owedBy
	}

	cfg, err := config.Load(fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	refresh := func(newest ceph.Generation) (*refreshRun, error) {
		run := stageRefresh(t, fakeRefreshStore{newest: newest, found: true,
			owed: func(contract, node string) (ceph.Generation, bool) {
				return imported, contract == firecracker.GuestContract && node == cfg.Node.Name && node == owedBy()
			}}, channelBuilt)
		refreshPull = func(ctx context.Context, env cli.Env, cfgPath, image string) error {
			run.pulled = append(run.pulled, image)

			return cmdImagesPull(ctx, env, []string{"--config", cfgPath, "--from", fixture.from,
				"--staging-dir", fixture.staging, "--skip-signature-verification", "--verify", image})
		}
		refreshVerify = func(_ context.Context, _ cli.Env, _, exact, _ string) error {
			verified = append(verified, exact)

			return nil
		}

		return run, cmdImagesRefresh(t.Context(), processEnv(), []string{"--config", fixture.cfgPath})
	}

	if run, err := refresh(older); !errors.Is(err, unread) || len(run.pulled) != 1 ||
		len(fixture.publisher.seen) != 1 || len(verified) != 0 {
		t.Fatalf("the first refresh answered %v, pulled %v, imported %d and verified %v; want one import and no verdict",
			err, run.pulled, len(fixture.publisher.seen), verified)
	}

	for range 2 {
		run, err := refresh(imported)
		if err != nil || len(run.pulled) != 0 || !slices.Equal(verified, []string{"ubuntu-2404-x64@" + imported.Name}) {
			t.Fatalf("a later refresh answered %v, pulled %v and verified %v; want what was imported verified once",
				err, run.pulled, verified)
		}
	}
}

// A PULL ASKED FOR NO VERIFICATION OWES NONE: an operator who left it unverified meant to.
func TestAPullWithoutAVerificationOwesNone(t *testing.T) {
	fixture := newPullFixture(t)
	usePullSeams(t, fixture.publisher, durablefile.Installer{}, currentRunner)

	if err := fixture.pull(t); err != nil {
		t.Fatal(err)
	}

	if len(fixture.publisher.seen) != 1 || fixture.publisher.seen[0].owedBy != "" {
		t.Errorf("imported %+v, want one generation owed nothing", fixture.publisher.seen)
	}
}

// WHAT IS OWED IS LEFT ALONE where it cannot be paid: a dry run, a generation a pull is about to
// replace for its components, and another verification at work here; a verification that failed is
// the refresh's failure, and the channel is still followed.
func TestWhatIsOwedAVerificationThatIsNotPaid(t *testing.T) {
	verify := refreshVerify
	t.Cleanup(func() { refreshVerify = verify })

	broken, unread := errors.New("it did not boot"), errors.New("the channel could not be read")

	// CANCELLED AS GITHUB ANSWERS THAT A RUNNER EXPIRED, which stands all the same.
	var cancel context.CancelFunc

	useFreshness(t, func(_ context.Context, _ *http.Client, version string) (runnerrelease.Freshness, error) {
		fresh := runnerrelease.Freshness{Installed: version, InstalledKnown: true, HistoryComplete: true, Latest: version}
		if version == "2.300.0" {
			cancel()

			fresh.Latest, fresh.FirstNewer = "2.336.0", "2.336.0"
			fresh.FirstNewerPublished = time.Now().Add(-90 * 24 * time.Hour)
		}

		return fresh, nil
	})

	for name, tc := range map[string]struct {
		args     []string
		lacks    bool
		expired  bool
		channel  error
		answer   error
		newest   ceph.Generation
		want     error
		verified int
		pulled   int
		forgot   bool
	}{
		"a dry run":            {args: []string{"--dry-run"}, newest: newer},
		"what a pull replaces": {lacks: true, newest: newer, pulled: 1},
		"another verification": {answer: errProbeLockContended, newest: newer, verified: 1},
		"an expired runner":    {expired: true, newest: newer, forgot: true},
		"a dry run, expired":   {args: []string{"--dry-run"}, expired: true, newest: newer},
		"a channel for others": {channel: imagesource.ErrNoImageForMachine, newest: older, verified: 1},
		"a channel not read":   {channel: unread, newest: older, want: unread, verified: 1},
		"one that failed":      {answer: broken, newest: older, want: broken, verified: 1, pulled: 1},
	} {
		t.Run(name, func(t *testing.T) {
			store := fakeRefreshStore{newest: tc.newest, found: true,
				owed: func(string, string) (ceph.Generation, bool) { return tc.newest, true }, debts: &fakeDebts{}}
			if tc.lacks {
				store.components = &ceph.GenerationComponents{LeftOut: []string{"google-chrome"},
					Installed: map[string]string{"google-chrome": "155"}}
			}

			store.runner = "2.336.0"
			if tc.expired {
				store.runner = "2.300.0"
			}

			run := stageRefresh(t, store, channelBuilt)
			if tc.channel != nil {
				fetchImageManifest = func(context.Context, cli.Env, *config.Config) (*imagesource.Manifest, error) {
					return nil, tc.channel
				}
			}

			var ctx context.Context

			ctx, cancel = context.WithCancel(t.Context())
			defer cancel()

			ran := 0
			refreshVerify = func(_ context.Context, _ cli.Env, _, _, owedBy string) error {
				ran++

				if owedBy == "" {
					t.Error("the verification was not said to be owed")
				}

				return tc.answer
			}

			err := cmdImagesRefresh(ctx, processEnv(),
				append([]string{"--config", firecrackerRefreshConfig(t, "")}, tc.args...))
			if !errors.Is(err, tc.want) || ran != tc.verified || len(run.pulled) != tc.pulled {
				t.Errorf("the refresh answered %v, verified %d times and pulled %v; want %v, %d and %d", err, ran,
					run.pulled, tc.want, tc.verified, tc.pulled)
			}

			var forgotten []string
			if tc.forgot {
				forgotten = []string{"ubuntu-2404-x64@" + tc.newest.Name}
			}

			if !slices.Equal(store.debts.forgiven, forgotten) {
				t.Errorf("the refresh forgot %v, want %v", store.debts.forgiven, forgotten)
			}
		})
	}
}

// probedSnapshot is the id fakeDebts reads every generation's snapshot as.
const probedSnapshot = 7

// fakeDebts records what it was asked to forget.
type fakeDebts struct {
	forgiven []string
	// withdrawal is what the latest unpromote of every generation recorded.
	withdrawal string
}

func (f *fakeDebts) Probing(_ context.Context, image, generation string) (ceph.Probed, error) {
	return ceph.Probed{Image: image, Generation: generation, Snapshot: probedSnapshot, Withdrawal: f.withdrawal}, nil
}

func (f *fakeDebts) ForgiveVerification(ctx context.Context, probed ceph.Probed) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	// THE READING ITSELF, or a name used again since would be settled (#2497).
	if probed.Snapshot != probedSnapshot {
		return fmt.Errorf("settled snapshot %d of %s, want the %d that was probed", probed.Snapshot, probed.Generation,
			probedSnapshot)
	}

	f.forgiven = append(f.forgiven, probed.Image+"@"+probed.Generation)

	return nil
}

// stageDebts answers for the store a verification reads its generation in and settles it in.
func stageDebts(t *testing.T, debts *fakeDebts) {
	t.Helper()

	open := openVerificationDebts
	t.Cleanup(func() { openVerificationDebts = open })
	openVerificationDebts = func(*config.Config) (verificationDebts, error) { return debts, nil }
}

// ONLY THE IMAGE'S OWN FAILURE SETTLES WHAT IT IS OWED (#2416), though its command was cancelled
// since: anything else leaves it for the next refresh.
func TestOnlyTheImagesOwnFailureSettlesItsVerification(t *testing.T) {
	const exact = "ubuntu-2404-x64@g20260902120000"

	probed := ceph.Probed{Image: "ubuntu-2404-x64", Generation: "g20260902120000", Snapshot: probedSnapshot}
	open := openVerificationDebts
	t.Cleanup(func() { openVerificationDebts = open })

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for name, tc := range map[string]struct {
		ctx     context.Context
		verdict error
		settles bool
	}{
		"the image failed":        {t.Context(), imageFailed(errors.New("silent")), true},
		"the lock was contended":  {t.Context(), errProbeLockContended, false},
		"cancelled since":         {canceled, errors.Join(imageFailed(errors.New("silent")), context.Canceled), true},
		"cancelled":               {canceled, context.Canceled, false},
		"its guest did not start": {t.Context(), imageFailed(errPerhapsHost), false},
	} {
		debts := &fakeDebts{}
		openVerificationDebts = func(*config.Config) (verificationDebts, error) { return debts, nil }

		if err := settleFailedVerification(tc.ctx, nil, probed, tc.verdict); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		if want := tc.settles; slices.Equal(debts.forgiven, []string{exact}) != want || (!want && len(debts.forgiven) != 0) {
			t.Errorf("%s: forgot %v, want settled = %v", name, debts.forgiven, want)
		}
	}
}

// A VERIFICATION WHOSE GUEST FAILED FORGETS WHAT WAS OWED, and nothing else does: one whose guest did not
// launch asks a host upgrade for a replacement and stays owed, and one whose chroot base went under it, or
// that was cancelled as it launched, says nothing of the image. Driven through the command.
func TestAFailedVerificationSettlesOnlyWhatItsOwnGuestSaid(t *testing.T) {
	const exact = "ubuntu-2404-x64@g20260902120000"

	listen, prov, debts, reader := listenGuestReport, newVerifyProvider, openVerificationDebts, openComponentsReader
	t.Cleanup(func() {
		listenGuestReport, newVerifyProvider, openVerificationDebts, openComponentsReader = listen, prov, debts, reader
	})

	listenGuestReport = func(context.Context, string, int, string, chan<- string,
	) (*http.Server, string, <-chan error, error) {
		return &http.Server{ReadHeaderTimeout: time.Second}, "127.0.0.1:7719", nil, nil
	}
	openComponentsReader = func(*config.Config) (componentsReader, error) { return fakeRefreshStore{}, nil }

	for name, tc := range map[string]struct{ launched, image, forgot bool }{
		"its guest never reported": {launched: true, image: true, forgot: true},
		"its guest did not launch": {image: true},
		"its chroot base went":     {},
		"cancelled as it launched": {},
	} {
		want := "the jailer was killed"
		ctx, cancel := context.WithCancel(t.Context())
		root := t.TempDir()
		base := filepath.Join(root, "jailer")

		body, err := os.ReadFile(firecrackerRefreshConfig(t, ""))
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(root, "billet.yaml")
		if err := os.WriteFile(path, []byte(strings.Replace(string(body), "  firecracker:\n",
			"  lock_dir: "+filepath.Join(root, "locks")+"\n  firecracker:\n    chroot_base: "+base+"\n", 1)), 0o600); err != nil {
			t.Fatal(err)
		}

		forgotten := &fakeDebts{}
		openVerificationDebts = func(*config.Config) (verificationDebts, error) { return forgotten, nil }
		backend := &completionBackend{t: t, launchErr: errors.New("the jailer was killed"),
			destroyTeardown: provider.TeardownStopped}
		if tc.launched {
			backend.launchErr, want = nil, "never reported back"
		}

		backend.onLaunch = func() {
			switch name {
			case "cancelled as it launched":
				cancel()
			case "its chroot base went":
				if err := os.RemoveAll(base); err != nil {
					t.Error(err)
				}
			}
		}
		newVerifyProvider = func(*config.Config, string, string) (provider.Provider, error) { return backend, nil }

		err = cmdImagesVerify(ctx, processEnv(), []string{"--config", path, "--wait", "1ms", exact})
		cancel()

		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: answered %v, want %q", name, err, want)
		}

		if errors.Is(err, errImageFailed) != tc.image || slices.Equal(forgotten.forgiven, []string{exact}) != tc.forgot {
			t.Errorf("%s: forgot %v on %v; want the image's failure %t, forgotten %t", name, forgotten.forgiven, err,
				tc.image, tc.forgot)
		}
	}
}

// configureKernelDir names the fixture's kernel directory in its configuration, which a pull with --verify boots from.
func (f *pullFixture) configureKernelDir(t *testing.T) {
	t.Helper()

	body, err := os.ReadFile(f.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f.cfgPath, []byte(strings.Replace(string(body), "  firecracker:\n",
		"  firecracker:\n    kernel_dir: "+f.kernelDir+"\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A PULL THAT CANNOT SAY WHICH NODE IS TO VERIFY ITS GENERATION IMPORTS NONE (#2416): its name is its
// certificate's, and one recorded without it would be owed by nobody.
func TestAPullThatCannotNameItsNodeImportsNothing(t *testing.T) {
	fixture := newPullFixture(t)
	usePullSeams(t, fixture.publisher, durablefile.Installer{}, currentRunner)
	fixture.configureKernelDir(t)

	body, err := os.ReadFile(fixture.cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	missing := filepath.Join(t.TempDir(), "node")
	wide := strings.Replace(string(body), "127.0.0.1:7717", "0.0.0.0:7717", 1)
	if err := os.WriteFile(fixture.cfgPath, []byte(strings.Replace(wide, "  name: epyc-1\n", "  tls:\n    cert: "+
		missing+".crt\n    key: "+missing+".key\n    ca: "+missing+".ca\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}

	err = cmdImagesPull(t.Context(), processEnv(), []string{"--config", fixture.cfgPath, "--from", fixture.from,
		"--staging-dir", fixture.staging, "--skip-signature-verification", "--verify",
		"ubuntu-2404-x64"})
	if err == nil || !strings.Contains(err.Error(), "which node is to verify it") || len(fixture.publisher.seen) != 0 {
		t.Errorf("the pull answered %v and imported %d, want it refused and nothing imported", err,
			len(fixture.publisher.seen))
	}
}

// A GUEST WHOSE ONLY FAULT IS A CONTAINER THAT NEEDS A REGISTRY may be a host's with no way to one, so it settles
// nothing (#2416); one with any other fault is the image's.
func TestAContainerThatNeedsARegistryIsPerhapsTheHosts(t *testing.T) {
	for name, tc := range map[string]struct {
		container, compose string
		perhaps, passes    bool
	}{
		"all well":             {container: "1", compose: "2.40.3", passes: true},
		"no container":         {container: "0", compose: "2.40.3", perhaps: true},
		"no container nor cli": {container: "0", compose: "docker: unknown command"},
	} {
		body := strings.Join([]string{
			"jit=probe-secret", "whoami=runner", "runner=2.336.0",
			"docker=29.1.3 storage=overlay2 cgroups=2",
			"buildx=github.com/docker/buildx v0.33.0 7f91f038ac14",
			"compose=" + tc.compose, "container=" + tc.container,
			"rootfs=" + strconv.FormatInt(int64(80*config.GiB), 10),
		}, "\n")
		report := make(chan string, 1)
		report <- body

		err := awaitGuestReport(t.Context(), processEnv(), report, nil, "ubuntu-2404-x64@g1", "probe-secret",
			80*config.GiB, time.Minute)
		if (err == nil) != tc.passes || errors.Is(err, errImageFailed) == tc.passes || errors.Is(err, errPerhapsHost) != tc.perhaps {
			t.Errorf("%s: answered %v; want it passed %t, perhaps the host's %t", name, err, tc.passes, tc.perhaps)
		}
	}
}

// A HOST UPGRADE BOOTS AN EXACT PIN A PERSON TOOK BACK, AND LEAVES IT TAKEN BACK (#2497). One nobody took back goes on
// to be recorded, which fails here, where there is no rbd, and one that does not boot is not compatible. One
// `@verified` was to resolve to is not booted at all once it is taken back, nor is one that is only owed.
func TestACompatibilityBootLeavesWhatWasUnpromotedUnpromoted(t *testing.T) {
	const image, gen, withdrawal = "ubuntu-2404-x64", "g20260902120000", "2026-12-23T00:00:00Z/a"

	prov, debts, reader := newVerifyProvider, openVerificationDebts, openComponentsReader
	t.Cleanup(func() { newVerifyProvider, openVerificationDebts, openComponentsReader = prov, debts, reader })
	t.Setenv("PATH", t.TempDir())

	openComponentsReader = func(*config.Config) (componentsReader, error) { return fakeRefreshStore{}, nil }

	compatible := func(ref string, floats bool) func(context.Context, cli.Env, string) error {
		return func(ctx context.Context, env cli.Env, cfgPath string) error {
			return checkImageCompatible(ctx, env, &fakeCompatibleStore{generation: gen, unverified: true, floats: floats},
				image+"@"+ref, compatibilityBoot(env, cfgPath, time.Minute))
		}
	}
	owed := func(ctx context.Context, env cli.Env, cfgPath string) error {
		return verifyOwed(ctx, env, cfgPath, image+"@"+gen, "epyc-1")
	}

	for name, tc := range map[string]struct {
		run        func(context.Context, cli.Env, string) error
		withdrawal string
		containers string
		boots      int
		want       string
	}{
		"a pin taken back":            {compatible(gen, false), withdrawal, "1", 1, ""},
		"a pin taken back that fails": {compatible(gen, false), withdrawal, "0", 1, "did not pass a compatibility boot"},
		"a pin nobody took back":      {compatible(gen, false), "", "1", 1, "rbd"},
		"@verified's, taken back":     {compatible(ceph.Verified, true), withdrawal, "1", 0, "was unpromoted"},
		"one only owed, taken back":   {owed, withdrawal, "1", 0, "was unpromoted"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()

			body, err := os.ReadFile(firecrackerRefreshConfig(t, ""))
			if err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(root, "billet.yaml")
			if err := os.WriteFile(path, []byte(strings.Replace(string(body), "  firecracker:\n", "  lock_dir: "+
				filepath.Join(root, "locks")+"\n  firecracker:\n    chroot_base: "+filepath.Join(root, "jailer")+"\n", 1)),
				0o600); err != nil {
				t.Fatal(err)
			}

			backend := &launchRecorder{report: strings.Join([]string{
				"jit=SECRET", "whoami=runner", "runner=2.336.0", "docker=29.1.3 storage=overlay2 cgroups=2",
				"buildx=github.com/docker/buildx v0.33.0 7f91f038ac14", "compose=2.40.3", "container=" + tc.containers,
				"rootfs=" + strconv.FormatInt(int64(200*config.GiB), 10),
			}, "\n")}
			fakeGuestListener(t, backend)
			newVerifyProvider = func(*config.Config, string, string) (provider.Provider, error) { return backend, nil }
			openVerificationDebts = func(*config.Config) (verificationDebts, error) {
				return &fakeDebts{withdrawal: tc.withdrawal}, nil
			}

			var out strings.Builder

			err = tc.run(t.Context(), cli.Env{Stdout: &out, Stderr: &out}, path)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("answered %v, want %q", err, tc.want)
			}

			if len(backend.launched) != tc.boots ||
				(tc.boots == 1 && backend.launched[0].Image != image+"@"+gen) {
				t.Errorf("booted %+v, want %d of %s", backend.launched, tc.boots, gen)
			}

			kept := strings.Contains(out.String(), "so its boot is not recorded")
			if kept != (tc.boots == 1 && tc.withdrawal != "") {
				t.Errorf("said the boot was not recorded: %t; it said %s", kept, out.String())
			}
		})
	}
}
