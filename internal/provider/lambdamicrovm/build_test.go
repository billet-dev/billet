package lambdamicrovm

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/microvmimage"
	"github.com/billet-dev/billet/internal/provider"
)

// fakeImages is Lambda's images as measured 2026-12-12: an image's first version is 1.0, and a
// create of a name already held is ConflictException, under its own token or any other, in flight
// or built; a version builds, then built or failed.
type fakeImages struct {
	mu       sync.Mutex
	byToken  map[string]string
	versions map[string]*fakeVersion
	fails    bool
	// loseCreate loses the next create's answer after it was made.
	loseCreate bool
	// beforeCreate is asked before a create, with its token.
	beforeCreate func(token string)
	order        *[]string
	inputs       []awsmicrovm.ImageInput
	// asked is every create, a replay's among them.
	asked []awsmicrovm.ImageInput
	// deleted marks every version deleted.
	deleted bool
	// deleteErr refuses the next delete; state answers every version in it once built; other
	// answers a create naming another image.
	deleteErr error
	state     awsmicrovm.ImageVersionState
	other     bool
	// readErr fails every read of a version.
	readErr error
	// tags are each image's, as created or planted; listErr fails a listing, and getImageErr an
	// image's read.
	tags        map[string]map[string]string
	listErr     error
	getImageErr map[string]error
	// noVersions answers every image naming no version; imageState answers an image in a state of
	// its own, whatever its version's; building keeps every version building.
	noVersions bool
	imageState map[string]awsmicrovm.ImageState
	building   bool
	// versionOf names an image's one version where it is not 1.0; artifactOf is each image's code
	// artifact's URI, as created or planted.
	versionOf  map[string]string
	artifactOf map[string]string
}

// version is arn's one version.
func (f *fakeImages) version(arn string) string {
	if v := f.versionOf[arn]; v != "" {
		return v
	}

	return "1.0"
}

type fakeVersion struct {
	state awsmicrovm.ImageVersionState
	reads int
}

