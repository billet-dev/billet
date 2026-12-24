package lambdamicrovm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/guesthold"
	"github.com/billet-dev/billet/internal/microvmimage"
	"github.com/billet-dev/billet/internal/provider"
)

// A browser golden on this backend is a Lambda MicroVM image of its own, built from billet's image
// context (microvmimage): its build is the image's first version, its hold that version's state, its
// capture the evidence naming it, which every session's run names (ADR-057).

// BuildConfig is what a golden build needs beside a run's.
type BuildConfig struct {
	// Deployment is the deployment its evidence names.
	Deployment string
	// BaseImage is AWS's managed base image's ARN, and BuildRole the role Lambda builds with.
	BaseImage, BuildRole string
	// Bucket is the code artifacts' S3 bucket. Put writes one there under key, never over
	// another, answering ErrArtifactExists for a key already written, and Get reads one back.
	Bucket string
	Put    func(ctx context.Context, key string, body []byte) error
	Get    func(ctx context.Context, key string) ([]byte, error)
	// Billet is the linux/amd64 billet the image runs, and ChromeAccepted the deployment's
	// acceptance of google-chrome, without which no image is built (#584).
	Billet         func() ([]byte, error)
	ChromeAccepted func() bool
	// Creator creates an image as the builder role, never as the node: an image's build has
	// Lambda's own egress, which the node's grant denies passing (measured 2026-12-12). Every other
	// image call is the node's own.
	Creator ImageCreator
	// Logs are the images' log groups (#2459), nil for a node that keeps none.
	Logs ImageLogs
}

// ImageLogs keeps an image's own log group, named by its image: made before its build, so the
// build role is granted no group it could make, and deleted with the image of a golden that built. A
// build is never held, nor failed, for its log.
type ImageLogs interface {
	Create(ctx context.Context, image string, tags map[string]string, days int) error
	Tail(ctx context.Context, image string, limit int) ([]byte, error)
	Delete(ctx context.Context, image string) error
}

// Creator is the build's image creator, nil for a node that builds none: what an assembly's
// test holds to the builder role.
func (p *Provider) Creator() ImageCreator {
	if p.cfg.Build == nil {
		return nil
	}

	return p.cfg.Build.Creator
}

// ImageCreator creates an image's first version; an awsmicrovm.Client acting as the builder role
// is one.
type ImageCreator interface {
	CreateImage(ctx context.Context, in awsmicrovm.ImageInput) (awsmicrovm.ImageVersion, error)
}

const (
	// buildMemoryMiB is a golden's MicroVMs' smallest baseline: 1 GB, the smallest that loaded a
	// script-heavy page in under ten seconds (ADR-057, measured).
	buildMemoryMiB = 1024
	// imageReady bounds the image's ready hook; its validate hook is microvmimage's.
	imageReady = 5 * time.Minute
	// logDays is how long an image's log is kept where nothing deletes it first.
	logDays = 7
	// logSettle is how long after a build is first seen failed its log is read: a refused
	// validation's last lines were readable 2.6 s after its version read failed (measured 2026-12-24).
	logSettle = 8 * time.Second
	// logCall and logRead bound what a build waits for its log group, and its answer for its log's end:
	// neither is worth holding a build or its end for.
	logCall = 10 * time.Second
	logRead = 15 * time.Second
	// artifactPrefix is where the code artifacts are in the bucket.
	artifactPrefix = ArtifactPrefix
)

// ArtifactPrefix is where a golden's code artifacts are in the bucket, each under its deployment
// and its builder's name.
const ArtifactPrefix = "billet-microvm-images/"

// ArtifactPattern is every code artifact of deployment's as an IAM resource matches it ("*" for
// every deployment's): what a node's grant puts and reads, so two deployments sharing a bucket never
// write each other's.
func ArtifactPattern(deployment string) string {
	return ArtifactPrefix + deployment + "/" + ImageNamePattern()
}

