package lambdamicrovm

import (
	"context"
	"errors"
	"os"
	"slices"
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
	if !ok || (v.state == awsmicrovm.VersionDeleted && f.imageState[arn] == "") {
		return awsmicrovm.Image{}, false
	}

	img := awsmicrovm.Image{ARN: arn, Name: arn[strings.LastIndex(arn, ":")+1:], State: imageState(v.state),
		Tags: f.tags[arn]}

	if s := f.imageState[arn]; s != "" {
		img.State = s
	}

	switch {
	case f.noVersions:
	case v.state == awsmicrovm.VersionFailed:
		img.Failed = f.version(arn)
	case v.state == awsmicrovm.VersionPending, v.state == awsmicrovm.VersionInProgress:
	default:
		img.Active = f.version(arn)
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
			out = append(out, awsmicrovm.Image{ARN: img.ARN, Name: img.Name})
		}
	}

	// IN NAME ORDER, so a reclaim that wrongly took a name another's begins with takes the same one
	// every run, and its test fails every run.
	slices.SortFunc(out, func(a, b awsmicrovm.Image) int { return strings.Compare(a.Name, b.Name) })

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

	if l.listErr != nil {
		return nil, l.listErr
	}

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

	br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-2"),
		awsmicrovm.VersionSuccessful)
	unread := br.images.plant(provider.InstanceName("0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"), ownerTags("deployment-1"),
		awsmicrovm.VersionSuccessful)
	br.images.plant("someone-elses-image", nil, awsmicrovm.VersionSuccessful)
	br.images.plant("billet-scratch", ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	br.images.plant("billet-", ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

	br.images.getImageErr[unread] = errors.New("throttled")

	// ONE LISTED AND NOT FOUND AT ITS READ IS UNREAD, never gone.
	gone := br.images.plant(provider.InstanceName("1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e"), ownerTags("deployment-1"),
		awsmicrovm.VersionSuccessful)
	br.images.getImageErr[gone] = awsmicrovm.ErrNotFound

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
	if len(got) != 5 || got[own].Deployment != "deployment-1" || !got[own].Read ||
		got["scratch"].Deployment != "deployment-1" || got["1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e"].Deployment != "" || got["1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e1e"].Read ||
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

// A RECLAIM DELETES AN IMAGE ONLY ONCE ITS VERSION'S MICROVMS ARE SEEN TERMINATED; ONE WHOSE NAME ANOTHER
// IMAGE'S BEGINS WITH IS ITSELF ALONE; ONE BEING DELETED IS IN USE, ONE DELETED NOTHING TO RECLAIM;
// ONE IN A STATE BILLET NEVER MAKES, OR NAMING NO VERSION, IS COULD-NOT-TELL; AND A READ OR A LISTING
// THAT FAILED IS THE ERROR IT IS.
func TestAReclaimDeletesOnlyWhatItProved(t *testing.T) {
	t.Parallel()

	reclaim := func(br *buildRig, builder string) ([]string, error) {
		br.order = nil
		err := br.p.ReclaimGolden(t.Context(), builder)

		return br.order, err
	}

	// A MICROVM SEEN TERMINATED IS NO USE: the image is deleted.
	ended := newBuildRig(t)
	arn := ended.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	ev := testEvidence
	ev.Disk = arn + "@1.0"

	if _, err := ended.p.LaunchBrowser(t.Context(), browserSpec(t, "billet-ws-ended", nil), testGolden, ev); err != nil {
		t.Fatal(err)
	}

	ended.l.mu.Lock()
	for _, vm := range ended.l.vms {
		vm.state = awsmicrovm.StateTerminated
	}
	ended.l.mu.Unlock()

	if order, err := reclaim(ended, otherBuilder); err != nil || strings.Join(order, " ") != "delete-image" {
		t.Errorf("an image whose MicroVM was terminated: %v %v, want it deleted", order, err)
	}

	// ITS NAME A PREFIX OF ANOTHER'S: only itself is judged and deleted.
	prefix := newBuildRig(t)
	prefix.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	longer := prefix.images.plant(provider.InstanceName(otherBuilder+"0"), ownerTags("deployment-2"), awsmicrovm.VersionSuccessful)

	if order, err := reclaim(prefix, otherBuilder); err != nil || strings.Join(order, " ") != "delete-image" {
		t.Errorf("an image whose name begins another's: %v %v, want itself deleted", order, err)
	}

	if img, err := prefix.images.GetImage(t.Context(), longer); err != nil || img.State != awsmicrovm.ImageCreated {
		t.Errorf("the image whose name it begins: %+v %v, want it kept", img, err)
	}

	// BEING DELETED: in use. ITS DELETE FAILED: asked again.
	deleting := newBuildRig(t)
	deleting.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionDeleting)

	if order, err := reclaim(deleting, otherBuilder); !errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("an image being deleted: %v %v, want in use", order, err)
	}

	failed := newBuildRig(t)
	failed.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionDeleteFailed)

	if order, err := reclaim(failed, otherBuilder); err != nil || strings.Join(order, " ") != "delete-image" {
		t.Errorf("an image whose delete failed: %v %v, want its delete asked again", order, err)
	}

	// LISTED AND DELETED: nothing to reclaim, and nothing asked.
	deleted := newBuildRig(t)
	arnDeleted := deleted.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"),
		awsmicrovm.VersionSuccessful)
	deleted.images.imageState = map[string]awsmicrovm.ImageState{arnDeleted: awsmicrovm.ImageDeleted}

	if order, err := reclaim(deleted, otherBuilder); err != nil || len(order) != 0 {
		t.Errorf("an image already deleted: %v %v, want nothing to reclaim", order, err)
	}

	// DELETED IS JUDGED BEFORE ITS TAG, another deployment's or none: it deletes nothing either way.
	for name, tags := range map[string]map[string]string{"another's": ownerTags("deployment-2"), "untagged": nil} {
		gone := newBuildRig(t)
		arnGone := gone.images.plant(provider.InstanceName(otherBuilder), tags, awsmicrovm.VersionSuccessful)
		gone.images.imageState = map[string]awsmicrovm.ImageState{arnGone: awsmicrovm.ImageDeleted}

		if order, err := reclaim(gone, otherBuilder); err != nil || len(order) != 0 {
			t.Errorf("a deleted image %s: %v %v, want nothing to reclaim", name, order, err)
		}
	}

	// AN UPDATE'S STATE, WHICH BILLET NEVER MAKES: could-not-tell, whatever its latest version says.
	for _, state := range []awsmicrovm.ImageState{awsmicrovm.ImageUpdated, awsmicrovm.ImageUpdateFailed} {
		updated := newBuildRig(t)
		arnUpdated := updated.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"),
			awsmicrovm.VersionSuccessful)
		updated.images.imageState = map[string]awsmicrovm.ImageState{arnUpdated: state}

		if order, err := reclaim(updated, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) ||
			len(order) != 0 {
			t.Errorf("an image %s: %v %v, want could-not-tell", state, order, err)
		}
	}

	// NAMING NO VERSION: nothing of its MicroVMs is proved, could-not-tell.
	unversioned := newBuildRig(t)
	unversioned.images.noVersions = true
	unversioned.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

	if order, err := reclaim(unversioned, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) ||
		len(order) != 0 {
		t.Errorf("an image naming no version: %v %v, want could-not-tell", order, err)
	}

	// A READ, A LISTING OR A MICROVM LISTING THAT FAILED, AND A LISTED IMAGE NOT FOUND: the error it is.
	for name, set := range map[string]func(br *buildRig, arn string){
		"a listing":          func(br *buildRig, _ string) { br.images.listErr = errors.New("throttled") },
		"a read":             func(br *buildRig, arn string) { br.images.getImageErr[arn] = errors.New("throttled") },
		"a listed not found": func(br *buildRig, arn string) { br.images.getImageErr[arn] = awsmicrovm.ErrNotFound },
		"a microvm listing":  func(br *buildRig, _ string) { br.l.listErr = errors.New("throttled") },
	} {
		br := newBuildRig(t)
		arn := br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
		set(br, arn)

		if order, err := reclaim(br, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
			t.Errorf("%s that failed: %v %v, want the error it is", name, order, err)
		}
	}

	// A BUILD RECORD THAT CANNOT BE READ IS THE ERROR IT IS, never in use.
	corrupt := newBuildRig(t)
	corrupt.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)

	if err := os.WriteFile(corrupt.p.bs.path(provider.InstanceName(otherBuilder)), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if order, err := reclaim(corrupt, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("an unreadable build record: %v %v, want the error it is", order, err)
	}
}