func (f *fakeImages) CreateImage(_ context.Context, in awsmicrovm.ImageInput) (awsmicrovm.ImageVersion, error) {
	if f.beforeCreate != nil {
		f.beforeCreate(in.ClientToken)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.asked = append(f.asked, in)
	arn := "arn:aws:lambda:us-west-2:111122223333:microvm-image:" + in.Name

	if _, held := f.versions[arn]; held {
		return awsmicrovm.ImageVersion{}, awsmicrovm.ErrConflict
	}

	f.byToken[in.ClientToken] = arn
	f.versions[arn] = &fakeVersion{state: awsmicrovm.VersionPending}
	f.tags[arn] = in.Tags
	f.artifactOf[arn] = in.Artifact
	f.inputs = append(f.inputs, in)
	*f.order = append(*f.order, "create-image")

	if f.loseCreate {
		f.loseCreate = false

		return awsmicrovm.ImageVersion{}, errors.New("an answer lost on the way back")
	}

	if f.other {
		return awsmicrovm.ImageVersion{Image: arn + "-other", Version: "1.0"}, nil
	}

	return awsmicrovm.ImageVersion{Image: arn, Version: "1.0", State: awsmicrovm.VersionPending}, nil
}

// GetImageVersion answers a version building for its first two reads, then built, or failed.
func (f *fakeImages) GetImageVersion(_ context.Context, image, version string) (awsmicrovm.ImageVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.readErr != nil {
		return awsmicrovm.ImageVersion{}, f.readErr
	}

	v, ok := f.versions[image]
	if !ok || version != f.version(image) {
		return awsmicrovm.ImageVersion{}, awsmicrovm.ErrNotFound
	}

	if f.deleted {
		v.state = awsmicrovm.VersionDeleted
	}

	if f.building && (v.state == awsmicrovm.VersionPending || v.state == awsmicrovm.VersionInProgress) {
		v.state = awsmicrovm.VersionInProgress
	} else if v.state == awsmicrovm.VersionPending || v.state == awsmicrovm.VersionInProgress {
		v.reads++

		switch {
		case v.reads < 2:
			v.state = awsmicrovm.VersionInProgress
		case f.state != "":
			v.state = f.state
		case f.fails:
			v.state = awsmicrovm.VersionFailed
		default:
			v.state = awsmicrovm.VersionSuccessful
		}
	}

	return awsmicrovm.ImageVersion{Image: image, Version: version, State: v.state, Artifact: f.artifactOf[image]}, nil
}

func (f *fakeImages) DeleteImage(_ context.Context, image string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.deleteErr; err != nil {
		f.deleteErr = nil
		*f.order = append(*f.order, "delete-refused")

		return err
	}

	if v, ok := f.versions[image]; ok {
		v.state = awsmicrovm.VersionDeleted
	}

	*f.order = append(*f.order, "delete-image")

	return nil
}

// amd64Billet is an x86-64 Linux executable's header alone, which an image's context takes.
func amd64Billet() []byte {
	h := make([]byte, 64)
	copy(h, elf.ELFMAG)
	h[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	h[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	h[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(h[16:], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(h[18:], uint16(elf.EM_X86_64))
	binary.LittleEndian.PutUint32(h[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(h[52:], 64)
	binary.LittleEndian.PutUint16(h[58:], 64)

	return h
}

type buildRig struct {
	creator *countingCreator
	*rig
	images *fakeImages
	puts   map[string][]byte
	chrome bool
	putErr error
	billet []byte
	// loseAfterPut stores the next put and loses its answer; gets counts the reads back.
	loseAfterPut bool
	gets         int
}

func newBuildRig(t *testing.T) *buildRig {
	t.Helper()

	r := newRig(t)
	br := &buildRig{rig: r, puts: map[string][]byte{}, chrome: true, billet: amd64Billet()}
	br.images = &fakeImages{byToken: map[string]string{}, versions: map[string]*fakeVersion{}, order: &r.order,
		tags: map[string]map[string]string{}, getImageErr: map[string]error{}, artifactOf: map[string]string{}}
	r.l.images = br.images

	var mu sync.Mutex

	br.creator = &countingCreator{inner: br.images}

	r.p.cfg.Build = &BuildConfig{
		Deployment: "deployment-1", BaseImage: "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1",
		BuildRole: "arn:aws:iam::111122223333:role/billet-build", Bucket: "artifacts", Creator: br.creator,
		Put: func(_ context.Context, key string, body []byte) error {
			mu.Lock()
			defer mu.Unlock()

			if br.putErr != nil {
				return br.putErr
			}

			// THE BUCKET WRITES NO OBJECT OVER ANOTHER, as archivestore's If-None-Match does.
			if _, ok := br.puts[key]; ok {
				return ErrArtifactExists
			}

			br.puts[key] = body
			r.order = append(r.order, "put")

			if br.loseAfterPut {
				br.loseAfterPut = false

				return errors.New("an answer lost on the way back")
			}

			return nil
		},
		Get: func(_ context.Context, key string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()

			br.gets++

			body, ok := br.puts[key]
			if !ok {
				return nil, errors.New("no such object")
			}

			return body, nil
		},
		Billet:         func() ([]byte, error) { return br.billet, nil },
		ChromeAccepted: func() bool { return br.chrome },
	}

	return br
}

const testBuilder = "billet-0123456789abcdef0123456789abcdef"

func (br *buildRig) launchBuild(t *testing.T) (*provider.Instance, error) {
	t.Helper()

	return br.p.Launch(t.Context(), provider.Spec{Name: testBuilder, Workload: provider.WorkloadGoldenBuild,
		Trust: provider.TrustTrusted})
}

// A GOLDEN BUILD IS RECORDED BEFORE ITS IMAGE IS ASKED, ITS ARTIFACT PUT FIRST AND THE ONE ITS RECORD
// NAMES, AND ITS IMAGE ASKED WHOLE: billet's context, every capability, the image's hooks, 1 GB.
func TestAGoldenBuildIsRecordedBeforeItsImageIsAsked(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.beforeCreate = func(token string) {
		b, found, err := br.p.bs.get(testBuilder)
		if err != nil || !found || b.Token != token || !b.Put {
			t.Errorf("an image was asked before its build's record named its token and its put: %+v %v %v",
				b, found, err)
		}
	}

	inst, err := br.launchBuild(t)
	if err != nil || !inst.Running {
		t.Fatalf("a golden build: %+v %v", inst, err)
	}

	if got := strings.Join(br.order, " "); got != "put create-image" {
		t.Errorf("a golden build asked %q, want its artifact put, then its image", got)
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil {
		t.Fatal(err)
	}

	artifact := br.puts[b.ArtifactKey]
	if sum := sha256.Sum256(artifact); hex.EncodeToString(sum[:]) != b.ArtifactSHA {
		t.Error("the artifact put is not the one the build recorded")
	}

	zr, err := zip.NewReader(bytes.NewReader(artifact), int64(len(artifact)))
	if err != nil || len(zr.File) != 2 || zr.File[0].Name != "Dockerfile" {
		t.Fatalf("the artifact is not billet's image context: %v", err)
	}

	in := br.images.inputs[0]
	if in.BaseImage != "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-1" ||
		in.BuildRole != "arn:aws:iam::111122223333:role/billet-build" {
		t.Errorf("the image was asked of base %q and role %q", in.BaseImage, in.BuildRole)
	}

	// A BUILDING BUILD IS RUNNING AND LISTED, and asked again it asks nothing: on AWS's word, observed, so a
	// start asked again is answered started (#1403).
	if got, found, err := br.p.Find(t.Context(), testBuilder); err != nil || !found || !got.Running ||
		!got.RunningObserved {
		t.Errorf("a building build is found %+v %v %v, want running", got, found, err)
	}

	listed, err := br.p.List(t.Context())
	if err != nil || len(listed) != 1 || listed[0].Name != testBuilder {
		t.Errorf("a building build is listed as %v (%v)", listed, err)
	}

	if _, err := br.launchBuild(t); err != nil || len(br.images.asked) != 1 {
		t.Errorf("a build launched again asked %d creates (%v), want none more", len(br.images.asked), err)
	}

	if !in.AllCapabilities || in.MinimumMemoryMiB != 1024 || in.HooksPort != microvmimage.HooksPort ||
		in.RunTimeout != microvmimage.RunTimeout || in.ValidateTimeout != microvmimage.ValidateTimeout ||
		in.Artifact != "s3://artifacts/"+b.ArtifactKey || in.Name != testBuilder {
		t.Errorf("the image was asked as %+v", in)
	}
}

// A BUILD HOLDS ONCE ITS VERSION BUILT, IS CAPTURED AS THE EVIDENCE A SESSION'S RUN READS, AND ITS
// BUILDER'S END KEEPS THE IMAGE, WHICH IS THE GOLDEN.
func TestABuildIsCapturedAsTheEvidenceASessionRuns(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err == nil {
		t.Error("a build still building was captured")
	}

	hold, err := br.p.GoldenHold(t.Context(), testBuilder)
	if err != nil || hold.State != provider.HoldHeld {
		t.Fatalf("a built version's hold: %+v %v, want held", hold, err)
	}

	ev, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1")
	if err != nil {
		t.Fatal(err)
	}

	b, _, _ := br.p.bs.get(testBuilder) //nolint:errcheck // read above

	if ev.Disk != b.Image+"@1.0" || ev.Fingerprint != Fingerprint || ev.Record != b.ArtifactSHA ||
		ev.Builder != strings.TrimPrefix(testBuilder, "billet-") || ev.Scope != "app-1" ||
		ev.Deployment != "deployment-1" || ev.State == "" || ev.Memory != "1024MiB" {
		t.Errorf("the evidence: %+v", ev)
	}

	// THE PLANE FINGERPRINTS IT BY ITS EVIDENCE, and refuses evidence naming no image.
	if fp, err := br.p.GoldenFingerprint(t.Context(), "golden-1", ev); err != nil || fp != Fingerprint {
		t.Errorf("the golden's fingerprint: %q %v", fp, err)
	}

	if _, err := br.p.GoldenFingerprint(t.Context(), "golden-1", provider.SnapshotEvidence{Disk: "golden-1"}); err == nil {
		t.Error("evidence naming no image was fingerprinted")
	}

	// ANOTHER NODE OF THE REGION FETCHES IT ONCE ITS VERSION BUILT, and a gone one is absent.
	if err := br.p.ShareGolden(t.Context(), "golden-1", ev); err != nil {
		t.Errorf("share: %v", err)
	}

	if err := br.p.FetchGolden(t.Context(), "golden-1", ev); err != nil {
		t.Errorf("a built golden's fetch: %v", err)
	}

	gone := ev
	gone.Disk = b.Image + "-gone@1.0"

	if err := br.p.FetchGolden(t.Context(), "golden-1", gone); !errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("a gone golden's fetch: %v, want absent", err)
	}

	other := ev
	other.Fingerprint = "firecracker/x86_64"

	if err := br.p.FetchGolden(t.Context(), "golden-1", other); err == nil || errors.Is(err, provider.ErrGoldenAbsent) {
		t.Errorf("another backend's golden's fetch: %v, want refused", err)
	}

	if !strings.Contains(br.images.inputs[0].Description, "deployment-1") {
		t.Errorf("the image's description %q names no deployment", br.images.inputs[0].Description)
	}

	// A SESSION'S RUN READS IT.
	if image, version, err := snapshotOf(ev.Disk); err != nil || image != b.Image || version != "1.0" {
		t.Errorf("the evidence's disk is no image a run reads: %q %q %v", image, version, err)
	}

	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("the builder's end: %v %v", td, err)
	}

	if len(br.order) != 0 {
		t.Errorf("the builder's end asked %v, want the golden's image kept", br.order)
	}

	if _, found, err := br.p.Find(t.Context(), testBuilder); found || err != nil {
		t.Errorf("a settled builder: %v %v, want absent", found, err)
	}
}

// A BUILD THAT FAILED IS UNFIT, ITS IMAGE DELETED AT ITS END; ONE STILL BUILDING IS NEVER STOPPED.
func TestAFailedBuildIsUnfitAndOneBuildingIsNeverStopped(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.fails = true

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if td, err := br.p.Destroy(t.Context(), testBuilder); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a build still building, destroyed: %v %v, want requested", td, err)
	}

	hold, err := br.p.GoldenHold(t.Context(), testBuilder)
	if err != nil || hold.State != provider.HoldUnfit {
		t.Fatalf("a failed version's hold: %+v %v, want unfit", hold, err)
	}

	inst, found, err := br.p.Find(t.Context(), testBuilder)
	if err != nil || !found || !inst.Ended {
		t.Fatalf("a failed build: %+v %v %v, want there and ended", inst, found, err)
	}

	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("a failed build's end: %v %v", td, err)
	}

	if got := strings.Join(br.order, " "); got != "delete-image" {
		t.Errorf("a failed build's end asked %q, want its image deleted", got)
	}
}

// A LOST ANSWER IS ASKED AGAIN WITH ITS TOKEN, and its one image is the build's.
func TestALostBuildAnswerIsAskedAgainWithItsToken(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.loseCreate = true
	br.images.building = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose answer was lost answered started")
	}

	// ASKED AND RESUMABLE: the node finds it running, on the build's own record, observed (#1403), and asks
	// its hold, never its launch again.
	inst, found, err := br.p.Find(t.Context(), testBuilder)
	if err != nil || !found || !inst.Running || !inst.RunningObserved {
		t.Fatalf("a build whose answer was lost: %+v %v %v, want there and running", inst, found, err)
	}

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil || hold.State != provider.HoldNotYet {
		t.Fatalf("its hold: %+v %v, want not yet, its image asked again", hold, err)
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image == "" {
		t.Fatalf("the hold's answer was not recorded: %+v %v", b, err)
	}

	if n, asked := len(br.images.inputs), len(br.images.asked); n != 1 || asked != 2 {
		t.Errorf("%d images made in %d creates, want one in two", n, asked)
	}
}

// AN ARTIFACT PUT IS NEVER PUT AGAIN, whatever the billet is since: its image may already read it.
func TestAnArtifactPutIsNeverPutAgain(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.loseCreate = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose answer was lost answered started")
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil {
		t.Fatal(err)
	}

	recorded := b.ArtifactSHA
	br.billet = append(amd64Billet(), 0)

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	if b, _, err = br.p.bs.get(testBuilder); err != nil || b.ArtifactSHA != recorded {
		t.Fatalf("the build's artifact was recorded again: %+v %v", b, err)
	}

	if got := strings.Count(strings.Join(br.order, " "), "put"); got != 1 {
		t.Errorf("the artifact was put %d times, want once", got)
	}
}

// A RECORD NAMING AN IMAGE IT NEVER PUT THE ARTIFACT OF IS NOT ONE BILLET WROTE.
func TestARecordNamingAnImageItNeverPutIsRefused(t *testing.T) {
	t.Parallel()

	token, err := newToken()
	if err != nil {
		t.Fatal(err)
	}

	b := build{
		Schema: recordSchema, Name: testBuilder, Token: token, Deployment: "d",
		BaseImage: "base", BuildRole: "role", Bucket: "bucket", ArtifactKey: "key", MemoryMiB: 1024,
		ArtifactSHA: strings.Repeat("0", 64), Put: true, Image: "image", Version: "1.0",
	}
	if err := b.check(); err != nil {
		t.Fatalf("a whole record: %v", err)
	}

	b.Ended, b.Built = awsmicrovm.VersionSuccessful, true
	if err := b.check(); err != nil {
		t.Fatalf("a record ended built: %v", err)
	}

	b.Ended, b.Built = awsmicrovm.VersionPending, false
	if err := b.check(); err == nil {
		t.Error("a record ended as no build ends was taken")
	}

	b.Ended, b.Built = "", true
	if err := b.check(); err == nil {
		t.Error("a record built and never ended was taken")
	}

	b.Ended, b.Built = awsmicrovm.VersionSuccessful, false
	if err := b.check(); err == nil {
		t.Error("a record ended built and not marked built was taken")
	}

	b.Built = false

	b.Ended = ""
	b.Put = false

	if err := b.check(); err == nil {
		t.Error("a record naming an image it never put was taken")
	}

	b.Put, b.Image, b.Version, b.Ended = true, "", "", awsmicrovm.VersionFailed
	if err := b.check(); err == nil {
		t.Error("a record ended with no image was taken")
	}
}

// A BUILD IS REFUSED BEFORE ANYTHING IS ASKED: an application's, one without Chrome accepted, and
// one on a node configured for none.
func TestABuildIsRefusedBeforeAnythingIsAsked(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]func(br *buildRig, spec *provider.Spec){
		"an application's":    func(_ *buildRig, s *provider.Spec) { s.Application = &provider.GoldenApplication{} },
		"chrome not accepted": func(br *buildRig, _ *provider.Spec) { br.chrome = false },
		"no build configured": func(br *buildRig, _ *provider.Spec) { br.p.cfg.Build = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			br := newBuildRig(t)
			spec := provider.Spec{Name: testBuilder, Workload: provider.WorkloadGoldenBuild, Trust: provider.TrustTrusted}
			set(br, &spec)

			if _, err := br.p.Launch(t.Context(), spec); err == nil {
				t.Fatalf("%s was launched", name)
			}

			if len(br.order) != 0 {
				t.Errorf("%s asked %v", name, br.order)
			}

			if _, found, err := br.p.bs.get(testBuilder); found || err != nil {
				t.Errorf("%s left a record: %v", name, err)
			}
		})
	}
}

// A BUILD WHOSE ARTIFACT WAS NEVER PUT ASKED LAMBDA NOTHING, and its end forgets it asking nothing.
func TestABuildNeverPutEndsAskingNothing(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.putErr = errors.New("the bucket refused")

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose artifact was refused started")
	}

	// ITS LAUNCH STARTED NOTHING, which the node reads as absence.
	if _, found, err := br.p.Find(t.Context(), testBuilder); found || err != nil {
		t.Fatalf("a build whose put failed is found %v %v, want absent", found, err)
	}

	// A RECORD A CRASH LEFT BEFORE ITS PUT is forgotten by its end, asking nothing.
	br.putErr = nil

	if _, err := br.p.newBuild(provider.Spec{Name: testBuilder}); err != nil {
		t.Fatal(err)
	}

	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("a build never put, destroyed: %v %v, want stopped", td, err)
	}

	if len(br.order) != 0 || len(br.images.asked) != 0 {
		t.Errorf("a build never put asked %v and %d creates at its end", br.order, len(br.images.asked))
	}

	if _, found, err := br.p.Find(t.Context(), testBuilder); found || err != nil {
		t.Errorf("a settled build: %v %v, want absent", found, err)
	}
}

