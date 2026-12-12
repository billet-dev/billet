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
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/durablefile"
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
	// Bucket is the code artifacts' S3 bucket, and Put writes one there under key.
	Bucket string
	Put    func(ctx context.Context, key string, body []byte) error
	// Billet is the linux/amd64 billet the image runs, and ChromeAccepted the deployment's
	// acceptance of google-chrome, without which no image is built (#584).
	Billet         func() ([]byte, error)
	ChromeAccepted func() bool
}

const (
	// buildMemoryMiB is a golden's MicroVMs' smallest baseline: 1 GB, the smallest that loaded a
	// script-heavy page in under ten seconds (ADR-057, measured).
	buildMemoryMiB = 1024
	// imageReady bounds the image's ready hook; its validate hook is microvmimage's.
	imageReady = 5 * time.Minute
	// artifactPrefix is where the code artifacts are in the bucket.
	artifactPrefix = "billet-microvm-images/"
)

// build is what the node knows of one golden build, written before its image is asked for and
// removed once the build is settled.
type build struct {
	Schema      int    `json:"schema"`
	Name        string `json:"name"`
	Token       string `json:"token"`
	ArtifactKey string `json:"artifact_key"`
	ArtifactSHA string `json:"artifact_sha256"`
	MemoryMiB   int    `json:"memory_mib"`
	// Image and Version are what Lambda answered, empty until it did.
	Image   string `json:"image,omitempty"`
	Version string `json:"version,omitempty"`
}

func (b *build) check() error {
	switch {
	case b.Schema != recordSchema:
		return fmt.Errorf("lambdamicrovm: a build record of schema %d, which this billet does not read", b.Schema)
	case b.Name == "" || !recordRe.MatchString(b.Name+".json"):
		return errNoName
	case !tokenRe.MatchString(b.Token):
		return errors.New("lambdamicrovm: a build record's token is not one billet made")
	case b.ArtifactKey == "" || len(b.ArtifactSHA) != 64 || b.MemoryMiB < 512:
		return errors.New("lambdamicrovm: a build record names no build whole")
	case (b.Image == "") != (b.Version == ""):
		return errors.New("lambdamicrovm: a build record names half an image")
	}

	return nil
}

// builds is the node's golden build records, one file a build.
type builds struct{ dir string }

func (bs builds) path(name string) string { return filepath.Join(bs.dir, name+".json") }

func (bs builds) put(b *build) error {
	if err := b.check(); err != nil {
		return err
	}

	body, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: encode %s's build record: %w", b.Name, err)
	}

	if _, err := (durablefile.Installer{}).Install(bs.dir, b.Name+".json", 0o600, func(w io.Writer) error {
		_, err := w.Write(body)

		return err
	}); err != nil {
		return fmt.Errorf("lambdamicrovm: keep %s's build record: %w", b.Name, err)
	}

	return nil
}

// get reads name's build: found false only when no file is there.
func (bs builds) get(name string) (*build, bool, error) {
	if !recordRe.MatchString(name + ".json") {
		return nil, false, fmt.Errorf("lambdamicrovm: %q names no instance billet makes", name)
	}

	f, err := os.OpenFile(bs.path(name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's build record: %w", name, err)
	}

	defer func() { _ = f.Close() }()

	body, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil || len(body) > maxRecord {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's build record: not whole", name)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var b build
	if err := dec.Decode(&b); err != nil || dec.More() || b.check() != nil || b.Name != name {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's build record is not one billet wrote", name)
	}

	return &b, true, nil
}

func (bs builds) remove(name string) error {
	if err := os.Remove(bs.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lambdamicrovm: remove %s's build record: %w", name, err)
	}

	return (durablefile.Installer{}).SyncDirectory(bs.dir)
}

func (bs builds) names() ([]string, error) {
	return records(bs).names()
}

// launchBuild starts spec's golden build: its record written before anything is asked, its
// artifact put, then its image's first version asked under the record's token. Asked again, a
// build is the one its record names.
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
			return nil, err
		}
	}

	return &provider.Instance{ID: spec.Name, Name: spec.Name, Running: true}, nil
}