// artifactKey is b's code artifact's key, for the artifact whose SHA-256 is sum.
func artifactKey(b *build, sum string) string {
	return artifactPrefix + b.Deployment + "/" + b.Name + "/" + sum + ".zip"
}

// ErrArtifactExists is a code artifact's key already written, which a bucket that writes no object
// over another answers a put with.
var ErrArtifactExists = errors.New("lambdamicrovm: the code artifact's key is already written")

// build is what the node knows of one golden build, written before anything of it is asked and
// removed once the build is settled. It holds the image's request whole (its deployment, base,
// role and artifact's place), so a create asked again is the same request whatever the node's
// configuration says since, and the image a conflict names is proved built from this record's
// artifact bytes by its version's artifact.
type build struct {
	Schema     int    `json:"schema"`
	Name       string `json:"name"`
	Token      string `json:"token"`
	Deployment string `json:"deployment"`
	BaseImage  string `json:"base_image"`
	BuildRole  string `json:"build_role"`
	Bucket     string `json:"bucket"`
	MemoryMiB  int    `json:"memory_mib"`
	// ArtifactSHA is the artifact's digest and ArtifactKey the key it is put under, which names
	// the digest, both recorded before it is put; Put is true once it was, and only then is the
	// image asked for, so a build not put asked Lambda nothing.
	ArtifactSHA string `json:"artifact_sha256,omitempty"`
	ArtifactKey string `json:"artifact_key,omitempty"`
	Put         bool   `json:"put,omitempty"`
	// Image and Version are what Lambda answered, empty until it did.
	Image   string `json:"image,omitempty"`
	Version string `json:"version,omitempty"`
	// Ended is the state a path holding the name's lock last read the version in once it was no
	// longer building (SUCCESSFUL, FAILED, DELETING, DELETED or DELETE_FAILED): nothing of the build
	// runs and only its image's storage is left, so its end releases it without reading. Empty is a
	// build no such read has seen ended, whose end reads it, a NotFound holding it.
	Ended awsmicrovm.ImageVersionState `json:"ended,omitempty"`
	// Built is a version a locked read once saw SUCCESSFUL, for good: its image may be a golden's,
	// and the build never deletes it, whatever a later read says.
	Built bool `json:"built,omitempty"`
}

func (b *build) check() error {
	switch {
	case b.Schema != recordSchema:
		return fmt.Errorf("lambdamicrovm: a build record of schema %d, which this billet does not read", b.Schema)
	case b.Name == "" || !recordRe.MatchString(b.Name+".json"):
		return errNoName
	case !tokenRe.MatchString(b.Token):
		return errors.New("lambdamicrovm: a build record's token is not one billet made")
	case b.Deployment == "" || b.BaseImage == "" || b.BuildRole == "" || b.Bucket == "" || b.MemoryMiB < 512:
		return errors.New("lambdamicrovm: a build record names no build whole")
	case b.ArtifactSHA != "" && len(b.ArtifactSHA) != 64, (b.ArtifactSHA == "") != (b.ArtifactKey == ""),
		b.Put && b.ArtifactSHA == "":
		return errors.New("lambdamicrovm: a build record names no artifact it put")
	case (b.Image == "") != (b.Version == ""), b.Image != "" && !b.Put:
		return errors.New("lambdamicrovm: a build record names half an image")
	case b.Ended != "" && (!ended(b.Ended) || b.Image == ""), b.Built && b.Ended == "",
		b.Ended == awsmicrovm.VersionSuccessful && !b.Built:
		return errors.New("lambdamicrovm: a build record says it ended as no build ends")
	}

	return nil
}

// builds is the node's golden build records, one file a build.
type builds struct {
	dir    string
	opened func()
}

func (bs builds) path(name string) string { return filepath.Join(bs.dir, name+".json") }