// A BILLET REPLACED BEFORE ITS ARTIFACT WAS PUT IS THE NEXT ARTIFACT, its digest recorded again; once
// put, the bucket's bytes are the record's.
func TestABilletReplacedBeforeItsPutIsTheNextArtifact(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.putErr = errors.New("the bucket refused")

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose artifact was refused started")
	}

	br.putErr = nil
	br.billet = append(amd64Billet(), 0)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatalf("a build retried with a new billet: %v", err)
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil {
		t.Fatal(err)
	}

	if sum := sha256.Sum256(br.puts[b.ArtifactKey]); hex.EncodeToString(sum[:]) != b.ArtifactSHA {
		t.Error("the artifact put is not the one the build recorded")
	}
}

// AN ANSWER LOST IS ASKED AGAIN AT THE BUILD'S END, under its token and the request its record holds
// whatever the node's configuration says since, and the image it names is judged.
func TestABuildsEndAsksItsLostAnswerAgainAsRecorded(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.loseCreate = true
	br.images.building = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose answer was lost answered started")
	}

	br.p.cfg.Build.BaseImage = "arn:aws:lambda:us-west-2:aws:microvm-image:al2023-2"
	br.p.cfg.Build.Bucket = "other"

	if td, err := br.p.Destroy(t.Context(), testBuilder); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a build whose image still builds, destroyed: %v %v, want requested", td, err)
	}

	if n := len(br.images.asked); n != 2 || !reflect.DeepEqual(br.images.asked[1], br.images.asked[0]) {
		t.Fatalf("its end asked %d creates, want the one replayed as first asked: %+v", n, br.images.asked)
	}

	if len(br.images.inputs) != 1 {
		t.Errorf("%d images made, want one", len(br.images.inputs))
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil || b.Image == "" {
		t.Fatalf("the replay's answer was not recorded: %+v %v", b, err)
	}
}

