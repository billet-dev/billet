package lambdamicrovm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awsmicrovm"
	"github.com/billet-dev/billet/internal/provider"
)

// imageState is an image's state as its version's says it.
func imageState(v awsmicrovm.ImageVersionState) awsmicrovm.ImageState {
	switch v {
	case awsmicrovm.VersionSuccessful:
		return awsmicrovm.ImageCreated
	case awsmicrovm.VersionFailed:
		return awsmicrovm.ImageCreateFailed
	case awsmicrovm.VersionDeleting:
		return awsmicrovm.ImageDeleting
	case awsmicrovm.VersionDeleteFailed:
		return awsmicrovm.ImageDeleteFailed
	default:
		return awsmicrovm.ImageCreating
	}
}

func (f *fakeImages) image(arn string) (awsmicrovm.Image, bool) {
	v, ok := f.versions[arn]
	if !ok || v.state == awsmicrovm.VersionDeleted {
		return awsmicrovm.Image{}, false
	}

	img := awsmicrovm.Image{ARN: arn, Name: arn[strings.LastIndex(arn, ":")+1:], State: imageState(v.state),
		Tags: f.tags[arn]}

	switch v.state {
	case awsmicrovm.VersionFailed:
		img.Failed = "1.0"
	case awsmicrovm.VersionPending, awsmicrovm.VersionInProgress:
	default:
		img.Active = "1.0"
	}

	return img, true
}

func (f *fakeImages) ListImages(_ context.Context, prefix string) ([]awsmicrovm.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listErr != nil {
		return nil, f.listErr
	}

	var out []awsmicrovm.Image

	for arn := range f.versions {
		if img, ok := f.image(arn); ok && strings.HasPrefix(img.Name, prefix) {
			out = append(out, img)
		}
	}

	return out, nil
}

func (f *fakeImages) GetImage(_ context.Context, arn string) (awsmicrovm.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.getImageErr[arn]; err != nil {
		return awsmicrovm.Image{}, err
	}

	img, ok := f.image(arn)
	if !ok {
		return awsmicrovm.Image{}, awsmicrovm.ErrNotFound
	}

	return img, nil
}

// plant is an image another hand made: its name, its tags and its version's state.
func (f *fakeImages) plant(name string, tags map[string]string, state awsmicrovm.ImageVersionState) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	arn := "arn:aws:lambda:us-west-2:111122223333:microvm-image:" + name
	f.versions[arn] = &fakeVersion{state: state}
	f.tags[arn] = tags

	return arn
}

func (l *fakeLambda) ListImages(ctx context.Context, prefix string) ([]awsmicrovm.Image, error) {
	if l.images == nil {
		return nil, nil
	}

	return l.images.ListImages(ctx, prefix)
}

func (l *fakeLambda) GetImage(ctx context.Context, arn string) (awsmicrovm.Image, error) {
	if l.images == nil {
		return awsmicrovm.Image{}, awsmicrovm.ErrNotFound
	}

	return l.images.GetImage(ctx, arn)
}

// List is every MicroVM run of image's version.
func (l *fakeLambda) List(_ context.Context, image, version string) ([]awsmicrovm.MicroVM, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var out []awsmicrovm.MicroVM

	for token, id := range l.byToken {
		if in := l.inputs[token]; in.Image == image && in.ImageVersion == version {
			out = append(out, awsmicrovm.MicroVM{ID: id, State: l.vms[id].state})
		}
	}

	return out, nil
}

const otherBuilder = "fedcba9876543210fedcba9876543210"

