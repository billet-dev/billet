package firecracker

import "context"

// WorkspaceSuspensions is a root disk that keeps a suspended workspace's disks (#514): its root,
// snapshotted and then renamed for its generation until a resume renames it back to a compute's
// root, and its checkout volume's snapshot. Every name is made from ids alone, and the caller
// records each before asking for it, so a call asked again finds what an earlier one made.
type WorkspaceSuspensions interface {
	// SnapshotSuspension takes the suspension's snapshot of root, flushed and paused, and stamps
	// it with deployment, workspace and generation; a failure removes what it may have made.
	SnapshotSuspension(ctx context.Context, root, deployment, workspace, generation string) error
	// UnsnapshotSuspension removes the suspension's snapshot and stamp from root, before the
	// suspension is complete: an abort's.
	UnsnapshotSuspension(ctx context.Context, root, deployment, generation string) error
	// RenameSuspension renames root, carrying the suspension, to the suspended disk of
	// generation: only once the suspension is complete, since nothing undoes it.
	RenameSuspension(ctx context.Context, root, deployment, generation string) error
	// ResumeRoot proves the suspended disk of generation is deployment's suspension of workspace
	// and unwritten since its snapshot, renames it root and maps it here, answering the device.
	ResumeRoot(ctx context.Context, generation, deployment, workspace, root string) (string, error)
	// ReturnSuspendedRoot unmaps root here and renames it back to the suspended disk of
	// generation, keeping its bytes: a resume's unwind, never a discard.
	ReturnSuspendedRoot(ctx context.Context, root, deployment, generation string) error
	// RemoveResumedSnapshot removes the suspension's snapshot and stamp from root once its
	// resumed guest is proved running.
	RemoveResumedSnapshot(ctx context.Context, root, deployment, generation string) error
	// DiscardSuspended removes deployment's suspended disk of workspace's generation, its
	// snapshot first; one already gone is success, and one of another workspace is refused.
	DiscardSuspended(ctx context.Context, generation, deployment, workspace string) error
	// SnapshotVolumeGeneration takes the suspension's snapshot of deployment's checkout volume.
	SnapshotVolumeGeneration(ctx context.Context, volume, deployment, generation string) error
	// VolumeGenerationClean reports whether nothing was written to the volume since that
	// snapshot.
	VolumeGenerationClean(ctx context.Context, volume, deployment, generation string) (bool, error)
	// RemoveVolumeGeneration removes that snapshot; one gone, or a volume gone, is success.
	RemoveVolumeGeneration(ctx context.Context, volume, deployment, generation string) error
}
