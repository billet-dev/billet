package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/junioryono/billet/internal/provider"
)

// replayCapture answers what an earlier capture of the golden build id published as snapshot
// for scope, when the store holds it and it binds to this build (publishedCapture), with
// replayed true; replayed false, and nothing done, where the store holds nothing under that
// name, so the capture goes on as a first one. An application's build is held to the
// application and the tokens the capture clears, as a first capture is (admitCapture).
//
// SYNCED AGAIN, since the lost answer may have been the one saying the publication was not
// yet durable: a sync that fails answers the evidence with errPublishedNotDurable, as a first
// capture does. WHAT ITS GENERATION CARRIES IS READ AGAIN (#1230), and a read that fails
// fails the replay, asked again, rather than answer a golden recorded as carrying nothing.
// THE REVISION IS THE ONE ITS GUEST SAID before it was paused, from the jail's record, since
// a paused guest can be asked nothing.
func (p *Provider) replayCapture(ctx context.Context, id, snapshot, scope string, app *provider.GoldenApplication,
	cleared []provider.ClearedToken, goldens GoldenRootDisk,
) (provider.SnapshotEvidence, bool, error) {
	var (
		ev     provider.SnapshotEvidence
		shape  guestShape
		found  bool
		record captureRecord
	)

	// THE CAPTURE'S OWN WORDS for a build that is not there, before the jail is locked.
	if _, there, err := p.findJail(id); err != nil || !there {
		if err == nil {
			err = fmt.Errorf("firecracker: there is no microVM %s to capture", id)
		}

		return provider.SnapshotEvidence{}, false, err
	}

	if err := p.withOwnJail(ctx, id, func(j jail) error {
		res, err := resourcesOf(j)
		if err != nil {
			return err
		}

		if shape, err = shapeOf(j); err != nil {
			return err
		}

		if !shape.GoldenBuild {
			return fmt.Errorf("firecracker: %s was not launched as a golden build, and only a golden build, "+
				"which holds nothing per-lease, is captured", id)
		}

		if ev, found, err = p.publishedCapture(j, res, shape, snapshot, scope); err != nil || !found {
			return err
		}

		if err := admitCapture(id, res, app, cleared, p.buildNow()); err != nil {
			return err
		}

		record = *res.Capture

		return nil
	}); err != nil || !found {
		return provider.SnapshotEvidence{}, false, err
	}

	components, recorded, err := goldens.GenerationComponents(ctx, shape.Image)
	if err != nil {
		return provider.SnapshotEvidence{}, true, fmt.Errorf("firecracker: capture %s again: read what its "+
			"generation carries: %w", id, err)
	}

	if recorded {
		ev.Components = &components
	}

	ev.BarrierRevision = record.Revision

	p.log.Info("a golden build's capture was asked again after it published; answering what it published",
		"runner", id, "snapshot", snapshot)

	store := p.snapshotsDir()

	if err := p.syncDir(store); err != nil {
		return ev, true, fmt.Errorf("firecracker: %w: sync the published snapshot %s: %w",
			errPublishedNotDurable, snapshot, err)
	}

	if err := p.syncDir(filepath.Dir(store)); err != nil {
		return ev, true, fmt.Errorf("firecracker: %w: sync the snapshot store %s: %w",
			errPublishedNotDurable, store, err)
	}

	return ev, true, nil
}

// pausedAskBound bounds the one VMM call a hold asks under the lease's lock, which a node's
// launches, teardowns and List wait behind: a VMM that answers nothing in it is asked at its
// hold as before.
const pausedAskBound = 2 * time.Second

// pausedPublished reports whether j's VMM is paused, by its own account, with what its jail
// records a capture asking for published and binding to it (publishedCapture). A VMM that
// does not answer, or one that runs, is false, and is asked at its hold as before. The
// caller holds the lease's lock.
func (p *Provider) pausedPublished(ctx context.Context, j jail, res resources) (bool, error) {
	if res.Capture == nil {
		return false, nil
	}

	// A VMM THAT DOES NOT ANSWER, OR ONE THAT RUNS, is asked at its hold as before, which says
	// what it can of a guest that cannot be reached.
	info, infoErr := p.apiAs(j.socket(), res.UID).withTimeout(pausedAskBound).info(ctx)
	paused := infoErr == nil && info.State == statePaused

	if !paused {
		return false, nil
	}

	if info.ID != j.id {
		return false, fmt.Errorf("firecracker: the vmm answering for %s calls itself %s", j.id, bounded(info.ID))
	}

	shape, err := shapeOf(j)
	if err != nil {
		return false, err
	}

	_, found, err := p.publishedCapture(j, res, shape, res.Capture.Snapshot, res.Capture.Scope)

	return found, err
}