func (bs builds) put(b *build) error {
	if err := b.check(); err != nil {
		return err
	}

	body, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: encode %s's build record: %w", b.Name, err)
	}

	// NEVER ONE ITS READ REFUSES, as a run record: a build whose record cannot be read back is never ended.
	if len(body) > maxRecord {
		return fmt.Errorf("lambdamicrovm: %s's build record is %d bytes, past its bound of %d", b.Name, len(body), maxRecord)
	}

	if err := records(bs).install(b.Name+".json", body); err != nil {
		return fmt.Errorf("lambdamicrovm: keep %s's build record: %w", b.Name, err)
	}

	return nil
}

// get reads name's build: found false only when no file is there in the directory this node made.
func (bs builds) get(name string) (*build, bool, error) {
	if !recordRe.MatchString(name + ".json") {
		return nil, false, fmt.Errorf("lambdamicrovm: %q names no instance billet makes", name)
	}

	f, found, err := records(bs).openFile(name + ".json")
	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's build record: %w", name, err)
	}

	if !found {
		return nil, false, nil
	}

	defer func() { _ = f.Close() }()

	body, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil || len(body) > maxRecord {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's build record: not whole", name)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	// ONE DOCUMENT AND NOTHING AFTER IT, as a run record is: More() passes a stray closing delimiter.
	var b build
	if err := dec.Decode(&b); err != nil || b.check() != nil || b.Name != name {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's build record is not one billet wrote", name)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's build record is not one billet wrote", name)
	}

	return &b, true, nil
}

func (bs builds) remove(name string) error {
	if err := records(bs).unlink(name + ".json"); err != nil {
		return fmt.Errorf("lambdamicrovm: remove %s's build record: %w", name, err)
	}

	return nil
}

func (bs builds) names() ([]string, error) {
	return records(bs).names()
}

