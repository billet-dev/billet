package app

import (
	"context"
	"io"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/provider/firecracker"
	"github.com/billet-dev/billet/internal/store/ceph"
	"github.com/billet-dev/billet/internal/thinroot"
)

// poolRootDisk is a root pool node's disk (#707): a job's own root on the node's pool, and
// every other disk (a golden build's, a restore's, a workspace's and its views, a browser
// session's, a completion root's) in the site's store, which alone can capture, publish,
// share or keep one. A launch chooses by RootDiskFor; anything asked of the composite
// itself is the store's but a teardown's discard and the pool's purge and pool-full stop,
// so a call never classified never lands on the pool.
//
// NOTHING IS PROMOTED: each capability is forwarded by name, so one the provider asks for
// that this does not route is one it does not have, which the provider refuses and the
// structural test (rootpooldisk_test.go) fails on, never a store's answer for the pool's.
type poolRootDisk struct {
	thin  *thinroot.Disk
	store cephRootDisk
}

// PoolRootDisk is a root pool node's disk: thin for a job's own root, and client, the site's
// store thin's origins are cloned from, for every other.
func PoolRootDisk(thin *thinroot.Disk, client *ceph.Client) firecracker.RootDisk {
	return poolRootDisk{thin: thin, store: cephRootDisk{client}}
}

var (
	_ firecracker.RootDisk              = poolRootDisk{}
	_ firecracker.LaunchRootDisks       = poolRootDisk{}
	_ firecracker.RootStores            = poolRootDisk{}
	_ firecracker.RecordedRootDiscarder = poolRootDisk{}
	_ firecracker.CaptureGenerations    = poolRootDisk{}
	_ firecracker.GoldenRootDisk        = poolRootDisk{}
	_ firecracker.GoldenFileStore       = poolRootDisk{}
	_ firecracker.WorkspaceVolumes      = poolRootDisk{}
	_ firecracker.WorkspaceViews        = poolRootDisk{}
	_ firecracker.WorkspaceSuspensions  = poolRootDisk{}
	_ firecracker.LostRoots             = poolRootDisk{}

	// A JOB'S DISK ON THE POOL MAKES ITS CLONE IN THE STORE WHEN THE POOL CANNOT TAKE IT,
	// recording the store first.
	_ firecracker.RecordingRootDisk = (*thinroot.Disk)(nil)
)

// RootDiskFor is the pool's disk for a job's own root, and the store's for anything else.
func (d poolRootDisk) RootDiskFor(use firecracker.RootUse) firecracker.RootDisk {
	if use == firecracker.RootForJob {
		return d.thin
	}

	return d.store
}

// ResolveGeneration asks the store, which holds every generation.
func (d poolRootDisk) ResolveGeneration(ctx context.Context, image, guestContract string) (string, error) {
	return d.store.ResolveGeneration(ctx, image, guestContract)
}

// GenerationBytes asks the store, which holds every generation (#516 stage 4c).
func (d poolRootDisk) GenerationBytes(ctx context.Context, image string) (int64, error) {
	return d.store.GenerationBytes(ctx, image)
}

// CloneRoot is the store's: a launch the provider did not route is never put on the pool.
func (d poolRootDisk) CloneRoot(ctx context.Context, image, name string, capacity config.ByteSize) (string, error) {
	return d.store.CloneRoot(ctx, image, name, capacity)
}

// KernelFor asks the store.
func (d poolRootDisk) KernelFor(ctx context.Context, image, generation string) (string, bool, error) {
	return d.store.KernelFor(ctx, image, generation)
}

// GenerationGone asks the store, whose errors every clone of a generation wraps.
func (d poolRootDisk) GenerationGone(err error) bool { return d.store.GenerationGone(err) }

// DiscardRoot discards a root disk whose jail recorded no store, as a pool node always did:
// a volume the pool holds is marked, and anything else goes to the store.
func (d poolRootDisk) DiscardRoot(ctx context.Context, name string) error {
	return d.thin.DiscardRoot(ctx, name)
}