// A NODE LISTS ITS STORE'S GOLDENS BY THEIR IMAGES, each by its builder and the deployment its own
// owner tag names: another deployment's as that deployment's, one whose tags could not be read as
// no deployment's, and an image not named as billet names a builder not at all.
func TestGoldenImagesAreListedByTheirOwnerTags(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)

	if _, err := br.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	another := br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-2"),
		awsmicrovm.VersionSuccessful)
	unread := br.images.plant(provider.InstanceName("0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"), ownerTags("deployment-1"),
		awsmicrovm.VersionSuccessful)
	br.images.plant("someone-elses-image", nil, awsmicrovm.VersionSuccessful)
	br.images.plant("billet-scratch", ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	br.images.plant("billet-", ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

	br.images.getImageErr[unread] = errors.New("throttled")
	_ = another

	disks, err := br.p.GoldenDisks(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]provider.GoldenDisk{}
	for _, d := range disks {
		got[d.Builder] = d
	}

	own := strings.TrimPrefix(testBuilder, "billet-")

	// BILLET-SCRATCH IS ITS OWN BUILDER'S, its tag proving it this deployment's; BILLET- NAMES NONE.
	if len(got) != 4 || got[own].Deployment != "deployment-1" || !got[own].Read ||
		got["scratch"].Deployment != "deployment-1" ||
		got[otherBuilder].Deployment != "deployment-2" || got["0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"].Deployment != "" ||
		got["0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"].Read {
		t.Errorf("the store's goldens: %+v", got)
	}

	br.images.listErr = errors.New("throttled")

	if disks, err := br.p.GoldenDisks(t.Context()); err == nil {
		t.Errorf("a listing that failed answered %+v", disks)
	}
}

// A RECLAIM DELETES ONLY AN IMAGE ITS OWN TAG PROVES THIS DEPLOYMENT'S, built and run by nothing; one
// still building, one this node still builds, and one a MicroVM runs from are in use, another
// deployment's is refused, and one not there is nothing to reclaim.
func TestAReclaimDeletesOnlyAnImageProvedItsOwnAndUnused(t *testing.T) {
	t.Parallel()

	reclaim := func(br *buildRig, builder string) ([]string, error) {
		br.order = nil
		err := br.p.ReclaimGolden(t.Context(), builder)

		return br.order, err
	}

	// OURS, BUILT AND RUN BY NOTHING: deleted.
	br := newBuildRig(t)
	br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

	if order, err := reclaim(br, otherBuilder); err != nil || strings.Join(order, " ") != "delete-image" {
		t.Errorf("an unused image of ours: %v %v, want it deleted", err, order)
	}

	if order, err := reclaim(br, otherBuilder); err != nil || len(order) != 0 {
		t.Errorf("an image already gone: %v %v, want nothing to reclaim", err, order)
	}

	// ANOTHER DEPLOYMENT'S, OR NONE'S: refused, never deleted.
	for name, tags := range map[string]map[string]string{"another's": ownerTags("deployment-2"), "untagged": nil} {
		other := newBuildRig(t)
		other.images.plant(provider.InstanceName(otherBuilder), tags, awsmicrovm.VersionSuccessful)

		if order, err := reclaim(other, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) ||
			len(order) != 0 {
			t.Errorf("an image %s: %v %v, want refused", name, err, order)
		}
	}

	// A NODE WITH NO DEPLOYMENT TO PROVE AGAINST deletes nothing, an untagged image's missing tag
	// never its own.
	unnamed := newBuildRig(t)
	unnamed.p.cfg.Build.Deployment = ""
	unnamed.images.plant(provider.InstanceName(otherBuilder), nil, awsmicrovm.VersionSuccessful)

	if order, err := reclaim(unnamed, otherBuilder); err == nil || len(order) != 0 {
		t.Errorf("a reclaim with no deployment: %v %v, want refused", err, order)
	}

	// STILL BUILDING: in use.
	building := newBuildRig(t)
	building.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionInProgress)

	if order, err := reclaim(building, otherBuilder); !errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("an image still building: %v %v, want in use", err, order)
	}

	// THIS NODE'S OWN BUILD, recorded and not settled, its image built: in use by its record alone.
	held := newBuildRig(t)

	if _, err := held.launchBuild(t); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if _, err := held.p.GoldenHold(t.Context(), testBuilder); err != nil {
			t.Fatal(err)
		}
	}

	if order, err := reclaim(held, strings.TrimPrefix(testBuilder, "billet-")); !errors.Is(err, provider.ErrGoldenInUse) ||
		len(order) != 0 {
		t.Errorf("a build this node holds: %v %v, want in use", err, order)
	}

	// A MICROVM RUNS FROM IT: in use until it is terminated.
	running := newBuildRig(t)
	arn := running.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"),
		awsmicrovm.VersionSuccessful)
	ev := testEvidence
	ev.Disk = arn + "@1.0"

	if _, err := running.p.LaunchBrowser(t.Context(), browserSpec(t, "billet-ws-reclaim", nil), testGolden, ev); err != nil {
		t.Fatal(err)
	}

	if order, err := reclaim(running, otherBuilder); !errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("an image a MicroVM runs from: %v %v, want in use", err, order)
	}
}