// launchBuild starts spec's golden build: its record written before anything is asked, its
// artifact put, then its image's first version asked under the record's token. Asked again, a
// build is the one its record names, its image the one its name holds once Lambda says so.
func (p *Provider) launchBuild(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	if p.cfg.Build == nil {
		return nil, fmt.Errorf("lambdamicrovm: %s asks a golden build, and this node is configured for none", spec.Name)
	}

	if spec.Application != nil {
		return nil, fmt.Errorf("lambdamicrovm: %s asks an application's golden, and this backend builds a browser's alone",
			spec.Name)
	}

	unlock := p.lock(spec.Name)
	defer unlock()

	if _, run, err := p.rs.get(spec.Name); err != nil || run {
		return nil, errors.Join(err, fmt.Errorf("lambdamicrovm: %s names a session's run, never a build", spec.Name))
	}

	b, found, err := p.bs.get(spec.Name)
	if err != nil {
		return nil, err
	}

	if !found {
		if b, err = p.newBuild(spec); err != nil {
			return nil, err
		}
	}

	if b.Image == "" {
		if err := p.startBuild(ctx, b); err != nil {
			// A BUILD NOT PUT ASKED LAMBDA NOTHING, so it is forgotten and its launch started
			// nothing; one put is asked again by its capture or its hold, answered by the image its
			// name holds where Lambda says the name is held.
			if !b.Put {
				err = errors.Join(err, p.bs.remove(b.Name))
			}

			return nil, err
		}
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

// newBuild records spec's build before anything of it is asked: its token and its image's request.
func (p *Provider) newBuild(spec provider.Spec) (*build, error) {
	if !p.cfg.Build.ChromeAccepted() {
		return nil, microvmimage.ErrNoChrome
	}

	token, err := newToken()
	if err != nil {
		return nil, err
	}

	c := p.cfg.Build
	b := &build{
		Schema: recordSchema, Name: spec.Name, Token: token, Deployment: c.Deployment, BaseImage: c.BaseImage,
		BuildRole: c.BuildRole, Bucket: c.Bucket, MemoryMiB: buildMemoryMiB,
	}

	// A REQUEST LAMBDA'S CLIENT WOULD REFUSE IS NEVER RECORDED, since a record is asked again until
	// it is answered: its artifact's key as a digest's would name it.
	probe := *b
	probe.ArtifactKey = artifactKey(b, strings.Repeat("0", 64))

	if err := imageInput(&probe).Check(); err != nil {
		return nil, fmt.Errorf("lambdamicrovm: %s's image could never be asked: %w", spec.Name, err)
	}

	if err := p.bs.put(b); err != nil {
		return nil, err
	}

	return b, nil
}

// artifact is the image's code artifact: billet's context with the linux/amd64 billet it runs.
func (p *Provider) artifact() ([]byte, error) {
	billet, err := p.cfg.Build.Billet()
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: the billet an image runs: %w", err)
	}

	return microvmimage.Context(microvmimage.Options{Billet: billet, ChromeAccepted: p.cfg.Build.ChromeAccepted()})
}

// startBuild puts b's artifact, unless its record says it was, and asks its image under its token,
// recording what Lambda answered. Until it is put the artifact is made again, its digest and the
// key naming it recorded before it is put; once it is, the bytes in the bucket are the ones the
// record names.
func (p *Provider) startBuild(ctx context.Context, b *build) error {
	if !b.Put {
		artifact, err := p.artifact()
		if err != nil {
			return err
		}

		sum := sha256.Sum256(artifact)
		b.ArtifactSHA = hex.EncodeToString(sum[:])
		b.ArtifactKey = artifactKey(b, b.ArtifactSHA)

		if err := p.bs.put(b); err != nil {
			return err
		}

		if err := p.putArtifact(ctx, b, artifact); err != nil {
			return err
		}

		b.Put = true

		if err := p.bs.put(b); err != nil {
			return err
		}
	}

	p.makeLog(ctx, b)

	return p.askImage(ctx, b)
}

// putArtifact puts b's artifact under its key. A key already written is one a put of this build
// wrote before its record could say so, taken only once what it holds is read back as the record's
// digest: the bucket writes no object over another, so anything else there is refused.
func (p *Provider) putArtifact(ctx context.Context, b *build, artifact []byte) error {
	err := p.cfg.Build.Put(ctx, b.ArtifactKey, artifact)
	if err == nil {
		return nil
	}

	if !errors.Is(err, ErrArtifactExists) {
		return fmt.Errorf("lambdamicrovm: put %s's artifact: %w", b.Name, err)
	}

	held, err := p.cfg.Build.Get(ctx, b.ArtifactKey)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: read back %s's artifact, which its key already holds: %w", b.Name, err)
	}

	if sum := sha256.Sum256(held); hex.EncodeToString(sum[:]) != b.ArtifactSHA {
		return fmt.Errorf("lambdamicrovm: %s's artifact key holds another artifact", b.Name)
	}

	return nil
}

// askImage asks b's image under its token, the request its record holds, and records the answer.
//
// A CREATE ASKED AGAIN IS NEVER ANSWERED AS IT WAS FIRST: Lambda answers ConflictException to an
// image's name asked again, under the same token with the same request in flight and after its
// build alike, and under a new token (measured 2026-12-12). So a conflict is answered by the image
// of the name itself, read by its ARN and taken only when its owner tag is this build's deployment.
func (p *Provider) askImage(ctx context.Context, b *build) error {
	v, err := p.cfg.Build.Creator.CreateImage(ctx, imageInput(b))
	if errors.Is(err, awsmicrovm.ErrConflict) {
		v, err = p.existingImage(ctx, b)
	}

	if err != nil {
		return fmt.Errorf("lambdamicrovm: ask %s's image: %w", b.Name, err)
	}

	// THE ANSWER NAMES THIS BUILD'S IMAGE, since its delete names the image the answer names: an
	// answer naming another is never recorded.
	if !strings.HasSuffix(v.Image, ":microvm-image:"+b.Name) || v.Version == "" {
		return fmt.Errorf("lambdamicrovm: %s's image was answered as another's", b.Name)
	}

	b.Image, b.Version = v.Image, v.Version

	return p.bs.put(b)
}