// DiscardRootRecorded discards a root disk where its jail recorded it was made: a pool's
// record on the pool; a store's in the store, by the pool's disk only when its registry names
// a volume of the name too (a job whose first try made a clone in the store), or that cannot
// be told. Otherwise straight in the store, once the record is proved this store's, so a
// golden build's or a workspace's teardown never waits on the pool's lock, which a purge holds
// across a discard a worn drive stalls.
func (d poolRootDisk) DiscardRootRecorded(ctx context.Context, name, recorded string) error {
	if recorded == thinroot.RootStore {
		return d.thin.DiscardRootRecorded(ctx, name, recorded)
	}

	if held, err := d.thin.HoldsVolume(name); err != nil || held {
		return d.thin.DiscardRootRecorded(ctx, name, recorded)
	}

	if err := d.thin.RootStoreHolds(ctx, name, recorded); err != nil {
		return err
	}

	return d.store.DiscardRoot(ctx, name)
}

// PinStore binds through to the store, the one client every disk of the pool's is (#2369).
func (d poolRootDisk) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	return d.store.PinStore(ctx, expected)
}

// PinRootStore is the pool's judgement, as RootStoreHolds is: its own volumes bind nothing (#2369).
func (d poolRootDisk) PinRootStore(ctx context.Context, name, recorded string) (context.Context, error) {
	return d.thin.PinRootStore(ctx, name, recorded)
}

// RootStoreID names the store, where a launch not chosen through RootDiskFor makes its clone.
func (d poolRootDisk) RootStoreID(ctx context.Context) (string, error) {
	return d.store.RootStoreID(ctx)
}

// RootStoreHolds is the pool's judgement, which holds its own record and proves a store's.
func (d poolRootDisk) RootStoreHolds(ctx context.Context, name, recorded string) error {
	return d.thin.RootStoreHolds(ctx, name, recorded)
}

// PurgeTrash purges the pool's discarded volumes, then the store's trash.
func (d poolRootDisk) PurgeTrash(ctx context.Context) (int, error) { return d.thin.PurgeTrash(ctx) }

// LostWrites are the guests whose pool lost their writes.
func (d poolRootDisk) LostWrites(ctx context.Context) ([]string, error) {
	return d.thin.LostWrites(ctx)
}

// StillLost asks the pool again which guests' root disks are marked as having lost writes.
func (d poolRootDisk) StillLost(ctx context.Context, names []string) ([]string, error) {
	return d.thin.StillLost(ctx, names)
}

// FreeGeneration names a capture's generation on a builder's clone in the store.
func (d poolRootDisk) FreeGeneration(ctx context.Context, name string, at time.Time) (string, error) {
	return d.store.FreeGeneration(ctx, name, at)
}

// PublishRoot publishes a builder's clone in the store as its golden.
func (d poolRootDisk) PublishRoot(ctx context.Context, name, golden, generation string,
	meta map[string]string,
) (string, error) {
	return d.store.PublishRoot(ctx, name, golden, generation, meta)
}

// RemoveRootGeneration removes a capture's generation from a builder's clone in the store.
func (d poolRootDisk) RemoveRootGeneration(ctx context.Context, name, generation string) error {
	return d.store.RemoveRootGeneration(ctx, name, generation)
}

// WithdrawRoot withdraws a golden's system disk from the store.
func (d poolRootDisk) WithdrawRoot(ctx context.Context, ref, name string) error {
	return d.store.WithdrawRoot(ctx, ref, name)
}

// CloneGolden clones a golden's system disk in the store, for a restore.
func (d poolRootDisk) CloneGolden(ctx context.Context, ref, name string) (string, error) {
	return d.store.CloneGolden(ctx, ref, name)
}

// GoldenNameFree asks the store.
func (d poolRootDisk) GoldenNameFree(ctx context.Context, golden string) error {
	return d.store.GoldenNameFree(ctx, golden)
}

// GenerationComponents asks the store.
func (d poolRootDisk) GenerationComponents(ctx context.Context, ref string) ([]string, bool, error) {
	return d.store.GenerationComponents(ctx, ref)
}

// GenerationChrome asks the store.
func (d poolRootDisk) GenerationChrome(ctx context.Context, ref string) (string, bool, error) {
	return d.store.GenerationChrome(ctx, ref)
}