// recordPublished records in j's capture record the system disk and the record's digest its
// capture just published, which a replay is then held to exactly. A record that cannot be
// written fails nothing: a replay then binds by the rest, as one does whose capture ended
// before it could say them. The caller holds the lease's lock.
func (p *Provider) recordPublished(j jail, claimed resources, disk, digest string) {
	res, err := claimedResources(j, claimed)
	if err == nil && res.Capture != nil {
		res.Capture.Disk, res.Capture.Record = disk, digest
		err = p.writeResources(j, res)
	}

	if err != nil {
		p.log.Warn("could not record what a capture published; a capture asked again binds to it by the rest",
			"runner", j.id, "error", err)
	}
}

// publishedCapture answers the evidence of the golden published here as snapshot, with found
// true, when it is what this golden build's capture published for scope; found false where
// the store holds nothing under that name. The caller holds the lease's lock.
//
// BOUND TO WHAT THE JAIL AND THE CAPTURE SAY, NEVER THE RECORD TO ITSELF: this deployment, this
// build's lease, the scope asked and the snapshot and scope the jail recorded its capture
// asking (#1434), a system disk that is this build's golden at a generation the jail recorded
// its captures naming, the guest shape and image it booted, and a fingerprint its host fields
// give. A publication under that name that differs in any of them is refused, never answered
// as this capture's and never captured over: billet never replaces a published snapshot.
func (p *Provider) publishedCapture(j jail, res resources, shape guestShape, snapshot, scope string) (
	provider.SnapshotEvidence, bool, error,
) {
	store, err := openOwnedDir(unix.AT_FDCWD, p.snapshotsDir())
	if errors.Is(err, provider.ErrGoldenAbsent) {
		return provider.SnapshotEvidence{}, false, nil
	}

	if err != nil {
		return provider.SnapshotEvidence{}, false, fmt.Errorf("firecracker: the snapshot store: %w", err)
	}
	defer unix.Close(store)

	dirFD, err := openOwnedDir(store, snapshot)
	if errors.Is(err, provider.ErrGoldenAbsent) {
		return provider.SnapshotEvidence{}, false, nil
	}

	if err != nil {
		return provider.SnapshotEvidence{}, false, fmt.Errorf("firecracker: the snapshot %s: %w", snapshot, err)
	}

	dir := os.NewFile(uintptr(dirFD), filepath.Join(p.snapshotsDir(), snapshot))
	defer dir.Close()

	record, raw, err := readCompatibilityBytes(dir, filepath.Join(dir.Name(), compatibilityFile))
	if err != nil {
		return provider.SnapshotEvidence{}, false, err
	}

	if why := bindsTo(record, recordDigest(raw), p.owner, j, res, shape, snapshot, scope); why != "" {
		return provider.SnapshotEvidence{}, false, fmt.Errorf("firecracker: %w: %s is already published here and "+
			"is not what this capture of %s published: %s", errSnapshotNotExpected, snapshot, j.id, why)
	}

	return record.evidence(recordDigest(raw)), true, nil
}

// bindsTo is why record, published as bytes whose digest is digest, is not what the capture of j,
// a jail of the deployment owner, asked for as snapshot and scope published, or "" where it is.
// Where the jail recorded what its capture published, the record is held to exactly those bytes
// and that disk; where the capture ended before it could say them, to everything else.
func bindsTo(record compatibility, digest, owner string, j jail, res resources, shape guestShape, snapshot,
	scope string,
) string {
	lease, _ := provider.LeaseOf(j.id)

	golden, err := goldenNameFor(j.id)
	if err != nil {
		return err.Error()
	}

	generation, onGolden := strings.CutPrefix(record.Disk, golden+"@")

	switch {
	case res.Capture == nil:
		return "the build's jail records no capture"
	case res.Capture.Snapshot != snapshot || res.Capture.Scope != scope:
		return fmt.Sprintf("the build's capture asked for %s for scope %s", bounded(res.Capture.Snapshot),
			bounded(res.Capture.Scope))
	case res.Capture.Record != "" && (digest != res.Capture.Record || record.Disk != res.Capture.Disk):
		return "it is not the record this build's capture published"
	case record.Deployment != owner:
		return "it was published by deployment " + bounded(record.Deployment)
	case record.Builder != lease:
		return "it was published from the build " + bounded(record.Builder)
	case record.Scope != scope:
		return "it was published for scope " + bounded(record.Scope)
	case !onGolden || !slices.Contains(res.Captures, generation):
		return "its system disk " + bounded(record.Disk) + " is not one this build's captures named"
	case record.Image != shape.Image || record.VCPUs != shape.VCPUs || record.Memory != shape.Memory ||
		record.DriveSlots != shape.DriveSlots:
		return "it records another guest than the build booted"
	case record.fingerprint() != record.Fingerprint:
		return "its fingerprint is not what its host fields give"
	}

	return ""
}