// existingImage is b's image as Lambda holds it, its name having been asked before: read by its
// ARN (its base image's partition, the node's region and account), taken only when its owner tag
// is b's deployment and its version was built from b's own artifact, its version its latest active
// or failed one, or, still building, its first, 1.0 (every image's first version was, and a
// building image's 1.0 read IN_PROGRESS by its ARN, measured 2026-12-12), each read before it is
// answered. A NotFound is could-not-tell: the conflict just said the name is held. An image of the
// name not this build's holds the build for good: no create of the name can be this build's, and
// an operator ends it (a builder's lease name is the build's alone, so only an image made outside
// billet, or a record restored past its image, comes to it).
func (p *Provider) existingImage(ctx context.Context, b *build) (awsmicrovm.ImageVersion, error) {
	account, err := p.accountID(ctx)
	if err != nil {
		return awsmicrovm.ImageVersion{}, err
	}

	partition, _, ok := strings.Cut(strings.TrimPrefix(b.BaseImage, "arn:"), ":")
	if !ok || !strings.HasPrefix(b.BaseImage, "arn:") || partition == "" {
		return awsmicrovm.ImageVersion{}, fmt.Errorf("lambdamicrovm: %s's base image names no partition", b.Name)
	}

	arn := "arn:" + partition + ":lambda:" + p.cfg.Region + ":" + account + ":microvm-image:" + b.Name

	img, err := p.cfg.Lambda.GetImage(ctx, arn)
	if err != nil {
		return awsmicrovm.ImageVersion{}, fmt.Errorf("read the image its name holds: %w", err)
	}

	if img.Tags[OwnerTagKey] != b.Deployment {
		return awsmicrovm.ImageVersion{}, fmt.Errorf("the image %s's name holds does not carry its deployment's owner tag", b.Name)
	}

	version := firstVersion

	switch {
	case img.Active != "":
		version = img.Active
	case img.Failed != "":
		version = img.Failed
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, arn, version)
	if err != nil {
		return awsmicrovm.ImageVersion{}, fmt.Errorf("read version %s of the image its name holds: %w", version, err)
	}

	// BUILT FROM THIS RECORD'S ARTIFACT BYTES, whose key names their digest: an image an earlier
	// record of the same name made from other bytes is never this build's, whatever its tag; a read
	// naming no artifact is could-not-tell.
	switch want := imageInput(b).Artifact; v.Artifact {
	case want:
	case "":
		return awsmicrovm.ImageVersion{}, fmt.Errorf("the image %s's name holds named no code artifact", b.Name)
	default:
		return awsmicrovm.ImageVersion{}, fmt.Errorf("the image %s's name holds was built from another artifact", b.Name)
	}

	return awsmicrovm.ImageVersion{Image: arn, Version: version}, nil
}

// firstVersion is an image's first version, as every image's was (measured 2026-12-12, four images).
const firstVersion = "1.0"

func imageInput(b *build) awsmicrovm.ImageInput {
	return awsmicrovm.ImageInput{
		Name: b.Name, BaseImage: b.BaseImage, BuildRole: b.BuildRole,
		Artifact: "s3://" + b.Bucket + "/" + b.ArtifactKey, Architecture: "X86_64",
		MinimumMemoryMiB: b.MemoryMiB, AllCapabilities: true, HooksPort: microvmimage.HooksPort,
		RunTimeout: microvmimage.RunTimeout, ReadyTimeout: imageReady, ValidateTimeout: microvmimage.ValidateTimeout,
		Description: "billet golden " + b.Deployment + " " + b.Name, ClientToken: b.Token,
		// ITS OWNER, which a reclaim proves an image its own by (the image's read answers its tags,
		// never its description).
		Tags: ownerTags(b.Deployment),
	}
}