// A VERSION AWS SAYS IS DELETED IS GONE, and its build's end settles.
func TestADeletedBuildSettles(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	br.images.deleted = true
	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("a deleted build's end: %v %v, want stopped", td, err)
	}

	if len(br.order) != 0 {
		t.Errorf("a deleted build's end asked %v", br.order)
	}
}

// A CAPTURE NEEDS NO BUILD CONFIGURATION: its evidence is its record's.
func TestACaptureIsItsRecordsWithoutConfiguration(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	br.p.cfg.Build = nil

	ev, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1")
	if err != nil || ev.Deployment != "deployment-1" {
		t.Errorf("a capture without a build configured: %+v %v", ev, err)
	}
}

// A PUT THAT LANDED BEFORE ITS RECORD COULD SAY SO IS TAKEN ON ITS BYTES READ BACK, and the build goes
// on; a key holding another artifact is refused, and nothing is asked of Lambda.
func TestAPutThatLandedIsTakenOnlyOnItsBytes(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.loseAfterPut = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose put's answer was lost answered started")
	}

	if _, err := br.launchBuild(t); err != nil {
		t.Fatalf("a build whose put landed, launched again: %v", err)
	}

	// THE SAME ARTIFACT UNDER THE SAME KEY, read back rather than put again.
	if br.gets != 1 {
		t.Errorf("the artifact was read back %d times, want once", br.gets)
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil || !b.Put || b.Image == "" || !strings.Contains(b.ArtifactKey, b.ArtifactSHA) {
		t.Fatalf("the build is recorded %+v %v, want put under the key naming its digest, and its image", b, err)
	}

	other := newBuildRig(t)
	other.loseAfterPut = true

	if _, err := other.launchBuild(t); err == nil {
		t.Fatal("a build whose put's answer was lost answered started")
	}

	if len(other.puts) != 1 {
		t.Fatalf("%d artifacts put, want the one whose answer was lost", len(other.puts))
	}

	for key := range other.puts {
		other.puts[key] = []byte("another artifact")
	}

	if _, err := other.launchBuild(t); err == nil {
		t.Fatal("a key holding another artifact was taken as the build's")
	}

	if len(other.images.asked) != 0 {
		t.Errorf("a build whose key holds another artifact asked %d images", len(other.images.asked))
	}
}