// A FAILED BUILD'S IMAGE IS RECLAIMED, ITS FAILED VERSION'S MICROVMS CHECKED; ONE TERMINATING IS STILL IN
// USE; A DELETE ANSWERED NOTFOUND IS COULD-NOT-TELL; AND A NODE'S GOLDENS LEAVE OUT AN IMAGE GOING.
func TestAReclaimChecksAFailedVersionAndATerminatingMicroVM(t *testing.T) {
	t.Parallel()

	reclaim := func(br *buildRig, builder string) ([]string, error) {
		br.order = nil
		err := br.p.ReclaimGolden(t.Context(), builder)

		return br.order, err
	}

	failed := newBuildRig(t)
	failed.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionFailed)

	if order, err := reclaim(failed, otherBuilder); err != nil || strings.Join(order, " ") != "delete-image" {
		t.Errorf("a failed build's image: %v %v, want it deleted", order, err)
	}

	// A MICROVM OF ITS FAILED VERSION: in use.
	usedFailed := newBuildRig(t)
	arn := usedFailed.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionFailed)
	ev := testEvidence
	ev.Disk = arn + "@1.0"

	if _, err := usedFailed.p.LaunchBrowser(t.Context(), browserSpec(t, "billet-ws-failed", nil), testGolden, ev); err != nil {
		t.Fatal(err)
	}

	if order, err := reclaim(usedFailed, otherBuilder); !errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("a failed image a MicroVM runs from: %v %v, want in use", order, err)
	}

	// A MICROVM TERMINATING, NOT YET TERMINATED: in use.
	terminating := newBuildRig(t)
	arn = terminating.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	ev.Disk = arn + "@1.0"

	if _, err := terminating.p.LaunchBrowser(t.Context(), browserSpec(t, "billet-ws-ending", nil), testGolden, ev); err != nil {
		t.Fatal(err)
	}

	terminating.l.mu.Lock()
	for _, vm := range terminating.l.vms {
		vm.state = awsmicrovm.StateTerminating
	}
	terminating.l.mu.Unlock()

	if order, err := reclaim(terminating, otherBuilder); !errors.Is(err, provider.ErrGoldenInUse) || len(order) != 0 {
		t.Errorf("an image a MicroVM is terminating from: %v %v, want in use", order, err)
	}

	// A DELETE ANSWERED NOTFOUND: the listing just named the image, so could-not-tell.
	lost := newBuildRig(t)
	lost.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	lost.images.deleteErr = awsmicrovm.ErrNotFound

	if order, err := reclaim(lost, otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) ||
		strings.Join(order, " ") != "delete-refused" {
		t.Errorf("a delete answered NotFound: %v %v, want could-not-tell after the delete was asked", order, err)
	}

	// GOING OR GONE: no golden of the node's.
	for _, state := range []awsmicrovm.ImageState{awsmicrovm.ImageDeleting, awsmicrovm.ImageDeleted} {
		going := newBuildRig(t)
		arnGoing := going.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"),
			awsmicrovm.VersionSuccessful)
		going.images.imageState = map[string]awsmicrovm.ImageState{arnGoing: state}

		if disks, err := going.p.GoldenDisks(t.Context()); err != nil || len(disks) != 0 {
			t.Errorf("an image %s is listed as %+v (%v), want no golden", state, disks, err)
		}
	}
}

// A NAME LISTED AS TWO IMAGES IS COULD-NOT-TELL, never one of them judged.
func TestANameListedTwiceIsCouldNotTell(t *testing.T) {
	t.Parallel()

	br := newBuildRig(t)
	br.images.plant(provider.InstanceName(otherBuilder), ownerTags("deployment-1"), awsmicrovm.VersionSuccessful)
	br.images.mu.Lock()
	foreign := "arn:aws:lambda:us-west-2:444455556666:microvm-image:" + provider.InstanceName(otherBuilder)
	br.images.versions[foreign] = &fakeVersion{state: awsmicrovm.VersionSuccessful}
	// BOTH THIS DEPLOYMENT'S, so judging either one would delete it.
	br.images.tags[foreign] = ownerTags("deployment-1")
	br.images.mu.Unlock()

	br.order = nil

	if err := br.p.ReclaimGolden(t.Context(), otherBuilder); err == nil || errors.Is(err, provider.ErrGoldenInUse) ||
		len(br.order) != 0 {
		t.Errorf("a name listed twice: %v %v, want could-not-tell and nothing deleted", br.order, err)
	}
}