// newBuild records spec's build before anything of it is asked: its token, its artifact's key and
// digest, its memory.
func (p *Provider) newBuild(spec provider.Spec) (*build, error) {
	if !p.cfg.Build.ChromeAccepted() {
		return nil, microvmimage.ErrNoChrome
	}

	artifact, err := p.artifact()
	if err != nil {
		return nil, err
	}

	token, err := newToken()
	if err != nil {
		return nil, err
	}

	sum := sha256.Sum256(artifact)

	b := &build{
		Schema: recordSchema, Name: spec.Name, Token: token, ArtifactKey: artifactPrefix + spec.Name + ".zip",
		ArtifactSHA: hex.EncodeToString(sum[:]), MemoryMiB: buildMemoryMiB,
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

// startBuild puts b's artifact, the same bytes its record names, and asks its image under its
// token, recording what Lambda answered.
func (p *Provider) startBuild(ctx context.Context, b *build) error {
	artifact, err := p.artifact()
	if err != nil {
		return err
	}

	if sum := sha256.Sum256(artifact); hex.EncodeToString(sum[:]) != b.ArtifactSHA {
		return fmt.Errorf("lambdamicrovm: %s's artifact is no longer the one its build recorded", b.Name)
	}

	if err := p.cfg.Build.Put(ctx, b.ArtifactKey, artifact); err != nil {
		return fmt.Errorf("lambdamicrovm: put %s's artifact: %w", b.Name, err)
	}

	v, err := p.cfg.Lambda.CreateImage(ctx, p.imageInput(b))
	if err != nil {
		return fmt.Errorf("lambdamicrovm: ask %s's image: %w", b.Name, err)
	}

	b.Image, b.Version = v.Image, v.Version

	return p.bs.put(b)
}

func (p *Provider) imageInput(b *build) awsmicrovm.ImageInput {
	return awsmicrovm.ImageInput{
		Name: b.Name, BaseImage: p.cfg.Build.BaseImage, BuildRole: p.cfg.Build.BuildRole,
		Artifact: "s3://" + p.cfg.Build.Bucket + "/" + b.ArtifactKey, Architecture: "X86_64",
		MinimumMemoryMiB: b.MemoryMiB, AllCapabilities: true, HooksPort: microvmimage.HooksPort,
		RunTimeout: microvmimage.RunTimeout, ReadyTimeout: imageReady, ValidateTimeout: microvmimage.ValidateTimeout,
		// THE DEPLOYMENT IT IS NAMED BY, which a reclaim proves an image its own by.
		Description: "billet golden " + p.cfg.Build.Deployment + " " + b.Name, ClientToken: b.Token,
	}
}

// buildInstance answers b's build as an instance: running while its version builds or has built,
// ended once it failed; could-not-tell, a version not answered, is there and not running.
func (p *Provider) buildInstance(ctx context.Context, b *build) (*provider.Instance, error) {
	if b.Image == "" {
		return &provider.Instance{ID: b.Name, Name: b.Name}, nil
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)

	switch {
	case errors.Is(err, awsmicrovm.ErrNotFound):
		return &provider.Instance{ID: b.Name, Name: b.Name}, nil
	case err != nil:
		return nil, fmt.Errorf("lambdamicrovm: read %s's image: %w", b.Name, err)
	}

	switch v.State {
	case awsmicrovm.VersionPending, awsmicrovm.VersionInProgress, awsmicrovm.VersionSuccessful:
		return &provider.Instance{ID: b.Name, Name: b.Name, Running: true}, nil
	case awsmicrovm.VersionFailed, awsmicrovm.VersionDeleted:
		return &provider.Instance{ID: b.Name, Name: b.Name, Terminal: true, Ended: true}, nil
	default:
		return &provider.Instance{ID: b.Name, Name: b.Name}, nil
	}
}

// destroyBuild settles name's build: one still building is never stopped (Lambda cancels no
// build), one that built keeps its image, which is the golden, and one that failed has its image
// deleted; only then is its record removed.
func (p *Provider) destroyBuild(ctx context.Context, b *build) (provider.Teardown, error) {
	if b.Image == "" {
		return provider.TeardownRequested, fmt.Errorf("lambdamicrovm: %s's image was asked and not answered", b.Name)
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)
	if err != nil {
		return provider.TeardownRequested, fmt.Errorf("lambdamicrovm: read %s's image: %w", b.Name, err)
	}

	switch v.State {
	case awsmicrovm.VersionSuccessful:
	case awsmicrovm.VersionFailed:
		if err := p.cfg.Lambda.DeleteImage(ctx, b.Image); err != nil && !errors.Is(err, awsmicrovm.ErrNotFound) {
			return provider.TeardownRequested, fmt.Errorf("lambdamicrovm: delete %s's failed image: %w", b.Name, err)
		}
	default:
		return provider.TeardownRequested, fmt.Errorf("lambdamicrovm: %s's image is %s, and its build is not stopped",
			b.Name, v.State)
	}

	if err := p.bs.remove(b.Name); err != nil {
		return provider.TeardownRequested, err
	}

	return provider.TeardownStopped, nil
}

// GoldenHold answers where instance's build is: not yet while its version builds, held once it
// built, unfit once it failed (AWS's reason is never quoted).
func (p *Provider) GoldenHold(ctx context.Context, instance string) (provider.GoldenHold, error) {
	b, found, err := p.bs.get(instance)
	if err != nil {
		return provider.GoldenHold{}, err
	}

	if !found {
		return provider.GoldenHold{}, fmt.Errorf("lambdamicrovm: %s is no golden build of this node's", instance)
	}

	if b.Image == "" {
		return provider.GoldenHold{State: provider.HoldNotYet}, nil
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)
	if err != nil {
		return provider.GoldenHold{}, fmt.Errorf("lambdamicrovm: read %s's image: %w", instance, err)
	}

	switch v.State {
	case awsmicrovm.VersionSuccessful:
		return provider.GoldenHold{State: provider.HoldHeld}, nil
	case awsmicrovm.VersionFailed:
		return provider.GoldenHold{State: provider.HoldUnfit, Reason: guesthold.RefusedBuild}, nil
	default:
		return provider.GoldenHold{State: provider.HoldNotYet}, nil
	}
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
	b, found, err := p.bs.get(instance)
	if err != nil {
		return provider.SnapshotEvidence{}, err
	}

	if !found || b.Image == "" {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: %s is no golden build with an image", instance)
	}

	v, err := p.cfg.Lambda.GetImageVersion(ctx, b.Image, b.Version)
	if err != nil {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: read %s's image: %w", instance, err)
	}

	if v.State != awsmicrovm.VersionSuccessful {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: %s's image is %s, not built", instance, v.State)
	}

	builder, ok := provider.LeaseOf(instance)
	if !ok {
		return provider.SnapshotEvidence{}, fmt.Errorf("lambdamicrovm: %q is no instance billet named", instance)
	}

	disk := b.Image + "@" + b.Version
	identity := sha256.Sum256([]byte(disk))

	return provider.SnapshotEvidence{
		Deployment: p.cfg.Build.Deployment, Builder: builder, Scope: scope, Disk: disk, Fingerprint: Fingerprint,
		Record: b.ArtifactSHA, State: hex.EncodeToString(identity[:]), Memory: fmt.Sprintf("%dMiB", b.MemoryMiB),
	}, nil
}

// RemoveGolden removes nothing: this node keeps no copy of a golden, whose image is the store's.
func (p *Provider) RemoveGolden(context.Context, string, provider.SnapshotEvidence) error { return nil }