// AN IMAGE GOING WHILE ITS BUILD IS HELD IS UNFIT, never a build still to come.
func TestAnImageGoingIsUnfit(t *testing.T) {
	t.Parallel()

	for _, state := range []awsmicrovm.ImageVersionState{
		awsmicrovm.VersionDeleting, awsmicrovm.VersionDeleted, awsmicrovm.VersionDeleteFailed,
	} {
		br := newBuildRig(t)
		br.images.state = state

		if _, err := br.launchBuild(t); err != nil {
			t.Fatal(err)
		}

		var hold provider.GoldenHold

		for range 2 {
			var err error
			if hold, err = br.p.GoldenHold(t.Context(), testBuilder); err != nil {
				t.Fatal(err)
			}
		}

		if hold.State != provider.HoldUnfit {
			t.Errorf("a build whose image is %s holds %+v, want unfit", state, hold)
		}

		if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Ended != state {
			t.Errorf("a build whose hold read its image %s is recorded %+v %v, want it ended so", state, b, err)
		}

		// RECORDED OVER, IT IS ENDED TO FIND WITHOUT A READ, which would fail.
		br.images.mu.Lock()
		br.images.readErr = errors.New("throttled")
		br.images.mu.Unlock()

		if inst, found, err := br.p.Find(t.Context(), testBuilder); err != nil || !found || !inst.Ended {
			t.Errorf("a build recorded %s: %+v %v %v, want ended", state, inst, found, err)
		}
	}
}

// AN ANSWER NAMING ANOTHER IMAGE IS NEVER RECORDED, since a delete names the image the answer names.
func TestAnAnswerNamingAnotherImageIsRefused(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.other = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("an answer naming another image was taken")
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image != "" {
		t.Errorf("the build is recorded %+v %v, want no image", b, err)
	}
}

// A NAME IS A BUILD'S OR A SESSION'S, never both.
func TestANameIsABuildsOrASessions(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	spec := browserSpec(t, testBuilder, nil)
	if _, err := br.p.LaunchBrowser(t.Context(), spec, testGolden, testEvidence); err == nil {
		t.Error("a session was launched under a build's name")
	}

	session := newBuildRig(t)
	sspec := browserSpec(t, "billet-ws-name", nil)

	if _, err := session.launch(t, sspec); err != nil {
		t.Fatal(err)
	}

	if _, err := session.p.Launch(t.Context(), provider.Spec{Name: sspec.Name, Workload: provider.WorkloadGoldenBuild,
		Trust: provider.TrustTrusted}); err == nil {
		t.Error("a build was launched under a session's name")
	}
}

// A REQUEST LAMBDA'S CLIENT WOULD REFUSE IS NEVER RECORDED.
func TestARequestThatCouldNeverBeAskedIsNeverRecorded(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.p.cfg.Build.BuildRole = "not an arn"

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a request that could never be asked was launched")
	}

	if _, found, err := br.p.bs.get(testBuilder); found || err != nil {
		t.Errorf("it was recorded: %v %v", found, err)
	}
}

// A BROWSER GOLDEN'S CAPTURE, WHICH THE PLANE ASKS AFTER ITS LAUNCH AND NEVER ITS HOLD, RESUMES A BUILD
// WHOSE ANSWER WAS LOST, and captures it once built.
func TestACaptureResumesABuildWhoseAnswerWasLost(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.loseCreate = true
	br.images.building = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose answer was lost answered started")
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err == nil {
		t.Fatal("a build still building was captured")
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image == "" {
		t.Fatalf("the capture did not ask the build's image again: %+v %v", b, err)
	}

	br.images.building = false

	// THE FAKE'S VERSION BUILDS ON ITS FIRST READ AND HAS BUILT ON ITS SECOND.
	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err == nil {
		t.Error("a build still building was captured")
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err != nil {
		t.Errorf("a resumed build, built: %v", err)
	}

	if n := len(br.images.inputs); n != 1 {
		t.Errorf("%d images made, want one", n)
	}
}

// A FAILED BUILD'S IMAGE IS DELETED ONCE AT ITS END, AND LEFT TO THE RECLAIM IF THE DELETE IS REFUSED:
// it is storage, and the builder is released either way.
func TestAFailedBuildsImageIsDeletedOnceAndNeverHoldsItsBuilder(t *testing.T) {
	t.Parallel()

	for name, refused := range map[string]error{"deleted": nil, "refused": errors.New("throttled")} {
		br := newBuildRig(t)
		br.images.fails = true

		if _, err := br.launchBuild(t); err != nil {
			t.Fatal(err)
		}

		for range 2 {
			if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
				t.Fatal(err)
			}
		}

		br.images.deleteErr = refused
		br.order = nil

		if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
			t.Errorf("a failed build whose delete was %s: %v %v, want stopped", name, td, err)
		}

		if got := strings.Count(strings.Join(br.order, " "), "delete"); got != 1 {
			t.Errorf("a failed build whose delete was %s asked %v, want one delete", name, br.order)
		}

		if _, found, err := br.p.Find(t.Context(), testBuilder); found || err != nil {
			t.Errorf("a failed build whose delete was %s is found %v %v, want settled", name, found, err)
		}
	}
}

// A STATE BILLET DOES NOT KNOW IS NEVER SAID TO BE STILL BUILDING (#2435): the plane waits on a build
// under way without a warning, so could-not-tell is an error naming the state. The client refuses such a
// state first (awsmicrovm.ErrBadAnswer); this is the provider's own answer to one it is ever handed.
func TestAnUnknownBuildStateIsNotSaidToBeBuilding(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.state = "HELD_FOR_REVIEW"

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil || hold.State != provider.HoldNotYet {
		t.Fatalf("its first read, still building, answered %+v %v, want not yet", hold, err)
	}

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err == nil ||
		!strings.Contains(err.Error(), "HELD_FOR_REVIEW") {
		t.Errorf("a state billet does not know answered %+v %v, want an error naming it", hold, err)
	}
}