// GoldenSourceLive asks the store.
func (d poolRootDisk) GoldenSourceLive(ctx context.Context, name string) error {
	return d.store.GoldenSourceLive(ctx, name)
}

// GoldenSourceHere asks the store.
func (d poolRootDisk) GoldenSourceHere(ctx context.Context, ref string) (bool, error) {
	return d.store.GoldenSourceHere(ctx, ref)
}

// StoreID names the store goldens' files are kept in.
func (d poolRootDisk) StoreID(ctx context.Context) (string, error) { return d.store.StoreID(ctx) }

// ShareGoldenFiles shares a golden's files through the store.
func (d poolRootDisk) ShareGoldenFiles(
	ctx context.Context, builder, deployment string, state io.Reader, stateSize int64, memory io.Reader,
	memorySize int64, record []byte,
) error {
	return d.store.ShareGoldenFiles(ctx, builder, deployment, state, stateSize, memory, memorySize, record)
}

// SharedGolden asks the store.
func (d poolRootDisk) SharedGolden(ctx context.Context, builder string) ([]byte, string, int64, int64, error) {
	return d.store.SharedGolden(ctx, builder)
}

// FetchGoldenFiles fetches a golden's files from the store.
func (d poolRootDisk) FetchGoldenFiles(ctx context.Context, builder string, state, memory io.Writer,
	stateSize, memorySize int64,
) error {
	return d.store.FetchGoldenFiles(ctx, builder, state, memory, stateSize, memorySize)
}

// GoldenDisks lists the store's goldens.
func (d poolRootDisk) GoldenDisks(ctx context.Context) ([]provider.GoldenDisk, error) {
	return d.store.GoldenDisks(ctx)
}

// ReclaimGolden reclaims a golden from the store.
func (d poolRootDisk) ReclaimGolden(ctx context.Context, builder, deployment string) error {
	return d.store.ReclaimGolden(ctx, builder, deployment)
}

// TrashedGoldenClones asks the store.
func (d poolRootDisk) TrashedGoldenClones(ctx context.Context, builder string) ([]string, error) {
	return d.store.TrashedGoldenClones(ctx, builder)
}

// ClaimWorkspaceVolume claims a workspace's checkout in the store.
func (d poolRootDisk) ClaimWorkspaceVolume(ctx context.Context, name, deployment string, sizeBytes int64) error {
	return d.store.ClaimWorkspaceVolume(ctx, name, deployment, sizeBytes)
}

// MapWorkspaceVolume maps a workspace's checkout from the store.
func (d poolRootDisk) MapWorkspaceVolume(ctx context.Context, name, deployment string) (string, error) {
	return d.store.MapWorkspaceVolume(ctx, name, deployment)
}

// UnmapWorkspaceVolume unmaps a workspace's checkout.
func (d poolRootDisk) UnmapWorkspaceVolume(ctx context.Context, name, deployment string) error {
	return d.store.UnmapWorkspaceVolume(ctx, name, deployment)
}

// DiscardWorkspaceVolume discards a workspace's checkout in the store.
func (d poolRootDisk) DiscardWorkspaceVolume(ctx context.Context, name, deployment string) error {
	return d.store.DiscardWorkspaceVolume(ctx, name, deployment)
}

// MarkWorkspaceVolumeAttached marks a workspace's checkout attached in the store.
func (d poolRootDisk) MarkWorkspaceVolumeAttached(ctx context.Context, name, deployment string) error {
	return d.store.MarkWorkspaceVolumeAttached(ctx, name, deployment)
}

// WorkspaceVolumeAttached asks the store.
func (d poolRootDisk) WorkspaceVolumeAttached(ctx context.Context, name, deployment string) (bool, error) {
	return d.store.WorkspaceVolumeAttached(ctx, name, deployment)
}

// SnapshotWorkspaceView takes a workspace's view in the store.
func (d poolRootDisk) SnapshotWorkspaceView(ctx context.Context, volume, deployment, view string, owner int64) error {
	return d.store.SnapshotWorkspaceView(ctx, volume, deployment, view, owner)
}