// buildInstance answers b's build as an instance: running while it is asked and not answered (its
// capture asks it again) and while its version builds or has built; ended once it failed or its
// image is going; could-not-tell, a version not answered or not found, is there and not running. It
// records nothing, since it holds no lock.
func (p *Provider) buildInstance(ctx context.Context, b *build) (*provider.Instance, error) {
	switch {
	case b.Image == "":
		return &provider.Instance{ID: b.Name, Name: b.Name, Running: true, RunningObserved: true}, nil
	case isOver(b.Ended):
		return &provider.Instance{ID: b.Name, Name: b.Name, Terminal: true, Ended: true}, nil
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)

	switch {
	case errors.Is(err, awsmicrovm.ErrNotFound):
		return &provider.Instance{ID: b.Name, Name: b.Name}, nil
	case err != nil:
		return nil, fmt.Errorf("lambdamicrovm: read %s's image: %w", b.Name, err)
	}

	switch s := v.State; {
	case s == awsmicrovm.VersionPending, s == awsmicrovm.VersionInProgress, s == awsmicrovm.VersionSuccessful:
		return &provider.Instance{ID: b.Name, Name: b.Name, Running: true, RunningObserved: true}, nil
	case isOver(s):
		return &provider.Instance{ID: b.Name, Name: b.Name, Terminal: true, Ended: true}, nil
	default:
		return &provider.Instance{ID: b.Name, Name: b.Name}, nil
	}
}

// ended says whether a version's state is its build ended: built, failed, or its image going.
func ended(s awsmicrovm.ImageVersionState) bool {
	return s == awsmicrovm.VersionSuccessful || isOver(s)
}

// isOver says whether a version's state is its build ended without a golden: it failed, or its
// image is going.
func isOver(s awsmicrovm.ImageVersionState) bool {
	switch s {
	case awsmicrovm.VersionFailed, awsmicrovm.VersionDeleting, awsmicrovm.VersionDeleted,
		awsmicrovm.VersionDeleteFailed:
		return true
	default:
		return false
	}
}

// readEnded reads b's version, recording it ended where it is, and built for good once it read
// SUCCESSFUL. Its caller holds the name's lock. A NotFound is the error it is, could-not-tell
// whatever was seen before: the build's end never reads once it is recorded ended, so no release
// waits on it.
func (p *Provider) readEnded(ctx context.Context, b *build) (awsmicrovm.ImageVersionState, error) {
	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)
	if err != nil {
		return "", fmt.Errorf("lambdamicrovm: read %s's image: %w", b.Name, err)
	}

	// BUILT CHANGES ONLY WITH ENDED: a record ended SUCCESSFUL and not built is refused as one billet
	// never wrote (check).
	if ended(v.State) && v.State != b.Ended {
		b.Ended, b.Built = v.State, b.Built || v.State == awsmicrovm.VersionSuccessful

		if err := p.bs.put(b); err != nil {
			return "", err
		}
	}

	return v.State, nil
}

// destroyBuild settles name's build, whose custody is its compute alone, which runs only while its
// version builds: one whose artifact was never put asked Lambda nothing; one whose image's answer
// was lost asks it again, answered by the image its name holds (existingImage); one still building is
// never stopped (Lambda cancels no build), nor one not found before it was seen ended
// (could-not-tell). One ended is forgotten: a built image is kept, which is the golden, and an
// image going is the reclaim's. A failed image never seen built, which no capture can have named,
// has its delete asked once, and is left to the reclaim if it is refused: it is storage, never the
// builder's.
func (p *Provider) destroyBuild(ctx context.Context, b *build) (provider.Teardown, error) {
	if !b.Put {
		return p.forgetBuild(b)
	}

	// WITH NO LOG GROUP MADE FOR IT: nobody waits for why a build being ended failed.
	if b.Image == "" {
		if err := p.askImage(ctx, b); err != nil {
			return provider.TeardownRequested, err
		}
	}

	state := b.Ended
	if state == "" {
		read, err := p.readEnded(ctx, b)
		if err != nil {
			return provider.TeardownRequested, err
		}

		if !ended(read) {
			return provider.TeardownRequested, fmt.Errorf("lambdamicrovm: %s's image is %s, and its build is not stopped",
				b.Name, read)
		}

		state = read
	}

	if state == awsmicrovm.VersionFailed && !b.Built {
		if err := p.cfg.Lambda.DeleteImage(ctx, b.Image); err != nil && !errors.Is(err, awsmicrovm.ErrNotFound) {
			p.cfg.Log.Warn("a failed golden build's image is left for the reclaim", "build", b.Name, "error", err)
		}

		// ITS LOG IS LEFT, its lines to expire: nothing tells this node that the control plane kept
		// what it was answered, and this is the only other copy of why.
	}

	return p.forgetBuild(b)
}