// AN IMAGE LAMBDA HAS NOT BEGUN IS STILL BUILDING, as one in progress is.
func TestAPendingImageIsSaidToBeBuilding(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.state = awsmicrovm.VersionPending

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	// Its first read is in progress, and every one after it pending.
	for read := range 3 {
		if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil || hold.State != provider.HoldNotYet {
			t.Errorf("read %d answered %+v %v, want not yet", read, hold, err)
		}
	}
}

// A BUILD ENDED IS RELEASED, ITS IMAGE NEVER DELETED BY ITS END unless it failed: an image going is the
// reclaim's, and one captured is the golden, whatever reads after the capture say.
func TestAnEndedBuildIsReleasedAndItsImageKept(t *testing.T) {
	t.Parallel()

	for _, state := range []awsmicrovm.ImageVersionState{
		awsmicrovm.VersionDeleting, awsmicrovm.VersionDeleted, awsmicrovm.VersionDeleteFailed,
	} {
		br := newBuildRig(t)
		br.images.state = state

		if _, err := br.launchBuild(t); err != nil {
			t.Fatal(err)
		}

		for range 2 {
			if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err == nil {
				t.Fatalf("a build whose image is %s was captured", state)
			}
		}

		if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Ended != state {
			t.Fatalf("a build whose capture read its image %s is recorded %+v %v, want it ended so", state, b, err)
		}

		br.order = nil

		if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
			t.Errorf("a build whose image is %s, destroyed: %v %v, want stopped", state, td, err)
		}

		if len(br.order) != 0 {
			t.Errorf("a build whose image is %s asked %v at its end, want nothing", state, br.order)
		}
	}

	// CAPTURED, ITS BUILD RECORDED BUILT: its end reads nothing, deletes nothing and is released.
	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err != nil {
		t.Fatal(err)
	}

	br.order = nil

	// RECORDED ENDED, IT IS JUDGED WITHOUT A READ: one that would fail holds nothing.
	br.images.mu.Lock()
	br.images.readErr = errors.New("throttled")
	br.images.mu.Unlock()

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Errorf("a captured build, destroyed: %v %v, want stopped", td, err)
	}

	if len(br.order) != 0 {
		t.Errorf("a captured build's end asked %v, want nothing", br.order)
	}
}

// A NOTFOUND IS NEVER A BUILD'S IMAGE GONE: after its build was seen built it is could-not-tell to Find,
// its hold and its capture, and its end, which reads nothing once the build is recorded ended,
// releases it; before, its end holds the builder.
func TestANotFoundIsNeverGone(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil || hold.State != provider.HoldHeld {
		t.Fatalf("a built version's hold: %+v %v", hold, err)
	}

	br.images.mu.Lock()
	clear(br.images.versions)
	br.images.mu.Unlock()

	if inst, found, err := br.p.Find(t.Context(), testBuilder); err != nil || !found || inst.Ended || inst.Running {
		t.Errorf("a build seen built, not found: %+v %v %v, want there, neither running nor ended", inst, found, err)
	}

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err == nil {
		t.Errorf("a build seen built, not found, holds %+v, want could-not-tell", hold)
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); !errors.Is(err, awsmicrovm.ErrNotFound) {
		t.Errorf("a build seen built, not found, captured: %v, want the read's could-not-tell", err)
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Ended != awsmicrovm.VersionSuccessful || !b.Built {
		t.Errorf("a build seen built, not found, is recorded %+v %v, want it as it was", b, err)
	}

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Errorf("a build seen built, not found, destroyed: %v %v, want stopped", td, err)
	}

	unseen := newBuildRig(t)

	if _, err := unseen.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	unseen.images.mu.Lock()
	clear(unseen.images.versions)
	unseen.images.mu.Unlock()

	if td, err := unseen.p.Destroy(t.Context(), testBuilder); err == nil || td != provider.TeardownRequested {
		t.Errorf("a build not found before it was seen ended, destroyed: %v %v, want requested", td, err)
	}
}

// A BUILD ONCE SEEN BUILT NEVER HAS ITS IMAGE DELETED BY ITS END, though a later read says FAILED: its
// image may be a published golden's.
func TestABuildSeenBuiltNeverHasItsImageDeleted(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatal(err)
	}

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err != nil {
		t.Fatal(err)
	}

	br.images.mu.Lock()
	for _, v := range br.images.versions {
		v.state = awsmicrovm.VersionFailed
	}
	br.images.mu.Unlock()

	if hold, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil || hold.State != provider.HoldUnfit {
		t.Fatalf("a captured build read failed holds %+v %v", hold, err)
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || !b.Built || b.Ended != awsmicrovm.VersionFailed {
		t.Fatalf("a captured build read failed is recorded %+v %v, want failed and built", b, err)
	}

	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("a captured build read failed, destroyed: %v %v, want stopped", td, err)
	}

	if len(br.order) != 0 {
		t.Errorf("a captured build read failed asked %v at its end, want nothing", br.order)
	}
}

// A CAPTURE READS ITS VERSION AGAIN EVERY TIME: a build recorded built whose image is now going is
// never captured.
func TestACaptureReadsItsVersionEveryTime(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
			t.Fatal(err)
		}
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Ended != awsmicrovm.VersionSuccessful {
		t.Fatalf("a built build is recorded %+v %v, want built", b, err)
	}

	br.images.mu.Lock()
	for _, v := range br.images.versions {
		v.state = awsmicrovm.VersionDeleting
	}
	br.images.mu.Unlock()

	if _, err := br.p.Capture(t.Context(), testBuilder, "golden-1", "app-1"); err == nil {
		t.Error("a build recorded built whose image is going was captured")
	}
}

