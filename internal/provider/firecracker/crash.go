package firecracker

// crashStep names a point in a suspension or a resume where a node may be killed (#514): the
// closed list the real crash matrix walks, each a step whose record is durable before it. A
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

// crashSteps is the closed list, in the order a suspension passes them.
var crashSteps = []crashStep{
	crashSuspendBegun, crashSuspendBarrier, crashSuspendSnapshots, crashSuspendScratch, crashSuspendCaptured,
	crashSuspendSealed, crashSuspendRecorded, crashSuspendComplete, crashSuspendRenamed,
}