func (p *Provider) forgetBuild(b *build) (provider.Teardown, error) {
	if err := p.bs.remove(b.Name); err != nil {
		return provider.TeardownRequested, err
	}

	p.mu.Lock()
	delete(p.failedLogs, b.Name)
	p.mu.Unlock()

	return provider.TeardownStopped, nil
}

// GoldenHold answers where instance's build is: not yet while its version builds, held once it
// built, unfit once it failed or its image is going, with the end of its log where it can be read
// (AWS's own reason is never quoted).
func (p *Provider) GoldenHold(ctx context.Context, instance string) (provider.GoldenHold, error) {
	unlock := p.lock(instance)
	defer unlock()

	b, err := p.answeredBuild(ctx, instance)
	if err != nil {
		return provider.GoldenHold{}, err
	}

	state := b.Ended
	if !isOver(state) {
		if state, err = p.readEnded(ctx, b); err != nil {
			return provider.GoldenHold{}, err
		}
	}

	switch {
	case state == awsmicrovm.VersionSuccessful:
		return provider.GoldenHold{State: provider.HoldHeld}, nil
	case state == awsmicrovm.VersionFailed && !b.Built:
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild,
			Output: p.failedLog(ctx, b.Name)}, nil
	case isOver(state):
		// AN IMAGE GOING MAY HAVE BUILT, and its log would then be shown as why it did not.
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, nil
	case state == awsmicrovm.VersionPending, state == awsmicrovm.VersionInProgress:
		return provider.GoldenHold{State: provider.HoldNotYet}, nil
	default:
		// A STATE BILLET DOES NOT KNOW IS COULD-NOT-TELL (#2435), never a build under way, which the plane
		// waits on without a warning.
		return provider.GoldenHold{}, fmt.Errorf("lambdamicrovm: %s's image is %q, a state billet does not know",
			instance, state)
	}
}

// makeLog makes b's image's log group, which its build writes to. One not made costs the build its
// log and nothing else, as on a node whose grant is from before it (#2459).
func (p *Provider) makeLog(ctx context.Context, b *build) {
	if p.cfg.Build == nil || p.cfg.Build.Logs == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, logCall)
	defer cancel()

	if err := p.cfg.Build.Logs.Create(ctx, b.Name, ownerTags(b.Deployment), logDays); err != nil {
		p.cfg.Log.Warn("could not make a golden image's log group; if its build fails, billet cannot say why",
			"build", b.Name, "error", err)
	}
}

// deleteLog deletes image's log group. One refused is most often one never made, and expires.
func (p *Provider) deleteLog(ctx context.Context, image string) {
	if p.cfg.Build == nil || p.cfg.Build.Logs == nil {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, logCall)
	defer cancel()

	if err := p.cfg.Build.Logs.Delete(ctx, image); err != nil {
		p.cfg.Log.Info("a golden image's log group is left to expire", "image", image, "error", err)
	}
}