// THE END'S OWN READ OF A FAILED VERSION DELETES ITS IMAGE ONCE, the way the plane ends a failed
// browser golden: it finds it ended and destroys it, never asking its hold.
func TestAnEndReadingFailedDeletesItsImageOnce(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.fails = true

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if td, err := br.p.Destroy(t.Context(), testBuilder); err == nil || td != provider.TeardownRequested {
		t.Fatalf("a build still building, destroyed: %v %v, want requested", td, err)
	}

	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err != nil || td != provider.TeardownStopped {
		t.Fatalf("a build its end reads failed: %v %v, want stopped", td, err)
	}

	if got := strings.Join(br.order, " "); got != "delete-image" {
		t.Errorf("a build its end read failed asked %q, want its image deleted once", got)
	}
}

// A CREATE'S ANSWER LOST IS ANSWERED BY THE IMAGE ITS NAME HOLDS, Lambda's answer to the same create
// asked again being a conflict: read by its ARN, its version its first while it builds, and taken
// only when it carries this deployment's owner tag.
func TestALostCreateIsAnsweredByTheImageItsNameHolds(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.loseCreate = true

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose answer was lost answered started")
	}

	if _, err := br.p.GoldenHold(t.Context(), testBuilder); err != nil {
		t.Fatalf("its hold, the create asked again: %v", err)
	}

	b, _, err := br.p.bs.get(testBuilder)
	if err != nil || b.Image != "arn:aws:lambda:us-west-2:111122223333:microvm-image:"+testBuilder || b.Version != "1.0" {
		t.Fatalf("the build is recorded %+v %v, want the image its name holds, version 1.0", b, err)
	}

	if len(br.images.inputs) != 1 {
		t.Errorf("%d images made, want one", len(br.images.inputs))
	}

	// ANOTHER DEPLOYMENT'S IMAGE UNDER THE NAME: never taken.
	other := newBuildRig(t)
	otherARN := other.images.plant(testBuilder, ownerTags("deployment-2"), awsmicrovm.VersionSuccessful)
	// ITS OWN ARTIFACT, so only its tag says it is another's.
	other.images.artifactOf[otherARN] = ownArtifact(t, other)

	if _, err := other.launchBuild(t); err == nil {
		t.Fatal("a build whose name another deployment's image holds was launched")
	}

	if b, _, err := other.p.bs.get(testBuilder); err != nil || b.Image != "" {
		t.Errorf("the build is recorded %+v %v, want no image", b, err)
	}

	// THE NAME'S IMAGE NOT FOUND ON ITS READ: could-not-tell, nothing recorded.
	gone := newBuildRig(t)
	arn := gone.images.plant(testBuilder, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	gone.images.getImageErr[arn] = awsmicrovm.ErrNotFound

	if _, err := gone.launchBuild(t); err == nil {
		t.Fatal("a build whose name's image was not found was launched")
	}

	if b, _, err := gone.p.bs.get(testBuilder); err != nil || b.Image != "" {
		t.Errorf("the build is recorded %+v %v, want no image", b, err)
	}
}

// A NAME WHOSE IMAGE BUILT IS ANSWERED BY ITS ACTIVE VERSION, and one that failed by its failed one.
func TestAConflictIsAnsweredByTheImagesLatestVersion(t *testing.T) {
	t.Parallel()

	for _, state := range []awsmicrovm.ImageVersionState{awsmicrovm.VersionSuccessful, awsmicrovm.VersionFailed} {
		br := newBuildRig(t)
		arn := br.images.plant(testBuilder, ownerTags("deployment-1"), state)
		br.images.artifactOf[arn] = ownArtifact(t, br)

		if _, err := br.launchBuild(t); err != nil {
			t.Fatalf("a build whose name's image is %s: %v", state, err)
		}

		if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image != arn || b.Version != "1.0" {
			t.Errorf("a build whose name's image is %s is recorded %+v %v", state, b, err)
		}
	}
}