// WorkspaceView asks the store.
func (d poolRootDisk) WorkspaceView(ctx context.Context, volume, deployment, view string) (int64, bool, error) {
	return d.store.WorkspaceView(ctx, volume, deployment, view)
}

// RemoveWorkspaceView removes a workspace's view from the store.
func (d poolRootDisk) RemoveWorkspaceView(ctx context.Context, volume, deployment, view string) error {
	return d.store.RemoveWorkspaceView(ctx, volume, deployment, view)
}

// CloneWorkspaceView clones a workspace's view in the store, for a fork.
func (d poolRootDisk) CloneWorkspaceView(ctx context.Context, volume, deployment, view, clone string) (string, error) {
	return d.store.CloneWorkspaceView(ctx, volume, deployment, view, clone)
}

// MapForkView maps a fork's view from the store.
func (d poolRootDisk) MapForkView(ctx context.Context, clone, deployment string) (string, error) {
	return d.store.MapForkView(ctx, clone, deployment)
}

// ReleaseForkView releases a fork's view in the store.
func (d poolRootDisk) ReleaseForkView(ctx context.Context, clone, deployment, imageID, volume, view string) error {
	return d.store.ReleaseForkView(ctx, clone, deployment, imageID, volume, view)
}

// SnapshotSuspension takes a workspace's suspension in the store, where its root is.
func (d poolRootDisk) SnapshotSuspension(ctx context.Context, root, deployment, workspace, generation string) error {
	return d.store.SnapshotSuspension(ctx, root, deployment, workspace, generation)
}

// UnsnapshotSuspension removes an aborted suspension from the store.
func (d poolRootDisk) UnsnapshotSuspension(ctx context.Context, root, deployment, generation string) error {
	return d.store.UnsnapshotSuspension(ctx, root, deployment, generation)
}

// RenameSuspension renames a complete suspension's root in the store.
func (d poolRootDisk) RenameSuspension(ctx context.Context, root, deployment, generation string) error {
	return d.store.RenameSuspension(ctx, root, deployment, generation)
}

// ResumeRoot gives a suspended root in the store to its resume.
func (d poolRootDisk) ResumeRoot(ctx context.Context, generation, deployment, workspace, root string) (string, error) {
	return d.store.ResumeRoot(ctx, generation, deployment, workspace, root)
}

// ReturnSuspendedRoot renames a resume's root back in the store.
func (d poolRootDisk) ReturnSuspendedRoot(ctx context.Context, root, deployment, generation string) error {
	return d.store.ReturnSuspendedRoot(ctx, root, deployment, generation)
}

// RemoveResumedSnapshot removes a woken resume's suspension from the store.
func (d poolRootDisk) RemoveResumedSnapshot(ctx context.Context, root, deployment, generation string) error {
	return d.store.RemoveResumedSnapshot(ctx, root, deployment, generation)
}

// DiscardLostRoot removes from the store a root another host was lost with (#2336): only a job's own root is in a
// node's pool, which goes with its host.
func (d poolRootDisk) DiscardLostRoot(ctx context.Context, compute, deployment string, generations []string) error {
	return d.store.DiscardLostRoot(ctx, compute, deployment, generations)
}

// DiscardSuspended removes a suspended root from the store.
func (d poolRootDisk) DiscardSuspended(ctx context.Context, generation, deployment, workspace string) error {
	return d.store.DiscardSuspended(ctx, generation, deployment, workspace)
}

// SnapshotVolumeGeneration takes a suspension of a workspace's volume in the store.
func (d poolRootDisk) SnapshotVolumeGeneration(ctx context.Context, volume, deployment, generation string) error {
	return d.store.SnapshotVolumeGeneration(ctx, volume, deployment, generation)
}

// VolumeGenerationClean asks the store.
func (d poolRootDisk) VolumeGenerationClean(ctx context.Context, volume, deployment, generation string) (bool, error) {
	return d.store.VolumeGenerationClean(ctx, volume, deployment, generation)
}

// RemoveVolumeGeneration removes a suspension of a workspace's volume from the store.
func (d poolRootDisk) RemoveVolumeGeneration(ctx context.Context, volume, deployment, generation string) error {
	return d.store.RemoveVolumeGeneration(ctx, volume, deployment, generation)
}