// failedLog is what a failed build's log ends with, as the build wrote it: its own word, which
// decides nothing and is never logged here. Nothing where it holds nothing or cannot be read,
// which is logged; once read, answered again as it was. Its caller holds the name's lock.
func (p *Provider) failedLog(ctx context.Context, name string) []byte {
	if p.cfg.Build == nil || p.cfg.Build.Logs == nil {
		return nil
	}

	p.mu.Lock()

	f := p.failedLogs[name]
	if f == nil {
		f = &failedLog{seen: time.Now()}

		if p.failedLogs == nil {
			p.failedLogs = map[string]*failedLog{}
		}

		p.failedLogs[name] = f
	}

	seen, said := f.seen, f.said
	p.mu.Unlock()

	if len(said) > 0 {
		return said
	}

	// ITS LAST LINES ARRIVE AFTER ITS FAILURE DOES, and the reason is among them.
	settle := time.NewTimer(time.Until(seen.Add(logSettle)))
	defer settle.Stop()

	select {
	case <-ctx.Done():
		return nil
	case <-settle.C:
	}

	ctx, cancel := context.WithTimeout(ctx, logRead)
	defer cancel()

	out, err := p.cfg.Build.Logs.Tail(ctx, name, guesthold.MaxOutput)
	if err != nil {
		p.cfg.Log.Warn("could not read a failed golden image's build log", "build", name, "error", err)

		return nil
	}

	p.mu.Lock()
	f.said = out
	p.mu.Unlock()

	return out
}

// failedLog is a failed build this process saw: when it first did, and what its log ended with.
type failedLog struct {
	seen time.Time
	said []byte
}

// answeredBuild reads instance's build, asking its image again where it was asked and not answered
// (its launch's answer lost or refused partway), answered by the image its name holds where Lambda
// says the name is held: the node never asks a build's
// launch again once it is found running, only its hold or its capture, so they resume it. Its
// caller holds the name's lock.
func (p *Provider) answeredBuild(ctx context.Context, instance string) (*build, error) {
	b, found, err := p.bs.get(instance)
	if err != nil {
		return nil, err
	}

	if !found {
		return nil, fmt.Errorf("lambdamicrovm: %s is no golden build of this node's", instance)
	}

	if b.Image == "" {
		if p.cfg.Build == nil {
			return nil, fmt.Errorf("lambdamicrovm: %s's build is not answered, and this node is configured for none",
				instance)
		}

		if err := p.startBuild(ctx, b); err != nil {
			return nil, err
		}
	}

	return b, nil
}

// PushBuildToken refuses: a browser golden reads no repository.
func (p *Provider) PushBuildToken(context.Context, string, int64, agentauth.RepositoryToken) error {
	return errors.New("lambdamicrovm: a browser golden's build takes no repository token")
}

// CaptureApplication refuses: this backend builds a browser's golden alone.
func (p *Provider) CaptureApplication(context.Context, string, string, string, provider.GoldenApplication,
	[]provider.ClearedToken,
) (provider.SnapshotEvidence, error) {
	return provider.SnapshotEvidence{}, errors.New("lambdamicrovm: this backend builds no application's golden")
}

// Capture is instance's golden: its image's version, built, named in the evidence every session's
// run reads (its disk), beside what it was built from (its record, the artifact's digest).
func (p *Provider) Capture(ctx context.Context, instance, _ string, scope string) (provider.SnapshotEvidence, error) {
	unlock := p.lock(instance)
	defer unlock()

	b, err := p.answeredBuild(ctx, instance)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	state := b.Ended
	if !isOver(state) {
		if state, err = p.readEnded(ctx, b); err != nil {
			return provider.SnapshotEvidence{}, err
		}
	}

	if state != awsmicrovm.VersionSuccessful {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: %s's image is %s, not built", instance, state)
	}

	builder, ok := provider.LeaseOf(instance)
	if !ok {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: %q is no instance billet named", instance)
	}

	disk := b.Image + "@" + b.Version
	identity := sha256.Sum256([]byte(disk))

	return provider.SnapshotEvidence{
		Deployment: b.Deployment, Builder: builder, Scope: scope, Disk: disk, Fingerprint: Fingerprint,
		Record: b.ArtifactSHA, State: hex.EncodeToString(identity[:]), Memory: fmt.Sprintf("%dMiB", b.MemoryMiB),
	}, nil
}

// RemoveGolden removes nothing: this node keeps no copy of a golden, whose image is the store's,
// and the plane places no session on a copy it removed. Deleting the image is the reclaim's.
func (p *Provider) RemoveGolden(context.Context, string, provider.SnapshotEvidence) error { return nil }