// A CONFLICT IS ANSWERED BY THE VERSION THE IMAGE NAMES, read before it is taken: an image built under
// another version than 1.0 is recorded so, and a version its read does not find is never recorded.
func TestAConflictTakesTheVersionTheImageNamesOnceRead(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	arn := br.images.plant(testBuilder, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	br.images.versionOf = map[string]string{arn: "2.0"}
	br.images.artifactOf[arn] = ownArtifact(t, br)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Version != "2.0" {
		t.Errorf("a build whose name's image is at 2.0 is recorded %+v %v", b, err)
	}

	unread := newBuildRig(t)
	unreadARN := unread.images.plant(testBuilder, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	unread.images.artifactOf[unreadARN] = ownArtifact(t, unread)
	unread.images.readErr = errors.New("throttled")

	if _, err := unread.launchBuild(t); err == nil {
		t.Fatal("a build whose name's version could not be read was launched")
	}

	if b, _, err := unread.p.bs.get(testBuilder); err != nil || b.Image != "" {
		t.Errorf("the build is recorded %+v %v, want no image", b, err)
	}
}

// ownArtifact is the code artifact's URI a build of br's records, as a build would put it.
func ownArtifact(t *testing.T, br *buildRig) string {
	t.Helper()

	artifact, err := br.p.artifact()
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(artifact)

	return "s3://artifacts/" + artifactPrefix + "deployment-1/" + testBuilder + "/" + hex.EncodeToString(sum[:]) +
		".zip"
}

// AN IMAGE OF THE NAME BUILT FROM ANOTHER ARTIFACT IS NEVER THIS BUILD'S, whatever its tag: one an
// earlier record of the name made. Nothing is recorded, and nothing deleted.
func TestAnImageOfTheNameBuiltFromAnotherArtifactIsNeverAdopted(t *testing.T) {
	t.Parallel()

	// THE SAME BYTES UNDER ANOTHER DEPLOYMENT'S KEY are another artifact too: the key compared is
	// the whole one, its deployment's segment among it.
	other := newBuildRig(t)
	otherARN := other.images.plant(testBuilder, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	other.images.artifactOf[otherARN] = strings.Replace(ownArtifact(t, other), "/deployment-1/", "/deployment-2/", 1)

	if _, err := other.launchBuild(t); err == nil {
		t.Error("a build whose name holds an image of its bytes under another deployment's key was launched")
	}

	br := newBuildRig(t)
	arn := br.images.plant(testBuilder, ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	br.images.artifactOf[arn] = "s3://artifacts/" + artifactPrefix + "deployment-1/" + testBuilder + "/another.zip"

	if _, err := br.launchBuild(t); err == nil {
		t.Fatal("a build whose name holds an image of another artifact was launched")
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image != "" {
		t.Errorf("the build is recorded %+v %v, want no image", b, err)
	}

	// HELD FOR GOOD, which an operator ends: its end asks again and is refused again, deleting
	// nothing and keeping its record.
	br.order = nil

	if td, err := br.p.Destroy(t.Context(), testBuilder); err == nil || td != provider.TeardownRequested {
		t.Errorf("its end: %v %v, want requested", td, err)
	}

	if _, found, err := br.p.bs.get(testBuilder); !found || err != nil {
		t.Errorf("its record after its end: %v %v, want kept", found, err)
	}

	if len(br.order) != 0 {
		t.Errorf("its end asked %v, want nothing made or deleted", br.order)
	}
}

// A BASE IMAGE'S PARTITION IS ITS IMAGE'S: the ARN a conflict is read by is in it.
func TestAConflictReadsTheImageInItsBasesPartition(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.p.cfg.Build.BaseImage = "arn:aws-cn:lambda:us-west-2:aws:microvm-image:al2023-1"

	arn := "arn:aws-cn:lambda:us-west-2:111122223333:microvm-image:" + testBuilder
	br.images.mu.Lock()
	br.images.versions[arn] = &fakeVersion{state: awsmicrovm.VersionSuccessful}
	br.images.versions["arn:aws:lambda:us-west-2:111122223333:microvm-image:"+testBuilder] =
		&fakeVersion{state: awsmicrovm.VersionSuccessful}
	br.images.tags[arn] = ownerTags("deployment-1")
	br.images.artifactOf[arn] = ownArtifact(t, br)
	br.images.mu.Unlock()

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	if b, _, err := br.p.bs.get(testBuilder); err != nil || b.Image != arn {
		t.Errorf("the build is recorded %+v %v, want the image in its base's partition", b, err)
	}
}

// WHAT A NODE'S IAM GRANT IS SCOPED TO IS WHAT A BUILD MAKES: its image's name and its artifact's
// key are inside the patterns the grant names, its deployment's and no other's, and its tags are the
// owner tag alone, as the create's condition asks.
func TestABuildsImageAndArtifactAreWhatItsGrantNames(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	br.images.mu.Lock()
	in := br.images.inputs[0]
	br.images.mu.Unlock()

	// AN IAM PATTERN'S ONE WILDCARD MATCHES ANY RUN OF CHARACTERS, a slash among them.
	matches := func(pattern, s string) bool {
		return regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, ".*") + "$").MatchString(s)
	}

	if !matches(ImageNamePattern(), in.Name) {
		t.Errorf("the image %q is outside the grant's %q", in.Name, ImageNamePattern())
	}

	key, ok := strings.CutPrefix(in.Artifact, "s3://artifacts/")
	if !ok || !matches(ArtifactPattern("deployment-1"), key) {
		t.Errorf("the artifact %q is outside the grant's %q", in.Artifact, ArtifactPattern("deployment-1"))
	}

	if matches(ArtifactPattern("deployment-2"), key) {
		t.Errorf("the artifact %q is inside another deployment's grant", in.Artifact)
	}

	if len(in.Tags) != 1 || in.Tags[OwnerTagKey] != "deployment-1" {
		t.Errorf("the image is created with tags %v, want the owner tag alone", in.Tags)
	}
}

// countingCreator is the builder role's creator: it counts the creates asked of it, and answers
// as the fake Lambda does.
type countingCreator struct {
	inner   ImageCreator
	mu      sync.Mutex
	creates int
}

func (c *countingCreator) CreateImage(ctx context.Context, in awsmicrovm.ImageInput) (awsmicrovm.ImageVersion, error) {
	c.mu.Lock()
	c.creates++
	c.mu.Unlock()

	return c.inner.CreateImage(ctx, in)
}

// AN IMAGE IS CREATED AS THE BUILDER ROLE, NEVER AS THE NODE: the create goes through the build's
// creator, the node's own Lambda client being denied the egress an image's build needs.
func TestAnImageIsCreatedAsTheBuilderRole(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	br.creator.mu.Lock()
	creates := br.creator.creates
	br.creator.mu.Unlock()

	if creates != 1 {
		t.Errorf("the builder role was asked %d creates, want the build's one", creates)
	}
}

// A NODE THAT BUILDS GOLDENS WITH NO BUILDER ROLE IS REFUSED AT ITS START.
func TestANodeBuildingWithNoBuilderRoleIsRefused(t *testing.T) {
	t.Parallel()

	r := newRig(t)
	cfg := r.p.cfg
	cfg.Build = &BuildConfig{Deployment: "deployment-1"}

	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "builder role") {
		t.Errorf("New: %v, want a node building with no builder role refused", err)
	}
}

// A BUILD RECORD IS ONE DOCUMENT AND NOTHING AFTER IT, as a run record is: one followed by a stray
// closing delimiter is refused, never read as the build.
func TestABuildRecordIsOneDocument(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	path := br.p.bs.path(testBuilder)

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, append(body, ']'), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := br.p.bs.get(testBuilder); err == nil {
		t.Error("a build record with a stray closing delimiter after it was read")
	}
}

// A BUILD RECORD PAST ITS BOUND IS NEVER WRITTEN: its read would refuse it, and the build could never be
// ended; the record before it stays as it was.
func TestABuildRecordPastItsBoundIsNotWritten(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	before, found, err := br.p.bs.get(testBuilder)
	if err != nil || !found {
		t.Fatalf("the build's record: %v, %v", found, err)
	}

	large := *before
	large.BaseImage = strings.Repeat("a", maxRecord)

	if err := br.p.bs.put(&large); err == nil || !strings.Contains(err.Error(), "past its bound") {
		t.Errorf("a build record past its bound: %v, want refused for its bound", err)
	}

	after, found, err := br.p.bs.get(testBuilder)
	if err != nil || !found {
		t.Fatalf("the record before a refused write: %v, %v", found, err)
	}

	if a, b := mustJSON(t, after), mustJSON(t, before); !bytes.Equal(a, b) {
		t.Error("the record before a refused write changed")
	}
}

// mustJSON is v's encoding.
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()

	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}

	return b
}
