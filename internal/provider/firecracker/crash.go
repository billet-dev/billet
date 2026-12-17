package firecracker

// crashStep names a point in a suspension, its undo or a resume where a node may be killed
// (#514): the closed list the real crash matrix walks, each a step whose record is durable
// before it. A
// build without the billetcrash tag never crashes at one (crash_off.go).
type crashStep string

// The steps of a suspension, in order.
const (
	crashSuspendBegun     crashStep = "suspend-begun"
	crashSuspendBarrier   crashStep = "suspend-barrier"
	crashSuspendSnapshots crashStep = "suspend-snapshots"
	crashSuspendScratch   crashStep = "suspend-scratch"
	crashSuspendCaptured  crashStep = "suspend-captured"
	crashSuspendSealed    crashStep = "suspend-sealed"
	crashSuspendRecorded  crashStep = "suspend-recorded"
	crashSuspendComplete  crashStep = "suspend-complete"
	crashSuspendRenamed   crashStep = "suspend-renamed"
)

// The steps of a failed suspension's undo, in order: its storage undone (the sealed files
// and both snapshots gone), then its VMM resumed, before its guest is asked to let go.
const (
	crashUndoInvalidated crashStep = "undo-invalidated"
	crashUndoResumed     crashStep = "undo-resumed"
)

// The steps of a resume, in order: its generation claimed, its root renamed to its VMM's and
// mapped, its scratch holding the opened state and memory, its claim moved to loading, its state
// loaded and its VMM running, its wake first recorded asked, its claim moved to woken, and its
// guest recorded woken in its jail.
//
// THE MATRIX RESTARTS A KILLED NODE WITH BILLET_CRASH_AT UNSET: a resume asked again by the
// same instance writes its claim again, so a step left armed would kill it there again.
const (
	crashResumeClaimed    crashStep = "resume-claimed"
	crashResumeRoot       crashStep = "resume-root"
	crashResumePlaced     crashStep = "resume-placed"
	crashResumeLoading    crashStep = "resume-loading"
	crashResumeLoaded     crashStep = "resume-loaded"
	crashResumeWaking     crashStep = "resume-waking"
	crashResumeClaimWoken crashStep = "resume-claim-woken"
	crashResumeWoken      crashStep = "resume-woken"
)

// crashSteps is the closed list: a suspension's steps in the order it passes them, then its
// undo's, then a resume's.
var crashSteps = []crashStep{
	crashSuspendBegun, crashSuspendBarrier, crashSuspendSnapshots, crashSuspendScratch, crashSuspendCaptured,
	crashSuspendSealed, crashSuspendRecorded, crashSuspendComplete, crashSuspendRenamed,
	crashUndoInvalidated, crashUndoResumed,
	crashResumeClaimed, crashResumeRoot, crashResumePlaced, crashResumeLoading, crashResumeLoaded,
	crashResumeWaking, crashResumeClaimWoken, crashResumeWoken,
}
