// Package nodeapi is the wire between a control plane and a compute host.
//
// THE NODE DIALS OUT AND NEVER LISTENS, which is the property the whole
// deployment story rests on: a host behind NAT, on a home network, or in a
// locked-down VPC needs no inbound reachability, no port forward and no tunnel.
// GitHub's own runner works this way and so does billet's scale-set listener, so
// this is the third place in the codebase using the same shape rather than a new
// idea.
//
// That inverts the obvious client/server roles for half the traffic. The server
// has work for the node — launch this, destroy that — but cannot call it, so the
// node long-polls for commands. Everything else (registering, reading and
// writing leases) is an ordinary request in the direction the connection was
// opened.
//
// WHY NOT gRPC: billet already speaks long-poll to GitHub and already has to
// reason about its failure modes — a poll that outlives its lease TTL, a
// redelivered message, a session that ends mid-poll. Reusing that shape means
// one set of failure modes to understand instead of two, and keeps the single
// static binary free of a protobuf toolchain.
package nodeapi

import (
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lease"
)

// Version is the newest wire this build speaks, and MinVersion the oldest.
//
// A RANGE RATHER THAN A NUMBER. A node and a server are separately deployed and
// WILL be different builds — that is the point of splitting them — and an
// equality check makes the first protocol change a fleet-wide maintenance
// window: every node in the field is refused the instant the control plane is
// replaced, permanently, because a refusal is not something a node retries. So
// registration negotiates the highest version both builds speak, and a pair with
// no overlap is refused with a message naming which side to upgrade rather than
// a decode error halfway through a launch.
//
// THE FLOOR IS A PROMISE ABOUT MEANING, NOT ABOUT DECODING. Every paragraph
// below records a version whose SEMANTICS changed, and the ones under the floor
// are unsafe rather than merely old — a build must not offer to speak one just
// because the fields still parse.
//
// VERSION 2 ADDED THE CAPACITY A NODE CONTRIBUTES, and its site. A version 1
// node reports neither, and a server that read the absent numbers as zero would
// register a host nothing can ever be placed on — silently, because a node with
// no capacity is indistinguishable from a busy one. Refusing the registration is
// the correct outcome rather than an inconvenience, which is what this bump buys.
//
// VERSION 7 CHANGED WHAT A DESTROY RESULT MEANS, WITHOUT CHANGING ITS SHAPE, and
// that is exactly why it needs a bump. CommandResult.Custody is an old field
// that decodes fine in every direction; what is new is that a DESTROY may now
// set it. Both mixed pairings are unsafe, and neither produces an error:
//
//	old node -> new server   The old node reports OK on a terminate AWS merely
//	                         accepted, so the server has nothing to infer custody
//	                         from and releases the lease while the guest is still
//	                         running. The bug this version exists to fix, intact.
//	new node -> old server   The node sets Custody; a server built before this
//	                         change does not read it on a DESTROY result — it read
//	                         it only on a launch — so it treats the answer as an
//	                         ordinary failure and retries, and the retry is
//	                         answered by a node that now holds the lease in
//	                         custody, which that server again cannot see.
//
// A silent wrong answer is the case a version refusal is for. Two builds that
// disagree about what a result MEANS are as incompatible as two that disagree
// about its fields, and only one of those is visible to a decoder.
//
// VERSION 8 ADDS THE ORDERED EC2 SHAPES TO REGISTRATION AND MAKES A LEASE
// explicitly carry its requested size, charged size, and selected instance type.
// An older control plane would account only the tier while the node buys the
// shape, under-counting every lease silently, so mixed versions are refused.
//
// VERSION 9 ADDS THE BUILDKIT CACHE-MOUNT CEILING TO A LAUNCH. Silently dropping
// it would publish state outside the tier's storage policy, so mixed versions
// are refused rather than treating the field as an optional optimisation.
//
// VERSION 10 ADDS EACH EC2 SHAPE'S PRICE TO REGISTRATION. A new server paired
// with an old node would otherwise record every price as zero and understate the
// deployment-wide cost report without an error.
//
// VERSION 12 MAKES TRUST AND CACHE SCOPE PROPERTIES OF A POOL, AND CARRIES THE
// trusted pool's workflow boundary. An old server would still derive authority
// from the assignment that caused a pooled runner to launch, even though GitHub
// may give that runner another job. Mixed pairings are refused.
//
// VERSION 13 MAKES THE WIRE A NEGOTIATED RANGE, and has a registration name the
// node's release. Nothing a server sends changed, which is what makes 12 a
// version a 13 control plane can still speak rather than one it merely tolerates.
//
// VERSION 14 ADDS THE COMPUTE BARRIER: a control plane may ask a host what it is
// running, and treat a fenced, continuously empty answer as evidence that the
// host holds no compute. It is ADDITIVE — nothing a 12 or 13 pairing does
// changes — so those versions stay speakable, and what a 12/13 node cannot do is
// ANSWER. That absence is reported rather than assumed: `billet drain --wait`
// names such a host as too old to be asked and refuses to call the fleet clear
// on its behalf, because "did not answer" and "is running nothing" are the two
// facts this whole mechanism exists to keep apart.
//
// VERSION 15 ADDS THE UPGRADE COMMAND, and adds nothing a node must understand in
// order to keep working. A node below it is never SENT one — the server gates on
// VersionNodeUpgrade — so it goes on launching, destroying, sweeping and tending
// exactly as before, and converges when somebody upgrades it by hand or through
// the packaged updater. That is what keeps 12 through 14 versions a 15 control
// plane genuinely speaks rather than ones it merely tolerates, and it is why this
// change does not move MinVersion.
//
// VERSION 17 HAS A REGISTRATION NAME THE CODEBUILD FLEET A NODE DRAWS ON, and it
// is REFUSED rather than reported because it authorises capacity. A reserved
// CodeBuild fleet is one shared pool of instances, so two nodes naming it each
// advertise the whole of it and the deployment promises GitHub twice what AWS will
// run. Neither config file is wrong on its own and only the control plane can see
// both, which is why the fact travels here. MinVersion does not move: `codebuild`
// did not exist below 17, so no build in the field can register as one and omit the
// field, and every 12-through-16 pairing behaves exactly as before.
//
// VERSION 18 HAS A CODEBUILD REGISTRATION NAME THE PARAMETER STORE PATH AND
// REGION THE NODE STAGES RUNNER REGISTRATIONS IN, and it is REPORTED rather than
// refused. A registration a dead node never removed can only be deleted on the
// ledger's authority — the lease terminal, and closed longer ago than any build
// could still run — and only the control plane holds that, while only the node's
// config holds the path. So the path travels here, and the control plane sweeps
// under it. What the field decides is where the sweep LOOKS; every deletion is
// authorised per lease, so a host that sends none loses nothing but the sweep,
// and `billet status` names it as unswept rather than the fleet refusing it. Every
// 12-through-17 pairing behaves exactly as before.
//
// VERSION 16 HAS A REGISTRATION NAME THE MANIFEST THAT PRODUCED THE NODE'S
// BINARY, not just the version it was built as. A rollout resolves a channel
// once, to one immutable signed manifest, and persists that manifest's digest so
// every host installs the same bytes — but convergence was read from the version
// string, which two builds can share and which a moved tag makes identical. It is
// ADDITIVE and REPORTED rather than refused: a node below 16, or one billet did
// not install, names no manifest, and that absence is the entire installed fleet
// on the day this ships — including the hosts that would deliver the build that
// can name one. What the field changes is that a digest which DISAGREES is now a
// fact a rollout can act on, where before there was nothing to disagree with.
//
// VERSION 19 LETS A NODE WITHDRAW FROM PLACEMENT WHEN IT STOPS CLEANLY. A node
// that drains and exits used to say nothing, and nothing in the plane told a
// clean exit from a partition — so the control plane went on assigning work to
// the stopped host for a whole silence window, and each such job waited that
// window out before being placed elsewhere. Silence still means nothing: what
// this adds is a deliberate, authenticated message from the process that holds
// the name, which the plane may act on at once because the node is the authority
// on its own intent. It releases no capacity and marks no disruption; it only
// takes the host out of placement. ADDITIVE, and checked where it is EMITTED: a
// node negotiated below this simply stops as before, because an older control
// plane answers the route with a bare 404 and a node that sent anyway would log
// a decode failure on every clean stop. MinVersion does not move.
//
// VERSION 20 LETS A NODE RECORD WHAT THE CACHE DID FOR A JOB: whether the
// guest's image store was cloned warm and from which generation, and whether the
// Actions cache served locally, spliced upstream or was refused by the kill
// switch. It is an OBSERVATION written onto the lease and its history from a
// closed vocabulary, and it decides nothing about capacity, fencing, identity,
// custody or destruction, so it is REPORTED rather than refused: a node
// negotiated below this sends nothing and the row stays unknown, which is what
// every job recorded before the column existed already reads as. ADDITIVE, and
// checked where it is EMITTED, because an older control plane answers the route
// with a bare 404 and a node that sent anyway would log a decode failure on
// every cache request. MinVersion does not move.
//
// VERSION 21 LETS A NODE NAME THE TIER whose trusted runner-group policy it asks
// the control plane to revalidate. A control plane may serve several GitHub
// targets, each with its own credential, and a runner-group name alone does not
// say which target's App should be asked; the tier does. ADDITIVE: the field is
// omitted below this version, and a control plane serving ONE target answers an
// untargeted request as it always did, while one serving several refuses it and
// names this version, because guessing which credential to validate with is the
// substitution the check exists to prevent. MinVersion does not move.
const (
	// MinVersion is the oldest wire this build still speaks.
	//
	// TWELVE IS THE FLOOR BECAUSE ELEVEN IS WRONG, not because it is old.
	// Under 11 a pooled runner's trust and cache scope come from the assignment
	// that caused it to launch, and GitHub may hand that runner a different job
	// — so a build offering to speak 11 would be offering to be unsafe. The
	// paragraphs above are the record of which versions those are; consult them
	// before ever lowering this.
	MinVersion = 12

	// Version is the newest wire this build speaks, and the one it prefers.
	Version = 147

	// VersionNodeRelease is the version from which a registration names the
	// node's release.
	//
	// WHAT IT DECIDES IS HOW AN ABSENCE READS, not whether one is refused. Below
	// it a build has no release to give, which is the whole installed fleet; at
	// or above it a build that sends none is not saying what it is. Refusing
	// would take a working host out of the fleet over a field that authorises
	// nothing, so `billet status` reports the two differently instead.
	//
	// THE FIRST ENTRY IN A TABLE THE NEXT PROTOCOL CHANGE EXTENDS. A field or a
	// command introduced above MinVersion needs a constant here and a check
	// where it is emitted or read; without one, a node that negotiated an older
	// version silently sends nothing and the far side reads that absence as a
	// zero — the whole failure mode a negotiated wire has and an equality check
	// did not. Whether that check REFUSES or merely reports is decided by what
	// the field authorises: capacity, fencing, identity, custody and destruction
	// fail closed, and a diagnostic does not.
	VersionNodeRelease = 13

	// VersionComputeBarrier is the version from which a node can answer an
	// inventory command.
	//
	// CHECKED WHERE THE COMMAND IS EMITTED, not where it is read. A node below
	// this refuses an unknown kind — correctly, since that is what a refusal is
	// for — but a refusal is not an inventory, and a plane that sent one anyway
	// would burn that host's single command slot on every barrier round for a
	// question it can never answer.
	//
	// alloc.BarrierWireVersion is the same number, held there because
	// internal/alloc cannot import this package. TestBarrierVersionsAgree pins
	// them together.
	VersionComputeBarrier = 14

	// VersionNodeUpgrade is the version from which a node can be told to replace
	// its own billet.
	//
	// GATED RATHER THAN REPORTED, because this one authorises DESTRUCTION of a
	// kind: it stops services and replaces a binary. A node that negotiated an
	// older wire has no handler for the command and would report it unknown —
	// which is the correct refusal, and the gate is what makes the server not send
	// it rather than relying on the node to say no.
	VersionNodeUpgrade = 15

	// VersionNodeDigest is the version from which a registration names the
	// manifest that produced the node's binary.
	//
	// REPORTED, NOT REFUSED, for the reason VersionNodeRelease is: it decides how
	// a rollout READS a host, not capacity, fencing, identity, custody or
	// destruction. Below it a build has no manifest to name, which is every host
	// in the field the day this ships; at or above it a build that names none has
	// no record of what installed it, which is every host installed from a package
	// or built from source. Neither is refused, and `billet status` tells the two
	// apart from a host that named one.
	VersionNodeDigest = 16

	// VersionCodeBuildFleet is the version from which a registration names the
	// reserved-capacity CodeBuild fleet a node draws on.
	//
	// REFUSED RATHER THAN REPORTED, because it authorises CAPACITY. A reserved fleet
	// has one shared pool of instances, so two nodes drawing on the same fleet each
	// advertise the whole of it and the deployment promises GitHub twice what AWS
	// will run — the overcommit escrow exists to prevent, arriving from two config
	// files neither of which is wrong on its own. Only the control plane can see
	// both, so the fleet has to be on the wire and a duplicate has to be refused.
	//
	// THE FLOOR DOES NOT MOVE FOR IT, and this is the one bump so far where that
	// needs no argument about mixed pairings: `codebuild` did not exist below this
	// version, so there is no build in the field that can register as one and omit
	// the field. Every 12-through-16 pairing behaves exactly as before.
	VersionCodeBuildFleet = 17

	// VersionCodeBuildRegistrationPath is the version from which a codebuild
	// registration names the Parameter Store path and region it stages runner
	// registrations in.
	//
	// REPORTED, NOT REFUSED, for the reason VersionNodeRelease is: the field decides
	// where the control plane's sweep of leaked registrations LOOKS, and every
	// deletion it makes is authorised per lease by the ledger — a terminal lease
	// closed longer ago than any build could still be running. A host below this
	// version, or one that sends none, therefore costs nothing but the sweep of its
	// own path, and `billet status` names it as unswept rather than taking a working
	// host out of the fleet over a field that authorises nothing on its own.
	VersionCodeBuildRegistrationPath = 18

	// VersionNodeWithdrawal is the version from which a node can tell the control
	// plane it is leaving.
	//
	// CHECKED WHERE THE MESSAGE IS SENT, like VersionComputeBarrier and for the
	// same reason: below it the route does not exist, an older control plane
	// answers it with a 404 that carries no error body, and a node that sent it
	// anyway would report a decode failure on every clean stop. A node negotiated
	// below this exits exactly as it did before, and the plane forgets it by
	// silence — which is the behaviour this version exists to shorten, not to
	// remove.
	VersionNodeWithdrawal = 19

	// VersionCacheObservation is the version from which a node can record what
	// the cache did for a job.
	//
	// CHECKED WHERE THE MESSAGE IS SENT, like VersionNodeWithdrawal and for the
	// same reason: below it the route does not exist and an older control plane
	// answers a bare 404. What is lost on an older pairing is one diagnostic
	// column, never a decision, so nothing is refused for it.
	VersionCacheObservation = 20

	// VersionTargetedRunnerGroup is the version from which a node names the tier
	// on a trusted runner-group revalidation, so a control plane serving several
	// GitHub targets validates with that tier's credential.
	//
	// CHECKED WHERE THE REQUEST IS READ: a plane serving one target accepts an
	// untargeted request from an older node, and one serving several refuses it
	// naming this version, because a wrong guess would validate one owner's
	// policy with another owner's App.
	VersionTargetedRunnerGroup = 21

	// VersionNodeDraining is the version from which a launch a draining node
	// refuses says so in CommandResult.Draining, and the plane takes the host out
	// of placement until it registers again.
	//
	// CHECKED WHERE IT IS EMITTED, because the plane decodes a result strictly
	// and an older one would refuse the field. What an older pairing loses is the
	// refusal being remembered: the plane goes on dispatching launches the node
	// refuses, which is how it behaved before, and nothing is lost but the churn.
	VersionNodeDraining = 22

	// VersionCacheAuthority is the version from which a node understands a
	// tier's cache block and the cache authority a completion carries (#226).
	//
	// REFUSED WHERE THE LAUNCH IS SENT only for a tier an older node would
	// exceed (config.Tier.NeedsCacheAwareNode): such a node ignores the block and
	// applies the rule every tier had before it, which for every default does the
	// same or less, and for a trusted pool told to publish nothing, or a cache
	// turned off or held smaller, does more.
	VersionCacheAuthority = 23

	// VersionJobUsage is the version from which a launch names GitHub's job id
	// and a node can report what a job used on the host
	// (POST /v1/nodes/{node}/leases/{lease}/usage).
	//
	// BOTH ARE DIAGNOSTICS, reported rather than refused: they decide nothing
	// about capacity, fencing, identity, custody or destruction. The job id
	// needs no check where it is sent, because it travels to the node's lenient
	// decoder and an older node ignores it. The usage report is CHECKED WHERE IT
	// IS SENT, like VersionCacheObservation and for the same reason: an older
	// plane answers the route with a bare 404, and what the pairing loses is the
	// measurement, never a job.
	VersionJobUsage = 24

	// VersionProcessUsage is the version from which a usage report may name the
	// oom group unmeasured and give energy the process source: what a job measured
	// by its process's own accounting reports (a tart VM on macOS, whose kernel
	// keeps no OOM count but estimates each process's energy).
	//
	// CHECKED WHERE IT IS SENT, because an older plane validates a report
	// strictly and would refuse both. Below it the node says less rather than
	// nothing: energy from the process is reported unmeasured, and memory with no
	// OOM count is reported unmeasured whole, since an older plane reads a
	// measured memory group as a measured count.
	VersionProcessUsage = 25

	// VersionJobCounters is the version from which a usage report may carry what
	// the CPU's hardware counters saw the job's vCPU threads do
	// (JobUsage.Counters).
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT,
	// because an older plane decodes the report strictly and would refuse the
	// whole of it for one unknown field: below it the node strips the counters
	// and reports the rest. CHECKED WHERE IT IS READ too, so a report from a
	// pairing that negotiated below it is kept without them rather than
	// recorded as something that wire does not carry.
	VersionJobCounters = 26

	// VersionJobDestinations is the version from which a usage report may carry
	// the job's traffic by destination, from the host's connection tracker, and
	// the tap's totals beside it (JobUsage.Destinations).
	//
	// A DIAGNOSTIC, reported rather than refused, checked at both ends as
	// VersionJobCounters is: below it the node strips the destinations and
	// reports the rest, which an older plane's strict decoder would otherwise
	// refuse whole, and the plane drops them from a pairing that negotiated
	// below it. A report without them reads as destinations not totalled, never
	// as a job that sent nothing.
	VersionJobDestinations = 27

	// VersionSeriesClock is the version from which a usage report's series may
	// be the clocked codec (lease.UsageSeriesCodecClocked): the wall time of its
	// first sample on the host's clock and the sampler's marks for intervals it
	// did not see, which is what lets `billet jobs show` place a step's window
	// on the series.
	//
	// CHECKED WHERE IT IS SENT, because an older plane validates the codec
	// strictly and would refuse the whole report over it. Below it the node
	// re-encodes the series without the clock, which says less and never
	// something else: that plane stores what it always stored.
	VersionSeriesClock = 28

	// VersionGuestReport is the version from which a node can carry what the
	// agent inside a job's guest told it, once, before the compute is destroyed
	// (POST /v1/nodes/{node}/leases/{lease}/guest, a lease.GuestReport).
	//
	// THE GUEST'S OWN, UNVERIFIED VIEW, and a diagnostic: it decides nothing
	// about capacity, fencing, identity, custody or destruction, so an older
	// peer is reported to rather than refused. CHECKED WHERE IT IS SENT, like
	// VersionJobUsage: an older plane answers the route with a bare 404, so a
	// node negotiated below it sends nothing and the report is lost, never a
	// job. CHECKED WHERE IT IS READ too, so a pairing that negotiated below it
	// and sends anyway is refused rather than recorded as something its wire
	// does not carry.
	VersionGuestReport = 29

	// VersionSeriesGaps is the version from which a usage report's series may
	// be the codec that says why each unseen interval was not seen
	// (lease.UsageSeriesCodecGaps), which is what lets `billet jobs show` say
	// why a window is short rather than only that it is.
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT,
	// because an older plane validates the codec strictly and would refuse the
	// whole report over it: below it the node re-encodes the series with marks
	// and no causes, which says less and never something else. CHECKED WHERE IT
	// IS READ too, so a pairing that negotiated below it and sends one anyway
	// has the report kept without its series rather than recorded as something
	// its wire does not carry.
	VersionSeriesGaps = 30

	// VersionNpmCache is the version from which a tier's cache configuration
	// may say the node serves the npm registry to its guests (config.CacheSpec's
	// npm, ADR-020).
	//
	// NEITHER REFUSED NOR REPORTED: an older node decodes the plane's commands
	// leniently and ignores the field, which leaves the tier's npm traffic going
	// to the registry, doing less and never something else. Nothing travels the
	// other way, so there is nothing to gate where it is read.
	VersionNpmCache = 31

	// VersionNpmObservation is the version from which a cache observation may
	// carry what the npm registry cache did for a job (CacheObservationRequest's
	// npm_cache), which `billet jobs show` names beside the build caches.
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT,
	// because an older plane decodes the request strictly and would refuse the
	// whole observation over the field: below it the node sends the rest. CHECKED
	// WHERE IT IS READ too, so a pairing that negotiated below it and sends one
	// anyway has the observation kept without it.
	VersionNpmObservation = 32

	// VersionImageAcceptance is the version from which a registration's answer
	// carries the licensed image components the control plane's images.accept
	// names (RegisterResponse's images_accept, #584), which the node records so a
	// license accepted once in the control plane's config completes every node's
	// generations.
	//
	// NEITHER REFUSED NOR REPORTED: an older node decodes the answer leniently and
	// ignores the field, completing generations with its own images.accept as it
	// always did. CHECKED WHERE IT IS SENT, so an answer below it stays the bytes it
	// was, and WHERE IT IS READ, because an absent field is "accepts none" only from
	// a plane that would have sent one: below it the node records that its control
	// plane does not say.
	//
	// THE NAMES ARE WIRE VOCABULARY. A node refuses to complete or promote a
	// generation while its control plane accepts a component its build does not
	// install, so a new config.ImageComponent is accepted in a control plane's
	// config only once every node runs a build that installs it; until then the
	// image commands of an older node refuse, naming the component.
	VersionImageAcceptance = 33

	// VersionMeterEnergy is the version from which a usage report's energy may
	// come from the power meter the host is plugged into (lease.EnergyMeter,
	// node.monitoring.meter): the whole host at the wall, split by CPU time
	// above its idle draw and by reserved vCPUs below it.
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT,
	// because an older plane validates the source strictly and would refuse the
	// whole report over it: below it the node names energy unmeasured and sends
	// the rest. CHECKED WHERE IT IS READ too, so a pairing that negotiated below
	// it and sends one anyway has the report kept with its energy unmeasured.
	VersionMeterEnergy = 34

	// VersionUnansweredFlows is the version from which a usage report's
	// destinations say how many of each one's connections got nothing back
	// (lease.JobDestination.Unanswered, under JobDestinations.UnansweredCounted):
	// a SYN nothing answered, or a datagram, a DNS query among them, with no
	// reply, which is where a stalled job's own log cannot say it stalled.
	//
	// A DIAGNOSTIC, reported rather than refused, for VersionMeterEnergy's reason
	// and CHECKED at both of its places: an older plane's strict decoder would
	// refuse the whole report over the two fields, so below it the node sends the
	// destinations without them; and a pairing that negotiated below it and
	// sends them anyway has the report kept with the counts dropped, which reads
	// as not counted rather than as nothing unanswered.
	VersionUnansweredFlows = 35

	// VersionReplyTimes is the version from which a usage report's destinations
	// say how long their connections waited for a first reply
	// (lease.JobDestination.TimedReplies, SlowReplies and SlowestReplyMillis,
	// under JobDestinations.RepliesTimed): a resolver that answered late, or an
	// uplink shaped until a SYN-ACK came after the guest's first retransmit,
	// which is a stall where nothing went unanswered.
	//
	// A DIAGNOSTIC, reported rather than refused, for VersionUnansweredFlows'
	// reason and CHECKED at both of its places: below it the node sends the
	// destinations without the four fields, and a pairing that negotiated below
	// it and sends them anyway has the report kept with the times dropped, which
	// reads as not timed rather than as nothing slow.
	VersionReplyTimes = 36

	// VersionArchitectures is the version from which a registration names the
	// architectures its provider launches (RegisterRequest's architectures), an
	// EC2 node's shapes may each carry one (config.RemoteShape's arch), and a
	// launch carries the tier's (TierSpec's arch), so the control plane places a
	// tier that names an architecture only on a node that can launch it and the
	// node never launches it on another (ADR-022).
	//
	// REFUSED BY AN OLDER PLANE, and that is what makes this upgrade server first:
	// its strict decoder refuses a registration carrying either field, so a node
	// upgraded before its control plane is refused at registration with the range
	// named. CHECKED WHERE IT IS READ: a pairing that negotiated below it records
	// the node as reporting no architecture, which places it only for tiers that
	// name none, as every node was placed before. AND CHECKED WHERE A LAUNCH IS
	// SENT, as the cache block is: an older node ignores TierSpec's arch, so a tier
	// naming one is refused to a node below this at dispatch and again at delivery.
	VersionArchitectures = 37

	// VersionJobTests is the version from which a guest report may carry the job's
	// test suites and cases (lease.GuestReport's tests, #536), which the ledger keeps
	// past the report's own retention and `billet tests stats` ranks.
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT, because
	// an older plane decodes the request strictly and would refuse the whole report
	// over the field: below it the node sends the rest. CHECKED WHERE IT IS READ too,
	// so a pairing that negotiated below it and sends them anyway has the report kept
	// without them.
	VersionJobTests = 38

	// VersionWindowsGuests is the version from which a node reads a lease's guest OS
	// to choose its boot script, so a Windows lease reaches only a node that will
	// boot it (ADR-026). The lease has carried the guest OS since long before this,
	// and no wire struct changes: the step is in what a node does with it.
	//
	// REFUSED WHERE IT IS SENT. A node below it sends a Linux boot script to a Windows
	// AMI, which boots, looks healthy, registers nothing and holds its lease, so
	// placement passes over one (alloc.WindowsGuestsWireVersion, which a test holds
	// equal) and a Windows lease is refused to one at dispatch and again at delivery,
	// as an architecture is. The job waits for a node that can run it, and `billet
	// status` says so. A Linux lease is as it always was.
	VersionWindowsGuests = 39

	// VersionEgress is the version from which a launch can carry a tier's allowlist
	// (TierSpec's egress) and a node can report what the host saw of a job's network
	// (POST /v1/nodes/{node}/leases/{lease}/egress, a lease.JobEgress) (ADR-028).
	//
	// THE TWO DIRECTIONS GO DIFFERENT WAYS, because they mean different things.
	// REFUSED WHERE A LAUNCH IS SENT: an older node ignores TierSpec's egress and
	// would run the job open, so a listed tier is refused to a node below this at
	// dispatch and again at delivery, as a cache block and an architecture are.
	// REPORTED, AND CHECKED WHERE IT IS EMITTED, for the report: it is an
	// observation nothing decides from, and an older plane answers the route with a
	// bare 404, so a node negotiated below this drops it as success and says so
	// once. A pairing that negotiated below this and sends one anyway is refused.
	// MinVersion does not move.
	VersionEgress = 40

	// VersionTartVerified is the version from which a node reads a Tart tier's
	// `<image>@verified` and a registration's answer carries the node's macOS limit
	// (RegisterResponse's macos_vm_limit), which a verification beside the node counts
	// its probe against (ADR-021).
	//
	// IGNORED BY AN OLDER NODE, which decodes an answer leniently, and a node below it
	// records that its control plane does not say. CHECKED WHERE A LAUNCH IS SENT: an
	// older node hands `@verified` to `tart fqn` as a name, so placement passes over a
	// Tart host below this for a tier naming it (alloc.TartVerifiedWireVersion, which a
	// test holds equal), and such a tier is refused to one at dispatch and again at
	// delivery.
	VersionTartVerified = 41

	// VersionEC2GuestCaches is the version from which an EC2 node carries the caches
	// it serves to a guest into that guest's boot script (ADR-024).
	//
	// REPORTED BY DOING LESS, WHERE THE LAUNCH IS SENT: an older EC2 node refuses a
	// launch that names a guest cache, which would fail every job on a tier that
	// merely has them by default. So the plane sends it the tier's cache block with
	// them off, and its job runs as it did before them. Delivery holds a launch that
	// names them to a node at this version or above.
	VersionEC2GuestCaches = 42

	// VersionJobLogs is the version from which a node can send a job's step logs to be
	// indexed (POST /v1/nodes/{node}/logs, LogChunkRequest), a registration's answer names
	// the index (RegisterResponse's log_index_id), and the plane can ask a node for lines
	// it holds (CommandReadLog).
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT: below it a node
	// ships nothing, and the plane sends no CommandReadLog, which an older node answers as
	// an unknown command after a wait, and no log_index_id. CHECKED WHERE IT IS READ: a
	// chunk from a pairing below it is refused, and an id below it is no index. Its text
	// stays on the node either way, so what an older pairing loses is finding it.
	VersionJobLogs = 43

	// VersionPoolJoin is the version from which an enrollment may carry what a pool
	// host's platform signed about it (EnrollRequest's identity_document and
	// identity_signature), which its order's source checks before it vouches (ADR-030).
	//
	// ENROLLMENT NEGOTIATES NO VERSION, so the gate is who sends them: only a pool
	// host, `billet join --pool-order`, which a pool's own boot runs, so its control
	// plane runs a pool and is at this version. An older plane's strict decoder refuses
	// a request carrying them; an ordinary node never sends them.
	VersionPoolJoin = 44

	// VersionJobAttach is the version from which the plane can ask a node for a stream to a
	// lease's guest (CommandAttach), which the node dials back on
	// POST /v1/nodes/{node}/streams/{stream}, so a terminal reaches a VM with no port open on
	// the node, and a launch's tier can say it may be attached to (TierSpec's attach).
	//
	// A FEATURE AN OLDER PEER CANNOT OFFER, reported rather than refused. CHECKED WHERE IT IS
	// SENT: the pending command's minWire, so an older node is not asked and an attach says
	// so. NEITHER REFUSED NOR REPORTED for the tier's word: an older node decodes it leniently
	// and starts a guest with no terminal, which an attach then says, and which costs the job
	// nothing.
	VersionJobAttach = 45

	// VersionCacheBreaker is the version from which a cache observation may say
	// `bypassed`, what a job got when its node's breaker had stopped asking the site's
	// store (#531), and from which a node may report what the breaker is doing
	// (POST /v1/nodes/{node}/cache-store), which `billet status` says back.
	//
	// DIAGNOSTICS, reported rather than refused. CHECKED WHERE THEY ARE SENT, because
	// an older plane validates an observation's words and would refuse the whole of
	// one over this, and has no such route: below it the node says `unavailable`,
	// which is true as far as it goes, and sends no report. CHECKED WHERE THE WORD IS
	// READ too, so a pairing below it that sends one anyway is kept as `unavailable`.
	VersionCacheBreaker = 46

	// VersionCustodyClaim is the version from which a superseded process may claim
	// the leases it holds in custody on the controller that serves now
	// (ClaimCustodyRequest), because a controller's ownership record does not
	// survive it: a promoted or restarted controller would otherwise refuse the
	// process its own leases, and the process, which must not register, has no
	// other way to say what it holds.
	//
	// REPORTED, NOT REFUSED. An older plane answers the route with a bare 404, and
	// what the pairing loses is the failover of a superseded process's custody,
	// which then waits as it always did. A node asks whatever it negotiated, since
	// that was with another controller and the answer settles it with this one. An
	// older node never asks, and the plane needs no gate.
	VersionCustodyClaim = 47

	// VersionSiteStore is the version from which a registration says which store the
	// node's caches use (RegisterRequest.SiteStore), and from which a Firecracker node
	// may serve an ebs-s3 site: on AWS metal, its caches on volumes it attaches to its
	// own instance (ADR-030).
	//
	// REFUSED, NOT REPORTED, because the pairing it proves is otherwise a node at an
	// ebs-s3 site keeping its caches on its own Ceph, which splits one site across two
	// cache authorities, and one of them on an elastic host. CHECKED BY THE PLANE AFTER
	// NEGOTIATION, as a registration field is; only a Firecracker node that uses ebs-s3
	// sends it, so no node that registers today sends anything new, and an older plane's
	// strict decoder refuses only the new pairing, which needs this plane first.
	VersionSiteStore = 48

	// VersionDestinationOpenings is the version from which a usage report's
	// destinations are split by when each connection opened
	// (lease.JobDestinations.Openings and OpeningSeconds), so a report can say
	// which step of a job talked to which destination.
	//
	// A DIAGNOSTIC, reported rather than refused, for VersionReplyTimes' reason
	// and CHECKED at both of its places: below it the node sends the
	// destinations without the split, and a pairing that negotiated below it and
	// sends one anyway has the report kept with the split dropped, which reads
	// as not split by time rather than as no traffic in any step.
	VersionDestinationOpenings = 49

	// VersionDestroysBeside is the version from which a node may run destroys
	// beside its command loop, and names the destroys it still holds on every poll
	// (HeaderDestroysRunning), so the plane hands over the next command instead of
	// giving one of those back as lost.
	//
	// GATED BY THE NODE, because the plane's half is safe at any version: below it
	// a node runs a destroy in line and polls only after reporting it, so a poll
	// with one unanswered means it was lost, and the plane gives it again. A node
	// that ran destroys beside the loop against a plane older than this would be
	// handed the same destroy on every poll and never the launch behind it, so it
	// keeps them in line there. The header itself is additive: an older plane
	// ignores it, and an older node sends none, which reads as holding nothing.
	VersionDestroysBeside = 50

	// VersionPrivatePool is the version from which the plane proves, before it
	// mints every registration for an untrusted tier that names docker, that
	// GitHub keeps public repositories out of the tier's pool (ADR-034).
	//
	// GATED BY THE NODE, because the node is where a container would start: a
	// docker node that accepts untrusted work refuses such a launch below this
	// version, since an older plane mints the registration without asking and a
	// public repository's pull request would run on a shared kernel. Nothing is
	// added to any body; the plane's half is the refusal it makes on its own.
	VersionPrivatePool = 51

	// VersionWorkspaces is the version from which a registration may say what the
	// node can do with workspaces (RegisterRequest.Workspaces), the plane may send
	// the workspace and golden commands (IsWorkspaceCommand), and a node may ask
	// which workspace computes the ledger charges to it
	// (GET /v1/nodes/{node}/workspace-computes) (ADR-017, #509).
	//
	// REFUSED BY AN OLDER PLANE for the registration field, whose strict decoder
	// refuses it, so the upgrade is server first; and CHECKED BY THE PLANE AFTER
	// NEGOTIATION, which drops the capability a pairing below this sends, so a node
	// is placed a workspace only at this version (alloc.WorkspacesWireVersion, which
	// a test holds equal). EVERY COMMAND IS GATED WHERE IT IS SENT (the pending
	// command's minWire): an older node would refuse an unknown kind after a wait,
	// and a node that took one and ran an older binary's sweep afterwards would
	// destroy the workspace as an orphan, so none is ever sent one. MinVersion does
	// not move: nothing a pairing below this does changes.
	VersionWorkspaces = 52

	// VersionDockerVerified is the version from which a Docker node reads a tier's
	// `<name>@verified` as the container its own `billet images pull` made from
	// billet's published guest image of that name and proved (ADR-037).
	//
	// NOTHING NEW ON THE WIRE: the tier's image travels as it always did. CHECKED
	// WHERE A LAUNCH IS SENT, because an older node hands `<name>@verified` to
	// `docker run` as a reference, which docker refuses as invalid, so every launch
	// fails: placement passes over a Docker host below this for a tier naming it
	// (alloc.DockerVerifiedWireVersion, which a test holds equal), and such a tier is
	// refused to one at dispatch and again at delivery. MinVersion does not move.
	VersionDockerVerified = 53
	// VersionSSHAttach is the version from which a launch's tier may name where its
	// job's triggering user reaches the VM over SSH (TierSpec.SSH), which the job's log
	// prints (#744, ADR-038).
	//
	// REPORTED, NOT REFUSED, and CHECKED WHERE IT IS SENT: the plane sends it only to a
	// node at this version, and an older node, which would ignore it anyway, starts a guest
	// whose log names the operator's way in and not the user's. The gateway works the same
	// either way; only the line in the log is missing. MinVersion does not move.
	VersionSSHAttach = 54

	// VersionCacheRunHint is the version from which a node may name, on its
	// cache-authority request, the run its job's own Actions token names
	// (CacheAuthorityRunParam), and the plane may answer a lease not yet bound with
	// an authority for reads only (CacheAuthority.Provisional), proved from GitHub's
	// record of that run (#948).
	//
	// REPORTED, NOT REFUSED, IN BOTH DIRECTIONS. A node gates the parameter where it
	// sends it, so an older plane is never named a run; one that were would ignore a
	// query parameter it does not read and answer as it always did. A plane answers
	// provisionally only a request that named a run, which a node below this never
	// sends, so an older node is never given an answer it would keep for writes.
	// MinVersion does not move.
	VersionCacheRunHint = 55

	// VersionMemoryGuard is the version from which a registration may carry the
	// node's memory guard (RegisterRequest.MemoryGuard) and a node reports its host's
	// memory (POST /v1/nodes/{node}/memory) every alloc.MemoryReportEvery (#754).
	//
	// REFUSED BY AN OLDER PLANE for the registration field, whose strict decoder
	// refuses it, so the upgrade is server first; and CHECKED BY THE PLANE AFTER
	// NEGOTIATION, which drops a guard a pairing below this sends, so a host is
	// held to its readings only where the plane can receive them. A node reports
	// only from this version: an older plane has no such route. An unguarded node
	// sends neither. MinVersion does not move.
	VersionMemoryGuard = 56

	// VersionRelayChannel is the version from which a node dials a relay channel
	// (POST /v1/nodes/{node}/channels/{class}, upgraded to ChannelProtocol) after it
	// registers, on which the plane opens a stream to a guest with no command for each
	// one (StreamOpen, internal/relay/mux): a job's terminal, a workspace's terminal or
	// a workspace's preview port (#511, ADR-040).
	//
	// A FEATURE AN OLDER PEER CANNOT OFFER, reported rather than refused. GATED BY THE
	// NODE, which dials only at this version, because an older plane answers the route
	// with a bare 404; and BY THE PLANE where a stream is wanted: a node below it has no
	// channel, so a job's terminal goes on through CommandAttach and a workspace's
	// terminal and previews answer that they are not offered. Nothing is added to any
	// body the older peers exchange. MinVersion does not move.
	VersionRelayChannel = 57

	// VersionWorkspaceNetwork is the version from which a workspace's launch, fork and
	// resume carry its network (WorkspaceCommand.Network, ADR-017, #976): the egress
	// list and preview ports recorded on the workspace, which its node enforces.
	//
	// REFUSED, NEVER REPORTED: an older node would ignore the field and hand its
	// backend a workspace with no list, which runs open or not at all, so the plane
	// sends a command carrying one only to a process at this version (the pending
	// command's minWire), and places a workspace only on a host registered at it
	// (alloc.WorkspaceNetworkWireVersion, which a test holds equal). A golden build
	// carries none and is unchanged. MinVersion does not move. It is also the first a
	// node lets go of a workspace's checkout at its teardown (#976), so a workspace
	// compute's destroy goes only to a process at it (WorkspaceDispatch.MinWire): an
	// older one would stop the VMM and leave the checkout mapped.
	VersionWorkspaceNetwork = 58

	// VersionRestoreBarrier is the version from which a node proves a restored fork
	// unique before it releases it (ADR-017, #938): the guest's barrier answers its
	// proof on the hold, the node records it beside the fork's resources, and only then
	// writes "release". A node below it releases a fork still holding its golden's
	// machine id, keys and random state.
	//
	// REFUSED, NEVER REPORTED: a workspace's stream goes only to a process at this
	// version, and its launch, fork and resume, each a restore of a golden, only to one
	// at VersionHeldNetwork, above it. Nothing on the wire changes shape; what changes is
	// what a node does with a restore. A golden build, which boots, is unchanged.
	// MinVersion does not move.
	VersionRestoreBarrier = 59

	// VersionWorkspaceSuspends is the version from which a registration says whether its
	// node suspends a workspace (WorkspaceCapability.Suspends, #1070): a provider that
	// suspends, resumes, takes views and forks, and answers whether a resumed fork was
	// released (provider.WorkspaceSuspender).
	//
	// REFUSED BY ITS ABSENCE, NEVER GUESSED: a capability from a pairing below it says
	// nothing of suspending, so the plane drops the field and the node is taken to
	// suspend nothing, and a fork is placed on no such host (alloc); a suspend or a resume
	// needs VersionSealedSuspends besides (#514). An older plane refuses a registration
	// naming the field (strict decoding), so a fleet upgrades its server first. MinVersion
	// does not move.
	VersionWorkspaceSuspends = 60

	// VersionHeldNetwork is the version from which a node holds a workspace's fork inside
	// its namespace until the fork is proved unique and released (#1070): the
	// namespace's rules let nothing out, its resolver included, until the release is
	// recorded, and a recovery puts them back as the record says. A node below it, at
	// the restore barrier's wire, lets the golden's resumed services out for the
	// seconds the barrier takes.
	//
	// REFUSED, NEVER REPORTED: a workspace's launch, fork and resume go only to a
	// process at this version (the pending command's minWire), and a workspace is
	// placed only on a host registered at it (alloc.WorkspaceWireVersion, which a test
	// holds equal). Nothing on the wire changes shape. MinVersion does not move.
	VersionHeldNetwork = 61

	// VersionWorkspaceStore is the version from which a workspace's start and discard
	// name the store its checkout is in (WorkspaceCommand.Store, #1085), and a node on
	// another refuses them rather than claim the checkout in one store or answer it gone
	// from another; and from which a Firecracker node records the chroot base it runs
	// under and refuses to start under another while that one holds a microVM, so its
	// answer that a workspace's VMM is gone is a proof.
	//
	// REFUSED, NEVER REPORTED: the plane sends a workspace's launch, fork, resume,
	// destroy and discard only to a process at this version, and a workspace is placed
	// only on a host registered at it (alloc.WorkspaceWireVersion, which a test holds
	// equal). MinVersion does not move.
	VersionWorkspaceStore = 62

	// VersionPreviewURLs is the version from which a workspace's network names each
	// preview port's URL as a browser opens it (WorkspaceNetwork.Previews, #511), which
	// the node puts in the guest's metadata so its application can name its own origin.
	//
	// REPORTED, NEVER REFUSED: a node below it decodes its command leniently and ignores
	// the field, and its guest is told no URLs, which an application learns from its own
	// requests instead. Nothing else on the wire changes shape. MinVersion does not move.
	VersionPreviewURLs = 63

	// VersionStartOnStore is the version from which a workspace's start refused because
	// its node is on another store, or cannot say which, answers that it cannot tell, or
	// that its VMM is gone with the checkout kept when no instance is there, and never
	// that nothing started (#1085): a node at VersionWorkspaceStore answered nothing
	// started, and a create asked again after an earlier attempt had attached the
	// checkout was failed and its checkout discarded.
	//
	// REFUSED, NEVER REPORTED: a workspace's launch, fork and resume go only to a process
	// at this version, and a node below it is refused on a host holding a workspace's VMM
	// (alloc.WorkspaceRecoveryWireVersion, which a test holds equal). Nothing on the wire
	// changes shape. MinVersion does not move.
	VersionStartOnStore = 64

	// VersionRepositoryToken is the version from which a workspace's launch, fork and
	// resume may carry its repository token as a delivery (WorkspaceDelivery of kind
	// DeliveryRepositoryToken, #1001), which the node hands to the guest's root receiver
	// (#1191; its metadata before) only once the fork is recorded proved unique and
	// released, and from which the plane
	// sends CommandWorkspaceDeliver, the renewal of that token in a running workspace.
	//
	// REFUSED, NEVER REPORTED: an older node refuses every delivery when it takes the
	// command, so a workspace started there would never be given a token, and could never
	// be given one later. So every launch, fork, resume and deliver of a workspace goes
	// only to a process at this version (the pending command's minWire), token or not,
	// and a workspace is placed only on a host registered at it (alloc.WorkspaceWireVersion,
	// which a test holds equal), while a node at VersionStartOnStore still registers on a
	// host holding one (alloc.WorkspaceRecoveryWireVersion). MinVersion does not move.
	VersionRepositoryToken = 65

	// VersionBrowserSessions is the version from which a node runs an application's
	// browser session (#1022): a fork of a browser golden in a network namespace of its
	// own, whose guest engine (#1021, ADR-042) the node starts over vsock
	// (CommandBrowserLaunch, WorkspaceCommand.Browser), and whose CDP and live view the
	// plane opens as relay streams (StreamBrowserCDP on the interactive channel,
	// StreamBrowserView and StreamBrowserInput on the bulk channel, which a node dials
	// from this version). A registration may say it runs them
	// (WorkspaceCapability.Browsers).
	//
	// REFUSED, NEVER REPORTED: an older node would decode a browser launch leniently,
	// ignore its Browser and start nothing it could answer for, and would refuse the
	// browser kinds by StreamUnknownKind; so the plane sends a browser launch, and opens a
	// browser stream, only to a process at this version, and an older plane refuses a
	// registration naming Browsers (strict decoding), so a fleet upgrades its server
	// first. MinVersion does not move.
	VersionBrowserSessions = 66

	// VersionWorkspaceSecrets is the version from which a workspace's launch, fork,
	// resume and deliver may carry its secrets as a delivery (WorkspaceDelivery of kind
	// DeliveryWorkspaceSecrets, #1008, ADR-043), which the node pushes over the guest's
	// vsock to its receiver only once the fork is recorded proved unique and released,
	// and from which a deliver may carry secrets and no token (a refused owner's empty
	// set).
	//
	// REFUSED, NEVER REPORTED, and only for a command that carries a set: an older node
	// refuses the kind when it takes the command, so a command carrying one goes only to a
	// process at this version, while one without goes where the token goes (the
	// receiver's wire, VersionTokenReceiver, since #1191). A removal, which carries no
	// token, still goes to a process at this version. A workspace is placed only on a host
	// at the receiver's wire (alloc.WorkspaceWireVersion), above this one, so it can always
	// be given its secrets. MinVersion does not move.
	VersionWorkspaceSecrets = 67

	// VersionBrowserContexts is the version from which a node carries an application's
	// browser context (#1023): it saves a persisting session's profile into a spool of its
	// own (CommandBrowserSave, WorkspaceResult.Saved), serves and receives a pack over a
	// profile stream (StreamBrowserProfile, on the bulk channel), and restores a pushed
	// pack when a start names it (BrowserStart.Profile, WorkspaceResult.ProfileAbsent).
	//
	// REFUSED, NEVER REPORTED: an older node would decode a start naming a profile
	// leniently, ignore it and start a fresh browser the session would take for its
	// context, and would refuse the save and the stream by kind; so the plane sends a save
	// or a start naming a profile, and opens a profile stream, only to a process at this
	// version, and a session of a context is placed only on a host registered at it
	// (alloc.ContextWireVersion, held equal). MinVersion does not move.
	VersionBrowserContexts = 68

	// VersionWorkspaceCheckout is the version from which a node asks a workspace's guest
	// what its checkout holds that is nowhere else (#1039): the plane opens a
	// StreamWorkspaceCheckout to read it for a removal its owner asked without discard, and
	// sends CommandWorkspaceDestroySaved to carry that removal out, which stops the VMM only
	// once the guest, every write to its checkout held, reports it saved, and answers
	// WorkspaceResult.CheckoutUnsaved or CheckoutUnread otherwise.
	//
	// REFUSED, NEVER REPORTED: the plane opens the stream only on a channel negotiated at
	// this version (nodeplane's minStreamWire), so a read from an older node is refused
	// before it is asked and the API answers could-not-tell; and it sends the command only
	// with MinWire at this version, so a removal whose node is below it is refused rather
	// than carried out unread (workspacectl). An older node that was sent either anyway
	// would refuse it as a kind it does not know. The command is a kind of its own, not a
	// field of CommandWorkspaceDestroy, so no older node could read it as a plain destroy.
	// MinVersion does not move.
	VersionWorkspaceCheckout = 69

	// VersionHomes is the version from which a registration names the credential homes
	// its node serves (WorkspaceCapability.Homes, #513, #1176), and a workspace's launch,
	// fork and resume may carry its owner's home as a delivery (WorkspaceDelivery of kind
	// DeliveryHome), and a deliver an EFS home's renewed credential.
	//
	// REFUSED, NEVER REPORTED. An older plane's strict decoder refuses a registration
	// naming Homes, so a fleet upgrades its server first, and the plane reads Homes only
	// at this version, so a pairing below it serves no home. A node is placed a workspace
	// only when its registration lists the deployment's backend
	// (server.workspaces.homes), so a home goes only to a node that said it attaches one,
	// and an older node, which lists none, is never sent the kind. MinVersion does not
	// move.
	VersionHomes = 70

	// VersionWorkspaceClone is the version from which a workspace's launch may ask its
	// guest to clone the workspace's repository into its checkout (WorkspaceCommand.Clone,
	// #1150), at the ref its owner asked for, and from which a node answers what became
	// of that clone (CommandWorkspaceClone, WorkspaceResult.Clone), as its guest says.
	//
	// REPORTED, NEVER REFUSED: an older node would decode a launch leniently and ignore
	// its Clone, so the plane sends a launch carrying one, and asks the clone's outcome,
	// only of a process at this version; a create whose host is older is started without
	// one, and its workspace says its host predates the clone. MinVersion does not move,
	// and a workspace is placed as before.
	VersionWorkspaceClone = 71

	// VersionWorkspaceForks is the version from which a registration says, apart from
	// whether it suspends a workspace, whether its backend takes a view of a workspace's
	// checkout and forks one (WorkspaceCapability.Forks, provider.WorkspaceForker, #1150),
	// so a backend that forks and does not yet suspend is placed views and forks.
	//
	// REFUSED BY AN OLDER PLANE AT REGISTRATION: its strict decoder refuses a registration
	// naming Forks, so a fleet upgrades its server first; a node that suspends never names it.
	// The plane reads Forks only at this version; below it, a node that says it suspends is
	// taken to fork, as
	// VersionWorkspaceSuspends always meant. The view, release and fork commands keep
	// VersionWorkspaceSuspends as their floor. MinVersion does not move.
	VersionWorkspaceForks = 72

	// VersionHomesProbe is the version from which the plane asks a node that attaches EFS
	// homes to prove its tunnel reaches every mount target (CommandHomesProbe, #1184):
	// the command carries billet's own check access point's mount-only credential
	// (WorkspaceCommand.HomeProbe), and the answer each target's outcome from a closed set
	// (WorkspaceResult.Probes).
	//
	// REFUSED, NEVER SENT BELOW IT: an older node does not know the kind, and the plane
	// asks only a node at this version, so an older one's tunnel is could-not-tell. Only
	// this command answers Probes, which an older plane, never sending it, never decodes.
	// MinVersion does not move.
	VersionHomesProbe = 73

	// VersionUpgradeClaim is the version from which a node reports its host's
	// upgrade claim (POST /v1/nodes/{node}/upgrade-claim, UpgradeClaimRequest) once it
	// has registered and every UpgradeClaimEvery after, so a rollout shows a host a
	// cordoned transaction left claimed, with the command that clears it, and refuses
	// a retry the host would refuse (#1256).
	//
	// REPORTED, NOT REFUSED, IN BOTH DIRECTIONS: a node sends it only at this version,
	// since an older plane has no such route, and a plane that has heard nothing from a
	// node reads its claim as unknown, which refuses nothing. MinVersion does not move.
	VersionUpgradeClaim = 74

	// VersionPlaneHomes is the version from which a cephfs home is provisioned by the
	// control plane (#1157, #1214): a start's home delivery carries the subvolume and the
	// key the plane authorized for that one compute (HomeDelivery.Ceph), and a node that
	// lists cephfs holds no provisioning identity and hands the key to its guest. The
	// plane, which alone holds the identity, revokes each compute's key once the compute
	// is proved gone, whatever its node did or could not do.
	//
	// REFUSED, NEVER REPORTED. A node below it provisions homes itself and would ignore a
	// delivered key, so the plane reads a registration's cephfs only at this version
	// (negotiatedWorkspaces) and sends a cephfs home only to a process at it; a cephfs
	// home that carries no key is refused by a node at it, so an older plane's start waits.
	// A destroy still names its home without a key. MinVersion does not move.
	VersionPlaneHomes = 75

	// VersionForkRefusals is the version from which a workspace's command names its
	// owner's GitHub id (WorkspaceCommand.OwnerID), which a host records with the VMM it
	// starts and stamps on every view it takes of its checkout, so a fork is given only a
	// view of its own owner's; and from which a view or a fork the host refuses for a
	// reason that will not pass is answered with it (WorkspaceResult.ForkRefused, a closed
	// set), so the control plane ends the fork rather than ask again for good (#1150).
	//
	// REPORTED, NEVER REFUSED: an older node ignores the id, and starts what it starts with
	// none recorded, whose views the host then refuses (source_predates); an older plane's
	// strict decoder would refuse the refusal, so the node answers it as an error below
	// this version, which the plane asks again. MinVersion does not move.
	VersionForkRefusals = 76

	// VersionHomeSettle is the version from which a node, before it stops a workspace's VMM
	// that has a home, asks its guest to settle the home (end the coding agent, then write
	// the home back), syncs it before a suspend, and answers what became of it
	// (WorkspaceResult.HomeUnsettled, a closed set; AgentNotRestarted): a VMM is stopped with
	// no warning its guest sees, and what it had not written back was lost from the home
	// (#1316).
	//
	// REPORTED, NEVER REFUSED: an older node settles nothing and answers nothing of it, which
	// the control plane records as a stop too old to settle; an older plane's strict decoder
	// would refuse the answer, so the node leaves it out below this version. MinVersion does
	// not move.
	VersionHomeSettle = 77

	// VersionAgentState is the version from which a node opens a relay stream to a
	// workspace's guest's coding agent's state service (StreamWorkspaceAgent, #1324): the
	// node writes the one request it answers, and the plane reads the guest's answer, which
	// says whether the agent's session is up and what its hooks last recorded.
	//
	// REPORTED, NEVER REFUSED: the plane opens the stream only to a process at this version,
	// and shows a workspace on an older node as its agent's state unknown, never as an
	// agent that is not running. A node below it refuses the kind as unknown, which the
	// plane reads the same way. MinVersion does not move.
	VersionAgentState = 78

	// VersionTokenReceiver is the version from which a node hands a workspace's repository
	// token to its guest's root receiver and never to its metadata (#1191, ADR-043), so the
	// plane sends a command carrying a token only to a process at it: an older one would
	// merge it into the guest's metadata, which every process in the guest reads. A
	// workspace is placed only on a host registered at or above it (alloc.WorkspaceWireVersion,
	// which a test holds no lower).
	//
	// REFUSED, NEVER REPORTED: a running workspace on a node a version behind goes without
	// its renewal until that node is upgraded, and every workspace start waits for one at
	// it, rather than its token reaching the metadata. From it a deliver, a resume, or a
	// start of a fork an earlier billet marked, whose guest's golden predates the receiver,
	// is answered done with
	// WorkspaceResult.TokenUnsupported, which a node leaves out below this version, an older
	// plane's strict decoder refusing it, and answers as the error it is. MinVersion does
	// not move.
	VersionTokenReceiver = 79

	// VersionAgentPrompt is the version from which a workspace's launch may carry what its
	// agent is asked to do when its conversation begins (WorkspaceCommand.AgentPrompt and
	// AgentPermissionMode, #1321): a scheduled workspace's run, whose node writes them into
	// its guest's metadata for the agent's start.
	//
	// REFUSED, NEVER DROPPED: an older node decodes a command leniently, so it would drop the
	// prompt and start an agent waiting for a person nobody scheduled. The plane sends a
	// launch carrying one only to a process at this version, a create carrying one is
	// placed only there, and a node holds a launch carrying one it did not negotiate.
	// MinVersion does not move.
	VersionAgentPrompt = 80

	// VersionGoldenComponents is the version from which a capture's answer names the image
	// components billet installed into the generation the golden's builder booted
	// (WorkspaceResult.GoldenComponents, #1230), which the plane records with the golden's
	// evidence and adds the coding agents' hosts of to its workspaces' egress.
	//
	// REPORTED, NEVER REFUSED: a node leaves the field out below this version, an older
	// plane's strict decoder refusing it, and a plane records a golden whose node said none
	// as one that records no components, which adds no agent's hosts. MinVersion does not
	// move.
	VersionGoldenComponents = 81

	// VersionApplicationGolden is the version from which a golden's build may bring an
	// application's stack up in its guest (#518): golden_build carries the application its
	// repository declares (WorkspaceCommand.Application); golden_held asks whether the
	// build's guest is at its hold and, for an application, claims the commit and the
	// declaration it built, with every token the node recorded before it pushed one
	// (WorkspaceResult.Hold), and carries the build's token (DeliveryGoldenBuildToken) to
	// the guest's root receiver; and golden_capture of an application's build names it and
	// clears every token recorded (ClearedTokens), without which the node captures nothing.
	// A node at it runs an application's build only on a listed network, its declaration's
	// build.egress and GitHub's runner endpoints, never open.
	//
	// REFUSED, NEVER REPORTED: an older node would ignore the application and build the
	// image alone, which a golden recording one must never be, so an application build is
	// placed only on a host registered at this version
	// (alloc.ApplicationGoldenWireVersion) and sent only to a process at it; a node at it
	// builds the application or refuses it, never drops it. MinVersion does not move.
	VersionApplicationGolden = 82

	// VersionSealedSuspends is the version from which a node suspends and resumes a
	// workspace with its generation's memory and state sealed at rest under the
	// workspace's data key (#514, ADR-017), which a suspend and a resume command carry
	// (WorkspaceCommand.GenerationKey): a node below it is never sent one, so a generation
	// is never written in the clear.
	//
	// REFUSED, NEVER REPORTED: a suspend or a resume is placed only on a host registered at
	// it (alloc.SuspendsWireVersion, which a test holds equal). MinVersion does not move.
	VersionSealedSuspends = 83

	// VersionWorkspacePublic is the version from which a node refuses every workspace,
	// whatever its level, the networks its host's interfaces and link routes are on and the
	// operator's deny list (WorkspaceNetwork.Deny), and applies a full one's egress
	// (WorkspaceNetwork.Public, #1320): every public destination, as a listed policy whose
	// list is every public IPv4 range but the internal ones, IANA's special-purpose ones and
	// the host's own networks.
	//
	// EVERY WORKSPACE IS HELD TO IT: an older node would start one reaching its host's LAN
	// where the LAN's addresses are public, drop a deny list, and start a full one reaching
	// only GitHub. So a workspace is placed, forked, suspended and resumed only on a host
	// registered at it (alloc.WorkspaceWireVersion, which a test holds equal). A start that
	// carries a full level or a deny list waits on a process gone below it since, and is
	// dispatched at it; any other goes to that process as an older start does, which a
	// rollback of the node chose. A node at it refuses a public network naming a list.
	// MinVersion does not move.
	VersionWorkspacePublic = 84

	// VersionOwnAddress is the version from which a registration says whether its node
	// refuses its own public address to every workspace (WorkspaceCapability.OwnAddress,
	// #1437): it learned one through node.egress.own_address and refuses it, it learns
	// none, or it learns one and cannot vouch for refusing it now (none learned yet, its
	// probe silent past an hour, or its record unreadable: #1509), which it says again,
	// both ways, whenever it changes. The answer alone: no address and no probe URL
	// crosses the wire.
	//
	// REPORTED, NEVER REFUSED: below it the plane records the answer unknown, which a
	// deployment with server.workspaces.network.egress.require_own_address places no
	// workspace on, and every other deployment places as before. A node that learns its
	// address sends the field before any version is negotiated, which an older plane's
	// strict decoder refuses, so such a node is upgraded after its plane; one that learns
	// none omits it. MinVersion does not move.
	VersionOwnAddress = 85

	// VersionApplicationStarts is the version from which an application's golden is built,
	// held and captured only on a node that reads its guest's claim as one only when it
	// ends in "starts" (guesthold.Starts, #518): its guest recorded the declaration every
	// workspace restored from it starts its checkout services from. A guest older than
	// that start claims its build without it, and an older node would take that claim, so
	// a golden every workspace of which runs its warm services alone could be published.
	//
	// REFUSED: the plane places, launches, polls and captures an application's build only on
	// a node at it, as it did at VersionApplicationGolden. MinVersion does not move.
	VersionApplicationStarts = 86

	// VersionAgentStart is the version from which a node opens a relay stream on which a
	// workspace's guest is asked its owner's start of its coding agent (#1462): the node writes
	// the one request the open's kind names (start-agent or restart-agent) to the guest's checkout
	// service, and the stream carries the guest's one answer alone, which the node never reads.
	// It is the first stream that changes a guest, so the plane opens it once and never again
	// for the same ask.
	//
	// REFUSED: the plane opens either kind only on a process at it (ErrChannelTooOld), and an
	// older node refuses a kind it does not know (StreamUnknownKind), each answered as a node too
	// old to start an agent. No wire body changed. MinVersion does not move.
	VersionAgentStart = 87

	// VersionBuildRegistries is the version from which an application's build reaches the
	// container registries its declaration names in build.registries (#1513), each by the
	// hosts config.RegistryHosts lists, and from which golden_held's answer for a build unfit
	// at its hold names what its build's resolver refused (GoldenHold.Refused), read from the
	// node's own record of the build's guest.
	//
	// REFUSED, A DECLARATION NAMING REGISTRIES: an older node's strict decoder refuses the
	// declaration's new field unread, so the plane fails such a build in words rather than
	// launch it there; and a node at it refuses an application naming registries on a
	// registration that negotiated below it, answering a golden_build not attempted.
	// REPORTED, THE REFUSED NAMES: a node stops sending them to an older plane, whose strict
	// decoder would refuse the whole answer, and its golden fails without them. MinVersion
	// does not move.
	//
	// THE REGISTRIES' NAMES ARE THIS WIRE'S (config.Registries): a node holds a declaration to
	// them strictly, so a billet that names another registry takes a wire step of its own for
	// it, as this one did, and Wire answers it for a declaration naming it.
	VersionBuildRegistries = 88

	// VersionHomePersist is the version from which a workspace's start carries the
	// directories its owner's home persists (HomeDelivery.Persist, #1339), which the node
	// names to its guest beside the home's kind, and from which a node answers a start
	// whose guest's golden predates their links (WorkspaceResult.HomePersistUnsupported).
	//
	// REPORTED, NEVER REFUSED: the plane sends the list only to a node at it, and records a
	// workspace started below it, or answered so, as one whose home persists nothing, which
	// starts all the same; an older node would drop the list it decodes leniently. A node
	// zeroes the answer below it, which an older plane's strict decoder would refuse.
	// MinVersion does not move.
	VersionHomePersist = 89

	// VersionBrowserPublic is the version from which a browser session's egress is a full
	// workspace's (#1469): its start names its network (WorkspaceCommand.Network, Public,
	// with the operator's deny list, server.workspaces.network.egress.deny) where it said
	// Open, and the node runs it as a listed policy admitting every public destination, so
	// its own chain refuses the internal ranges, the networks its host's interfaces and
	// link routes are on, the node's own public addresses and the deny list, resetting and
	// recording each, rewritten at every sweep and closed when they cannot be read, as a
	// workspace's is. A node at it starts every session so, an older plane's Open start
	// among them (with no deny list, which that plane never sent), and restores afresh a
	// fork it finds running otherwise; one an older node process started and the plane
	// recorded running stays as it was until it is released.
	//
	// REFUSED, NEVER REPORTED: an older node refuses a session's start that names a
	// network, and would run one said Open refused only what the host's rules around
	// every workspace refuse, never the deny list; so every new session is placed only on
	// a host registered at it (alloc.BrowserPublicWireVersion, held equal) and started
	// only by a process at it. A session already running stays where it runs.
	// MinVersion does not move.
	VersionBrowserPublic = 90

	// VersionBrowserProbe is the version from which a node runs a browser session's
	// signed-in probe (#1032): CommandBrowserProbe asks the session's engine to open an
	// application's URL in a page of its own and read which of its two selectors matches,
	// and WorkspaceResult.Probed carries the engine's answer, from a closed set.
	//
	// REFUSED: the plane places a context's keep-alive session only on a node at it
	// (alloc.KeepAliveWireVersion), and sends a probe to no node below it, so no older node
	// is asked what it cannot answer. MinVersion does not move.
	VersionBrowserProbe = 91

	// VersionPublish is the version from which a node opens a relay stream on which billet
	// publishes a scheduled run's branch (#1321, StreamWorkspacePublish): the node writes a head
	// read or a push of the open's branch to the guest's checkout service, the push naming the
	// repository the node recorded for the workspace, and the stream carries the guest's one
	// answer alone. A node at it refuses a fork whose golden's guest cannot publish
	// (StreamGoldenTooOld).
	//
	// REFUSED: the plane opens the kind only on a process at it (ErrChannelTooOld), and an older
	// node refuses a kind it does not know (StreamUnknownKind); a run whose node is too old is
	// recorded as not published. The open's new fields are read only at it, and an older node
	// decodes an open leniently. MinVersion does not move.
	VersionPublish = 92

	// VersionGuestImages is the version from which a Firecracker node says which guest
	// images it can boot (#1544): its registration names, of those its control plane's
	// answer asked about (RegisterResponse.GuestImages), each it holds a generation of that
	// passed verification for its guest contract (RegisterRequest.Images), and whether it
	// could read its store at all (ImagesKnown). A tier's `<name>@verified` is placed only
	// on a host at this wire that said it holds name, so a host that registered before its
	// image was imported takes none of that work until it registers again saying so.
	//
	// SENT ONLY TO THE CONTROLLER THAT NEGOTIATED IT, never on a first registration, whose
	// plane's version the node does not know yet, nor to a controller failed over to: an
	// older plane's strict decoder would refuse the fields and so the node; a refusal of
	// them is asked again without. A plane at it holds a host at it that has not yet said,
	// which it does once it has read its store and nothing it was handed is in flight, or
	// a minute after by taking no more work until what it holds ends; a host below it is
	// placed as before. MinVersion does not move.
	VersionGuestImages = 93

	// VersionScheduledRuns is the version from which a node carries every scheduled run's
	// launch as this billet runs one (#1321): a task's mode is always named, auto among the
	// modes it takes, its owner's GitHub id reaches the guest for git's identity (#1521), and
	// a fork whose guest is too old for the task is refused while held, its result saying so
	// (WorkspaceResult.GoldenTooOld) so the run says to build the golden again. A scheduled run's
	// workspace is placed only on a host at it, and a run that finds room only on older hosts
	// ends node_too_old once its window passes, saying to upgrade them. MinVersion does not
	// move.
	VersionScheduledRuns = 94

	// VersionBrowserHosts is the version from which a node enforces a browser session's list of
	// allowed hosts (#1031): a start whose network names Hosts, not Public, runs reaching only
	// those exact hosts, its own resolver answering only them and the names their answers pass
	// through, its own chain refusing what a workspace's does and admitting TCP alone, and its
	// browser's managed policy blocking every other URL, QUIC and WebRTC's non-proxied UDP. A session with a list is placed only on a host at it, and its start is never
	// sent below it: a node below it decodes the start leniently and would not read Hosts, though
	// it refuses a browser network that is not every public destination. MinVersion does not move.
	VersionBrowserHosts = 95

	// VersionGoldenRevision is the version from which a node says the barrier revision a
	// golden's forks prove (WorkspaceResult.GoldenRevision, #1321): a capture's, as the
	// builder's guest said it at its hold, and a launch refused for a golden too old, as its
	// fork proved it. The plane records it on the golden, so a schedule says its golden is too
	// old for a scheduled run, and refuses the run, before a compute is started. Only a node at
	// it is read: an older one never says it. MinVersion does not move.
	VersionGoldenRevision = 96

	// VersionAgentTask is the version from which a node takes its owner's task for a running
	// workspace's agent (#1623): StreamWorkspaceAgentTask, whose open carries the task
	// (StreamOpen.Task), and which the node asks of the guest's checkout service as one request,
	// a short line and the prompt after it, so a guest that predates it answers that it does not
	// know the request. The plane opens the stream only on a node at it, and words an older one
	// as a node to upgrade. MinVersion does not move.
	VersionAgentTask = 97

	// VersionWorkspaceSetup is the version from which a workspace launched from the
	// deployment's base golden asks its guest to run its repository's setup once its
	// checkout is cloned (WorkspaceClone.Setup, #1588), and from which a node opens a relay
	// stream to what the guest says became of it (StreamWorkspaceSetup).
	//
	// REFUSED, both ways: a node below it would drop the request unread and start the
	// workspace with no setup and nothing said, so the plane places a create from a base
	// golden only on a process at it (alloc.BaseWorkspaceWireVersion), holds its start until
	// its host's process is at it, and dispatches a launch asking the setup only at it; a
	// node whose registration negotiated below it refuses one by name; and the plane opens
	// the stream only on a process at it, a node below it refusing the kind as unknown,
	// which the plane reads as could-not-tell, never as a setup that did not run.
	// MinVersion does not move.
	VersionWorkspaceSetup = 98

	// VersionGuestContract is the version from which a registration says the guest
	// contract the node's build boots a Firecracker guest image by
	// (RegisterRequest.GuestContract, firecracker.GuestContract, #1555), which the plane
	// records with the node and `billet images reap --contracts-below` reads to prove that
	// no node still speaks a contract whose images it gives up.
	//
	// REPORTED, NOT REFUSED: a contract decides only what that reap may remove, and a node
	// that does not say one is could-not-tell to it. Below it the plane records none
	// (negotiatedGuestContract). A node says it only to a plane it has already negotiated
	// it with, as it says its guest images, since an older plane's strict decoder refuses
	// the field and so the node; a first registration says none, and the node registers
	// again once its plane's wire is known. MinVersion does not move.
	VersionGuestContract = 99

	// VersionSuspendHolders is the version from which a suspend may ask its node to end the
	// processes holding its owner's home rather than be refused for them (WorkspaceCommand.
	// EndHolders, #514 (d)), and from which a suspend's answer names the holders its guest refused
	// it for and those it ended (WorkspaceResult.Holders and EndedHolders), the guest's words.
	//
	// REFUSED one way, REPORTED the other: a node below it would read a suspend asking to end the
	// holders as one that does not, and its guest would refuse it, so the plane sends that suspend
	// only to a process at it (alloc.SuspendHoldersWireVersion) and refuses it otherwise; and a node
	// sends the holders only on a registration that negotiated it, a plane below it refusing the
	// whole answer, so below it the plane hears only how many held the home, in its error.
	// MinVersion does not move.
	VersionSuspendHolders = 100

	// VersionRefScopedCaches is the version from which a node knows a tier's
	// `cache.publish: ref-scoped` (#1720): a pull request's sticky disks read its own
	// ref's generation, then the default branch's, and publish under its own ref
	// alone. REFUSED BELOW IT, never reported: an older node refuses a publish policy
	// it does not know, so the plane places a ref-scoped tier's job on no node below
	// it and says so. Nothing in a body changes; MinVersion does not move. From 102 a
	// ref-scoped tier needs VersionNoPullRequest instead, since a node at 101 takes
	// every unbound answer to a named run as no.
	VersionRefScopedCaches = 101

	// VersionNoPullRequest is the version from which the plane's early answer about a job
	// may say its run is definitely no pull request of the repository's
	// (CacheAuthority.NoPullRequest, #1720), the one unproven answer a node lets stand for
	// a ref-scoped cache's read; any other it waits past for the job's binding; and from
	// which a node scopes a pull request's Go build cache by its ref. A plane below it
	// never sends the field, so a node at it waits as it would without a hint. A node
	// below it ignores the field and takes every unbound answer to a named run as no, so
	// a ref-scoped tier is placed and launched only at it (alloc.RefScopedCachesWireVersion
	// and Runner.Launch, which VersionRefScopedCaches held before): REFUSED below it.
	// MinVersion does not move.
	VersionNoPullRequest = 102

	// VersionRefQuota is the version from which a launch's cache spec says what a
	// repository's pull requests' ref-scoped caches may hold together (config.CacheSpec's
	// RefQuota, #1720), which the node records in its site's store where the sweep that
	// holds them to it reads it. A node below it would ignore the quota and record none, so
	// a ref-scoped tier, which always has one, is placed and launched only at it
	// (alloc.RefScopedCachesWireVersion, Runner.Launch): REFUSED below it. MinVersion does
	// not move.
	VersionRefQuota = 103

	// VersionSuspendAgentBusy is the version from which an aborted suspend's answer says its
	// guest refused it because the coding agent did not end within its bound
	// (WorkspaceResult.AbortedFor, AbortedForAgent, #1682), which the plane asks again once, a
	// little later, since an agent whose start had just finished ends by then.
	//
	// REPORTED, NOT REFUSED: a node says it only to a plane at it, since a plane below it would
	// refuse the whole answer, and below it the plane reads the abort it also is and asks
	// nothing again, as before. MinVersion does not move.
	VersionSuspendAgentBusy = 104

	// VersionGoldenFingerprint is the version from which a node_fingerprint command may name a
	// golden (WorkspaceCommand.Snapshot and Golden, #1781): the node fingerprints the exact
	// generation that golden's compatibility record names, its published copy here or the one its
	// store shares, held to the evidence first, never the image the command names. What a golden
	// of an alias image (`<name>@verified`) needs, since the alias moves and a host's fingerprint
	// is for one generation's guest kernel.
	//
	// GATED BY THE PLANE: it asks a golden of an alias image only of a node at it, since a node
	// below it would fingerprint the alias, which names no generation, and fail every pass. A
	// pinned image is asked as before, of any node. MinVersion does not move.
	VersionGoldenFingerprint = 105

	// VersionGuestDisks is the version from which a registration says what its node found of
	// the guest-disks rules its host's udev reads (RegisterRequest.GuestDisks, #1761): whether
	// they are the ones its billet ships, which keep every disk it hands a guest from the
	// host's own probe. A Firecracker node judges them afresh at each registration; any other
	// says not_applicable.
	//
	// REFUSED AT PLACEMENT for a node at it: the plane places an untrusted tier's runner on a
	// Firecracker host at it only where the rules hold, and a host that did not say, or said
	// anything else, takes none. A node below it says nothing and is not judged: it takes
	// untrusted work as before until it registers at it, which `billet status` names, since
	// refusing silence would stop every untrusted job of a fleet for a plane-first rollout's
	// length. A node says it only to a plane it has already negotiated this version with, as
	// it says its guest contract, since an older plane's strict decoder refuses the field and
	// so the node; a first registration says none, and the node registers again once its
	// plane's wire is known. MinVersion does not move.
	VersionGuestDisks = 106

	// VersionDiscardKeepVolume is the version from which a workspace's discard may keep its
	// checkout (WorkspaceCommand.KeepVolume, #1688): its generations named alone are
	// discarded, a recovery's, before the workspace starts again on that checkout.
	//
	// REFUSED BELOW IT: a node decodes a command leniently, so one below would drop the field
	// unread and discard the checkout the recovery keeps; the plane sends one only to a
	// process at it (nodeplane's floor, and the controller's own check). MinVersion does not
	// move.
	VersionDiscardKeepVolume = 107

	// VersionVMMEnded is the version from which a find's answer says the instance it found has
	// ended, its process proved exited by its backend (WorkspaceResult.Ended, #1798): a
	// workspace's VMM that died with its jail left, which its controller records as needing
	// recovery and stops, releasing it only on its teardown's proof.
	//
	// REPORTED, NOT REFUSED: a node says it only to a plane at it, since a plane below it would
	// refuse the whole answer, and the plane reads it only from a process at it; below it a dead
	// VMM is read as found, as before. MinVersion does not move.
	VersionVMMEnded = 108

	// VersionBuildOutput is the version from which golden_held's answer for an unfit build
	// carries what its build said (GoldenHold.Output): the last MaxHoldOutput bytes of the
	// build's own transcript, its warm-up's output among them, as its guest answered them, so
	// an application's owner reads why their build failed.
	//
	// REPORTED, NEVER REFUSED: a node below it says no output, which is what a plane shows for
	// a build that said none, and a node strips it for a plane below it, whose strict decoder
	// would refuse the answer and so the golden's end. MinVersion does not move.
	VersionBuildOutput = 109

	// VersionCaptureUnwound is the version from which golden_capture's answer says a capture
	// cannot be made of its build again (WorkspaceResult.CaptureUnwound, #1434): an earlier
	// capture paused its guest and published nothing, so the guest answers no hold and holds what
	// the pause froze. The plane fails the golden, and its builder is stopped on proof.
	//
	// REPORTED, NEVER REFUSED: a node below it says only an error, which a plane asks again as
	// before, and a node strips it for a plane below it, whose strict decoder would refuse the
	// answer. MinVersion does not move.
	VersionCaptureUnwound = 110

	// VersionBuildRefusal is the version from which a node refuses an application's golden build
	// what it refuses a workspace, whatever its build.egress lists (#1454): the internal ranges,
	// the networks its host is on, its own public addresses, and the operator's deny list, which
	// golden_build carries (GoldenApplication.Deny).
	//
	// REFUSED, NEVER REPORTED: a node below it reads the build's list alone, its deny list a field
	// it does not know, so the plane launches no application's build on one and fails the golden
	// saying so. Only the launch is held to it: a build whose launch was answered goes on as it
	// began, and one placed, or launched unanswered, when its plane moved to this wire is failed.
	// The deny list's grammar (masked IPv4 networks, GoldenApplication.Check) is this wire's, so a
	// deny list that names more takes a wire step of its own. MinVersion does not move.
	VersionBuildRefusal = 111

	// VersionBuildLevel is the version from which a node reads an application's golden build's
	// own level and package managers' hosts (#1454): build.level none, limited or full and
	// build.package_managers in its declaration, a full build compiled as every public destination
	// its node refuses what a workspace is, and the package managers' hosts carried in BuildHosts.
	//
	// REFUSED, NEVER REPORTED: a node below it decodes the declaration strictly and refuses keys it
	// does not know, so the plane places and launches a build naming either only on one at it, as
	// it does one naming registries (GoldenApplication.Wire). MinVersion does not move.
	VersionBuildLevel = 112

	// VersionBuildInterrupted is the version from which golden_held may answer a build unfit for a
	// reason its node decided (#1487): UnfitEgressUnrestored, its network rules removed and not put
	// back, so its golden fails saying why rather than timing out.
	//
	// REPORTED, NEVER REFUSED: a node strips it for a plane below it, whose strict check refuses a
	// reason it does not know, and answers that plane not yet held, so its build times out rather
	// than be read further. MinVersion does not move.
	VersionBuildInterrupted = 113

	// VersionRunnerGolden is the version from which a launch may name the runner golden its tier
	// starts from (#939, Command.Golden), and a node answers how it started the runner
	// (CommandResult.Start).
	//
	// NEVER SENT BELOW IT, each way: an older node ignores a golden and boots cold, which is safe, so
	// the plane names none to it; and an older plane's strict decoder refuses a result with a start
	// report, so a node sends none below it. MinVersion does not move.
	VersionRunnerGolden = 114

	// VersionClosedPullRequests is the version from which a node may ask its plane which of a
	// repository's pull requests closed (#1733, GET closed-pull-requests), and
	// retire the caches their merge refs published.
	//
	// NEVER ASKED BELOW IT: an older plane has no such route, and a node keeps those caches to
	// their age and quota, as it did. MinVersion does not move.
	VersionClosedPullRequests = 115

	// VersionLiveUsage is the version from which the plane can ask a node for what it has
	// measured so far of a job still running (#1765, CommandReadUsage), which the node answers
	// from its sampler without reading the job again or changing what it keeps.
	//
	// A DIAGNOSTIC, reported rather than refused. CHECKED WHERE IT IS SENT: the plane sends no
	// CommandReadUsage below it, which an older node would answer as an unknown command after a
	// wait, and says the node is too old to be asked. Its usage report at the job's end is
	// unchanged either way, so what an older pairing loses is the view while it runs.
	// MinVersion does not move.
	VersionLiveUsage = 116

	// VersionGoldenDisk is the version from which a golden build may name its root's size
	// (WorkspaceCommand.Disk, #1895): its builder's root cloned at it and its filesystem grown
	// before the guest boots, as a cold launch's is, so every fork of a runner golden runs on its
	// tier's disk.
	//
	// REFUSED BELOW IT: an older node would build the golden at the image's own size under a
	// record saying the tier's, so its forks would run with less disk than their tier's cold
	// runners. Its build is placed only on a node at it (alloc.DiskGoldenWireVersion), and its
	// command sent only to one. MinVersion does not move.
	VersionGoldenDisk = 117

	// VersionStorageDenied is the version from which a resume refused because the operator's deny
	// list covers the storage network its owner's home is reached on says which entry and which
	// network (WorkspaceResult.StorageDenied, #1470), answered not attempted so it is asked again
	// once the deny list is fixed, and the plane says what to change on the workspace.
	//
	// REPORTED BELOW IT, never refused: a plane below would refuse the whole answer, so the node
	// leaves the field off, and the plane reads the resume as not attempted, its reason in its
	// log. MinVersion does not move.
	VersionStorageDenied = 118

	// VersionWorkspaceEgress is the version from which a node says which of its workspaces its egress
	// host closed because it cannot serve their network rules, with why, and which it serves
	// (WorkspaceEgressRequest, POST /v1/nodes/{node}/workspace-egress, #1484), after every sweep, and
	// the plane records the closure on each workspace for its compute, which its shows say. Its reasons
	// (rules_unrestored, rules_unproved, record_unread) are this version's closed set, which the plane
	// refuses a report outside of whole: a reason a later billet adds is carried only from a later
	// version, below which its node leaves that compute out.
	//
	// REPORTED BELOW IT, never refused: a plane below has no such route and is not asked, so its
	// workspaces' shows say nothing, and the node's log is the only word. MinVersion does not move.
	VersionWorkspaceEgress = 119

	// VersionAgentConversation is the version from which an owner's start of a workspace's agent may
	// name a new conversation the agent begins on (StreamOpen.Conversation, #1526), which the node
	// writes into the start's line to the guest. A node below would ignore the field and start the
	// agent on its old conversation while the plane records the new one, so the plane opens such a
	// start only on a node at it, and words an older one as a node to upgrade. MinVersion does not
	// move.
	VersionAgentConversation = 120

	// VersionBrowserRecordHosts is the version from which a node records the hostnames a
	// browser session's requests name (#1587): BrowserStart.RecordHosts asks a start to record
	// them, its answer says when the session's engine was too old to
	// (BrowserStarted.HostsUnrecorded), and CommandBrowserHosts reads the record into
	// WorkspaceResult.Hosts, the guest's word.
	//
	// REFUSED: the plane places a recording session only on a node at it
	// (alloc.RecordHostsWireVersion, held equal) and sends the hosts command to no node below
	// it; an older node decodes a start leniently and would record nothing in silence.
	// MinVersion does not move.
	VersionBrowserRecordHosts = 121

	// VersionBrowserEgressProbe is the version from which a node measures a browser session's
	// egress address (#1565): BrowserStart.EgressProbe asks it to dial the edge's probe from the
	// session's own network namespace, before the session's guest exists, presenting the
	// session's probe, so the edge records the address it saw.
	//
	// REPORTED: an older node decodes a start leniently and dials nothing, which leaves that
	// session's address unknown, the meaning of no probe; the plane sends a probe to no node
	// below it all the same. MinVersion does not move.
	VersionBrowserEgressProbe = 122

	// VersionGuestMemory is the version from which a guest report carries the guest's memory peak as its
	// node read it from the report it encoded (#1043): lease.GuestReport.Memory, kept as given beside the
	// report so `billet jobs rightsize` reads a small row rather than the report's head.
	//
	// REPORTED, NOT REFUSED: below it the node sends the report without it, since an older plane's strict
	// decoder would refuse the whole report over the field, and the ledger then holds no peak for the
	// job, which a reader takes from the report's head as before. An older node sends none. MinVersion
	// does not move.
	VersionGuestMemory = 123

	// VersionBrowserStrictEgress is the version from which a node refuses a strict context's session
	// (#1565) whose egress probe the edge did not answer recorded and matching its context's pin:
	// BrowserStart.StrictEgress asks it, and a refused start answers WorkspaceResult.EgressRefused beside
	// nothing started, before its guest's egress opened.
	//
	// REFUSED: the plane places a strict session only on a node at it (alloc.StrictEgressWireVersion,
	// held equal); an older node decodes a start leniently and would run the session whatever its
	// address. MinVersion does not move.
	VersionBrowserStrictEgress = 124

	// VersionCaptureUnfit is the version from which golden_capture's answer says the build's guest
	// answered unfit at its hold (WorkspaceResult.CaptureUnfit, #2157), by the hold's closed reason
	// in golden_held's words, so the plane fails a golden still unfit past its grace rather than
	// asking again on every pass for ever.
	//
	// REPORTED, NEVER REFUSED: a node below it says nothing, and the plane asks again as before; a
	// node strips it for a plane below it, whose strict decoder would refuse the answer.
	// MinVersion does not move.
	VersionCaptureUnfit = 125

	// VersionChromeCheck is the version from which a browser golden's build checks Chrome's
	// directory at its hold (#1109): golden_build says it builds a browser golden
	// (WorkspaceCommand.BrowserGolden), golden_capture's answer says what its builder's guest said of
	// Chrome's directory (WorkspaceResult.GoldenChrome), and a guest unfit for it answers UnfitChrome.
	//
	// REPORTED, NEVER REFUSED: a node below it ignores BrowserGolden and builds the golden unchecked, which
	// the plane records as unverified; a node strips GoldenChrome for a plane below it, whose strict
	// decoder would refuse the answer, and says UnfitChrome to one as UnfitGuest. MinVersion does
	// not move.
	VersionChromeCheck = 126

	// VersionBrowserTeardown is the version from which a workspace_destroy of a browser session's
	// compute names its session (WorkspaceCommand.BrowserSession, #1138), and a node whose backend
	// can hold a teardown to it destroys only that session's fork, leaving an instance recorded as
	// another's, or as no session's, and its charge as they are.
	//
	// REPORTED, NEVER REFUSED: a node below it ignores the field and destroys by the compute's
	// name, as every node did, and the name is the compute's own. MinVersion does not move.
	VersionBrowserTeardown = 127

	// VersionSuspendGuestNotReady is the version from which an aborted suspend's answer says its
	// node never reached the guest's barrier because nothing in the guest listened there yet
	// (WorkspaceResult.AbortedFor, AbortedForGuest, #2186): a guest just started, or just recovered,
	// whose checkout service is not up. The plane keeps such a suspension and asks it again, backing off, until
	// a bound from its first refusal, rather than dropping its owner's request.
	//
	// REPORTED, NOT REFUSED: a node says it only to a plane at it, and below it says the abort with
	// no reason, which such a plane reads as any other refusal and asks nothing again, as before.
	// MinVersion does not move.
	VersionSuspendGuestNotReady = 128

	// VersionWorkspaceStack is the version from which a node opens a relay stream to what a
	// workspace's guest says became of its application's stack (StreamWorkspaceStack, #518):
	// the guest's agent-state service's `stack` request, answered with gueststack's record.
	//
	// REPORTED BELOW IT, never refused: the plane opens the stream only on a process at it, a
	// node below it refusing the kind as unknown, which the plane reads as could-not-tell
	// (node_too_old), never as a stack that did not start. Nothing else changes. MinVersion does
	// not move.
	VersionWorkspaceStack = 129

	// VersionHomeEmpty is the version from which a node that attaches EFS homes empties one
	// owner's home through that owner's own access point (CommandHomeEmpty, #1465), for a
	// removal the ledger admitted: WorkspaceCommand.HomeEmpty names the home, and
	// WorkspaceResult.HomeEmptied answers what became of it.
	//
	// REFUSED BELOW IT: the plane sends the command to no process below it, and a node below
	// it refuses the kind as unknown; its answer is sent only to a plane that asked it.
	// MinVersion does not move.
	VersionHomeEmpty = 130

	// VersionWorkspaceVolumeBytes is the version from which a registration says the size its
	// node creates a workspace's checkout at (WorkspaceCapability.VolumeBytes, #516), which the
	// plane records on the node, and a started launch's or fork's answer says the size it read
	// from the checkout's device (WorkspaceResult.CheckoutBytes), which the plane records as the
	// workspace's charge in the transaction that marks its compute running: a checkout is
	// created by whichever VMM first claims it, at that node's size then, and never resized.
	//
	// REPORTED, NEVER REFUSED: below it the plane records neither, and a workspace started there
	// is charged a size the ledger cannot tell, which is never read as none; an answer's size from
	// a process below it is not believed. A node that runs workspaces sends the registration's
	// field before any version is negotiated, which an older plane's strict decoder refuses, so
	// such a node is upgraded after its plane; one that runs none omits it. MinVersion does not
	// move.
	VersionWorkspaceVolumeBytes = 131

	// VersionInventoryDated is the version from which an inventory is dated on the plane's
	// clock, by a cause, never by when it arrived (#1163): a registration's and every
	// reconciliation's answer carries the plane's time as a marker (ListedAfter), and a
	// reconciliation carries back the newest marker its process held before it began the list.
	// A list is taken after the moment its marker names, so the plane judges what it omits as
	// absent from then, which is never later than it was taken: a marker can only make a date
	// early, which delays a release, never late, which would sell a running machine's slot.
	//
	// UNDATED AT IT FREES NOTHING: a process at it that sends no marker the plane gave (none, one
	// it cannot read, another plane's, which names another issuer, or one later than its own
	// clock) frees nothing from absence; a registration's own list, taken before any marker of its
	// registration, frees nothing either. Below it the plane dates a list by its arrival, as it
	// always did. The plane's strict decoder refuses the request's field below it, so a node sends
	// it only at it; a sweep command carries its marker at every version, which an older node,
	// decoding a command leniently, ignores. MinVersion does not move.
	VersionInventoryDated = 132

	// VersionPredecessorCustody is the version from which a superseded recovery may prove that a
	// lease another process of this node was given is this host's own (#2332), so a process
	// superseded before its recovery holds what a crashed predecessor on its host left running.
	//
	// THE PROOF IS A SECRET, NEVER AN INCARNATION, which logs, status and the ledger show: every
	// process mints a custody secret kept only in its host's root-only custody file, beside its
	// ending record and never in it, and sends its SHA-256 at registration in HeaderCustodyHash,
	// which the plane records, by node and incarnation, on what it gives that process. A recovery's
	// proved claim (ClaimCustodyRequest.ProvedOnly) names its host's earlier processes' secrets
	// (Predecessors), and the plane moves a lease to the claimant only where one of them hashes to the
	// hash its owner registered with and that owner is not the node's current process; a proved claim
	// moves nothing else, as the claim of what a process holds would. What it proves is a lease's host,
	// for a claim: the lease routes admit a request naming the owner's incarnation, as they always did.
	//
	// The header is sent at every version, which an older plane ignores, so an older plane is
	// reported: it records no hash, and refuses a proved claim, whose refusal is the answer, never a
	// plain claim sent in its place. The claim of what a process holds carries no secret. An older node
	// sends neither, and a plane at it behaves as below it. MinVersion does not move.
	VersionPredecessorCustody = 133

	// VersionRootBytes is the version from which a find of a running VMM answers the size of the
	// root disk it holds, read from its device (WorkspaceResult.RootBytes, #516): a workspace's or a
	// golden build's root, a clone of its golden's disk, which a restore never resizes, so the plane
	// records it as that golden's disk size, every workspace of the golden's root charge.
	//
	// A golden build's capture answers the size of its builder's root too.
	//
	// REPORTED, NEVER REFUSED: below it a find answers no size, which the plane reads as one it cannot
	// tell, and the node's client drops the field. MinVersion does not move; under a storage limit a
	// repository's or the base golden is built only on a host at it (alloc.RootBytesGoldenWireVersion).
	VersionRootBytes = 134

	// VersionGoldenStorage is the version from which a host of a store says the size of each golden
	// family it lists (GoldenDisk.Bytes, #516 stage 4), its disk's generation as the store provisioned
	// it: what a golden is charged against server.workspaces.max_storage once it is read, and the listing
	// that, once a host at it made one of a store, holds that store's goldens to the limit. From it a host
	// reclaims a golden family only from the store CommandGoldenReclaim names (WorkspaceCommand.Store), so
	// a golden's removal, which ends its charge, is proved only of its own store.
	//
	// REPORTED, NEVER REFUSED: below it a family says no size, and the node's client drops the field; a
	// store listed only below it holds none of its goldens to the limit yet. MinVersion does not move.
	VersionGoldenStorage = 135

	// VersionGoldenListingProof is the version from which a host's listing of its store's golden families
	// (CommandGoldenDisks) is held to the store the plane names (WorkspaceCommand.Store), its provider's store
	// identity read before and after the enumeration, and says it was whole (WorkspaceResult.Listed): a family
	// such a listing does not hold is gone from that store, what a failed golden's charge ends on (#516 stage
	// 4b).
	//
	// REPORTED, NEVER REFUSED: below it a listing names no store it was held to and says nothing whole, and the
	// node's client drops the field; the plane measures from it as at VersionGoldenStorage and settles nothing
	// from it. MinVersion does not move.
	VersionGoldenListingProof = 136

	// VersionGoldenRootHold is the version from which a golden build's node holds its root to what the build
	// reserved and to the store it was placed in (WorkspaceCommand.RootHeld, RootReserved and Store, #516 stage
	// 4c): before anything is cloned, it refuses a root past the reservation, a store other than the one named,
	// or a root whose size it cannot read, answering nothing started with a closed reason
	// (WorkspaceResult.RootRefused) and, for a root past its reservation, what that root needs and the
	// generation it resolved. Under server.workspaces.max_storage a build is admitted against the limit only on
	// a node at it.
	//
	// REPORTED, NEVER REFUSED: below it a node holds nothing, the node's client drops the result's fields, and
	// the plane admits no build placed there, charging it from its capture. MinVersion does not move.
	VersionGoldenRootHold = 137

	// VersionLostRootDiscard is the version from which a node discards, by the compute's name, the root disk a
	// lost host left in the store it shares (CommandLostRootDiscard, #2336).
	//
	// NEVER SENT BELOW IT: an older node knows no such command, and the disk stays owed until a host of its store
	// at it is in contact. MinVersion does not move.
	VersionLostRootDiscard = 138

	// VersionClaimQuestion is the version from which the plane may answer a report of a host's upgrade
	// claim with a question (UpgradeClaimResponse.Question), and the node, having it, reads its host's claim
	// again and reports it with the question beside it (UpgradeClaimRequest.Answers): the proof an idle stop
	// needs that a claim was read after its cordon (#2346), which no arrival time or clock gives.
	//
	// REPORTED, NEVER REFUSED: below it a node is asked nothing and its client drops the member, and an idle
	// stop reads its claim as could-not-tell, which keeps the host up; a rollout's use of the claim is
	// unchanged. MinVersion does not move.
	VersionClaimQuestion = 139

	// VersionDeclaredStore is the version from which a node says the cluster its operator declared its storage in
	// (WorkspaceCapability.DeclaredFSID, node.ceph.fsid), and the plane refuses a registration whose store is in
	// another (#2398).
	//
	// REPORTED BY A NODE THAT DECLARES ONE ALONE: an older plane's strict decoder refuses the field, as any
	// registration field's, so the server is upgraded first; a node that declares none registers as before. MinVersion
	// does not move.
	VersionDeclaredStore = 140

	// VersionWorkspaceHome is the version from which a node opens a relay stream to what a workspace's
	// guest says of its owner's home and the cluster that holds it (StreamWorkspaceHome, #1158).
	//
	// REPORTED, NEVER REFUSED: below it the plane opens none and says the node is too old to ask, never that
	// the home answers. MinVersion does not move.
	VersionWorkspaceHome = 141

	// VersionHomeKept is the version from which a removal without discard may ask its node to stop the
	// VMM only once its owner's home was written back (WorkspaceCommand.KeepHome, #1182), and its node
	// answers a home that was not with WorkspaceResult.HomeKept, the VMM running on.
	//
	// REPORTED, NEVER REFUSED: below it the plane asks for nothing of the kind, and a removal goes ahead
	// on its saved checkout as before, what became of the home recorded on the workspace. MinVersion does
	// not move.
	VersionHomeKept = 142

	// VersionBrowserPasskeys is the version from which a browser session's start may ask whether its
	// Chrome refuses passkeys (BrowserStart.Passkeys, #2452), and its answer says
	// (BrowserStarted.Passkeys).
	//
	// REPORTED, NEVER REFUSED: a node below it is asked nothing, and its golden stays could-not-tell,
	// which refuses no session. MinVersion does not move.
	VersionBrowserPasskeys = 143

	// VersionBrowserInputHold is the version from which a node writes the hold an input stream's open
	// asks for (StreamOpen.Hold, #2506) to its session's engine, before it answers the open.
	//
	// NEITHER REFUSED NOR REPORTED: for a node below it, which ignores the field, the plane writes the hold
	// itself once the stream is open, as its edge did, and a relay more than the engine's five seconds
	// late leaves that engine to give the input unadmitted. MinVersion does not move.
	VersionBrowserInputHold = 144

	// VersionAdoptedMemory is the version from which a guarded node's memory report says
	// what each guest it adopted holds of the host's memory
	// (MemoryReportRequest.AdoptedMemory, #2564), so the plane counts against the reading
	// only what such a guest was charged and has not taken.
	//
	// REPORTED, GATED BY THE NODE, which drops it below this version because an older
	// plane's strict decoder would refuse the whole reading. Its absence means what it
	// always did: every adopted guest's whole charge counts, which sells less and never
	// more. MinVersion does not move.
	VersionAdoptedMemory = 145

	// VersionColdRunners is the version from which a node whose host can start no runner from a
	// snapshot says so (WorkspaceCapability.ColdRunners, #2498), so a tier's runner golden is built,
	// copied and named only where one of its runners could be restored from it.
	//
	// REPORTED: a node below it says nothing, and is taken to restore them, as before. Only a node that
	// cannot sends it, so every other's registration reaches an older plane unchanged; that one's is
	// refused by an older plane's strict decoder, so the server is upgraded first. MinVersion does not
	// move.
	VersionColdRunners = 146

	// VersionRunnerEnded is the version from which a node may ask whether the runner in a machine
	// it adopted is over (GET leases/{lease}/runner/ended, #2665), and end the machine on two
	// answers that it is.
	//
	// REPORTED, NEVER REFUSED: a node below it never asks and a plane below it is never asked, and
	// the machine runs until it exits by itself, as before. MinVersion does not move.
	VersionRunnerEnded = 147
)

// FormatListedAfter is an inventory's marker (VersionInventoryDated): the issuing plane's own id
// and its time, UTC to the nanosecond, as issuer@time.
//
// THE ISSUER, so a plane dates a list only by a marker on its own clock: one another controller
// gave before a failover is on that controller's clock, which may run ahead of this one's, and
// would date a list late by the difference.
func FormatListedAfter(issuer string, t time.Time) string {
	return issuer + "@" + t.UTC().Format(time.RFC3339Nano)
}

// ParseListedAfter reads a marker FormatListedAfter wrote, its issuer and its time, and answers
// false for anything else, an empty one included: a marker that cannot be read dates nothing.
func ParseListedAfter(s string) (string, time.Time, bool) {
	issuer, at, found := strings.Cut(s, "@")
	if !found || issuer == "" || len(issuer) > maxMarkerIssuer {
		return "", time.Time{}, false
	}

	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil || t.IsZero() {
		return "", time.Time{}, false
	}

	return issuer, t.UTC(), true
}

// maxMarkerIssuer bounds a marker's issuer, a plane's id.
const maxMarkerIssuer = 64

// RunnerGolden is the golden a launch's runner is restored from (#939): the ledger's id for it,
// the snapshot its node publishes it under, and the evidence its builder recorded, which the node
// compares before it restores anything.
type RunnerGolden struct {
	ID       string           `json:"id"`
	Snapshot string           `json:"snapshot"`
	Evidence SnapshotEvidence `json:"evidence"`
}

// RunnerGoldenWire is the oldest wire whose process restores a runner golden built at disk (#1895), zero being its
// image's own size: what a launch's delivery drops a golden below, and what a golden's holder must speak to be one.
func RunnerGoldenWire(disk config.ByteSize) int {
	if disk > 0 {
		return VersionGoldenDisk
	}

	return VersionRunnerGolden
}

// StartReport is how a launch's runner started (#939): restored from the golden its launch named,
// or booted cold, and why, from a closed set (StartCold*).
type StartReport struct {
	Restored bool   `json:"restored,omitempty"`
	Golden   string `json:"golden,omitempty"`
	Cold     string `json:"cold,omitempty"`
}

// Why a runner of a tier that starts from a snapshot booted cold.
const (
	// StartColdNeverReleased is a fork proved never released and gone, or never made (a golden removed
	// or unfit before its restore among them), so its job started cold.
	StartColdNeverReleased = "never_released"
	// StartColdGoldenStale is a fork refused because its golden was built from a generation other than
	// the one its alias image resolves to on its host now, never released, so its job started cold and
	// its tier's golden is built again.
	StartColdGoldenStale = "golden_stale"
	// StartColdNoRestorer is a node whose provider restores no fork.
	StartColdNoRestorer = "no_restorer"
)

// The reasons WorkspaceResult.AbortedFor names, a closed set.
const (
	// AbortedForAgent is an aborted suspend its guest refused because the coding agent did not end
	// within its bound (#1682).
	AbortedForAgent = "agent"
	// AbortedForGuest is an aborted suspend its node never asked of the guest's barrier because
	// nothing in the guest listened there yet (#2186), from VersionSuspendGuestNotReady.
	AbortedForGuest = "guest"
)

// UpgradeClaimEvery is how often a node reports its host's upgrade claim: often
// enough that a claim an operator's resume released stops refusing a retry within
// a minute, and a report the plane writes to its ledger only when it changes.
const UpgradeClaimEvery = 30 * time.Second

// UpgradeClaimAsked is how often a node reports it while the plane asks a question of it
// (VersionClaimQuestion), so each proof after a stop's first costs seconds; and ClaimQuestionFor is
// how long the plane goes on asking one that nobody renews, after which the node's reports go back
// to their ordinary cadence.
const (
	UpgradeClaimAsked = 2 * time.Second
	ClaimQuestionFor  = 2 * time.Minute
)

// Range is the span of wire versions a build speaks, inclusive at both ends.
type Range struct {
	Min int
	Max int
}

// Self is the range this build speaks.
func Self() Range { return Range{Min: MinVersion, Max: Version} }

// Speaks reports whether a version is inside this range.
func (r Range) Speaks(v int) bool { return v >= r.Min && v <= r.Max }

// String renders a range the way both sides' diagnostics name it.
func (r Range) String() string { return strconv.Itoa(r.Min) + "-" + strconv.Itoa(r.Max) }

// DeclaredRange reads the range a peer claimed, reporting false if what it
// claimed is not a range at all.
//
// AN ABSENT MINIMUM MEANS EXACTLY max, NEVER ZERO. A build that declares no
// floor implements one version; reading the zero as "and everything down to 0"
// would record a range that peer never implemented, and the report that decides
// when an old protocol may be RETIRED is read straight off these numbers. A zero
// there says a host is holding open versions nobody has ever run.
//
// AND THERE ARE THREE ANSWERS HERE, NOT TWO. Absent, valid, and CONTRADICTORY
// are different facts, and the first version of this collapsed the third into
// the first: a peer declaring a minimum of 14 and a newest of 12 was normalised
// to "speaks exactly 12", so the server would settle on a version that peer had
// just said it does not implement — the semantically-unsafe pairing MinVersion
// exists to refuse, admitted by the function meant to describe it. A peer that
// declares no version at all is the same kind of nothing. Both are refused by
// the caller before any of registration's side effects run.
func DeclaredRange(minVersion, maxVersion int) (Range, bool) {
	if maxVersion <= 0 || minVersion > maxVersion {
		return Range{}, false
	}

	if minVersion < 0 {
		return Range{}, false
	}

	if minVersion == 0 {
		return Range{Min: maxVersion, Max: maxVersion}, true
	}

	return Range{Min: minVersion, Max: maxVersion}, true
}

// Negotiate reports the highest version both builds speak.
//
// THE BRIDGE RUNS ONE WAY, and that is a property of the wire rather than a
// policy choice. The control plane decodes request bodies with
// DisallowUnknownFields while a node decodes responses leniently, so an OLD
// node's registration is a subset of a new server's struct and decodes cleanly,
// and a new server's response decodes on an old node. The reverse need not: a
// new node's body that carries a field an old server does not know reaches its
// strict decoder and is rejected before any version check can run. So an upgrade
// is SERVER FIRST. A node-first registration without such a field negotiates the
// overlap like any other, so behaviour after registration is gated on the
// negotiated version and never on registration having refused the node.
func Negotiate(a, b Range) (int, bool) {
	high := min(a.Max, b.Max)
	low := max(a.Min, b.Min)

	if high < low {
		return 0, false
	}

	return high, true
}

// CommandKind names what the server is asking a node to do.
type CommandKind string

const (
	// CommandLaunch starts compute for a lease that is already durable and
	// already counted against the budget.
	CommandLaunch CommandKind = "launch"
	// CommandDestroy removes whatever a launch started for a request.
	CommandDestroy CommandKind = "destroy"
	// CommandSweep asks a node to destroy compute whose lease is no longer open.
	//
	// EXISTS BECAUSE REAPING IS WHAT MAKES AN ORPHAN. The control plane sweeps
	// after every reap — the lease it just terminalised is exactly what leaves a
	// container unaccounted for — and it cannot enumerate a remote host itself.
	// Without this the causal link is broken by the split: the server would reap,
	// and the node would notice minutes later on a timer of its own, if at all.
	CommandSweep CommandKind = "sweep"
	// CommandTend advances the compute a node is holding capacity for.
	//
	// The companion to sweep for custody: adopted work that has finished, and
	// discarded work whose cleanup is now confirmed. The node runs this on its own
	// cadence too; the command is what keeps it tied to the server's reap.
	CommandTend CommandKind = "tend"

	// CommandUpgrade asks a node to replace its own billet with a named release.
	//
	// THE NODE DOES NOT FOLLOW A CHANNEL. The control plane resolved one to an
	// immutable target when the rollout was created and persisted its digest, so
	// what travels here is an EXACT version — otherwise every node would resolve
	// the channel separately and a fleet could end up on two releases from one
	// decision.
	//
	// IT RETURNS IMMEDIATELY. A node executes commands one at a time and each
	// command's timeout starts when it is QUEUED, so an upgrade carried out inline
	// would hold the node's single slot for as long as the drain takes — which is
	// as long as the longest job. The node execs the transactional updater
	// detached and reports that it started; where the upgrade got to is read from
	// the rollout, not from this command's result.
	CommandUpgrade CommandKind = "upgrade"

	// CommandInventory asks a node what compute it is running, right now.
	//
	// THE ONE QUESTION THE LEDGER CANNOT ANSWER. A lease that has already gone
	// takes its compute out of the control plane's view — an in-memory destroy
	// obligation, or a launch whose lease was reclaimed — but the instance keeps
	// the name billet gave it, so the host's own provider still lists it.
	//
	// IT IS ASKED, NOT WAITED FOR. A node already reports its inventory on a
	// sweep, and that report is telemetry: the node lists its provider and THEN
	// posts, so a snapshot taken before a fence can arrive after it. This command
	// travels through the node's serial queue behind every launch already
	// dispatched, and its answer is recorded against a fence captured before it
	// was sent — which is what turns bounded staleness into an ordering.
	CommandInventory CommandKind = "inventory"

	// CommandReadLog asks a node for lines of a job's log it holds (VersionJobLogs), taken in
	// its turn from the queue like any command, and answered busy when the node has its limit
	// of reads running. Run
	// beside the node's loop, like a launch, so a search never waits behind a destroy.
	CommandReadLog CommandKind = "read_log"

	// CommandAttach asks a node to reach a lease's guest and dial a stream back to the plane
	// (VersionJobAttach). Run beside the node's loop, like a log read.
	CommandAttach CommandKind = "attach"

	// CommandReadUsage asks a node for what it has measured so far of a running lease
	// (VersionLiveUsage). Run beside the node's loop, like a log read, and answered busy when
	// the node has its limit of reads running.
	CommandReadUsage CommandKind = "read_usage"
)

// RegisterRequest is a node introducing itself.
//
// Every field is a CLAIM, not a fact. The server records what a node says about
// itself and validates it against its own configuration — a node cannot talk its
// way into more capacity than the operator gave it, because the ledger's limits
// come from the server's config and never from here.
type RegisterRequest struct {
	// Version is the newest wire this node speaks, and MinVersion the oldest.
	// A build from before the wire was a range sends only Version — see
	// DeclaredRange for why that must not be read as a floor of zero.
	Version    int `json:"version"`
	MinVersion int `json:"min_version"`
	// Release is the node binary's release, so an operator can see which hosts
	// are still holding an old protocol open and what to upgrade. Required from
	// VersionNodeRelease; a node below it has none and is recorded as unknown.
	Release string `json:"release"`
	// InstalledDigest is the sha256 of the signed release manifest that produced
	// this node's binary, or empty when nothing on that machine can say.
	//
	// A CLAIM ABOUT BYTES RATHER THAN ABOUT A NAME, which is the whole reason it
	// exists beside Release. The node proves the record still describes the binary
	// it is running before sending one — see internal/provenance — so an empty
	// value means "nothing here can tell", never "this is unverified".
	//
	// EMPTY IS ORDINARY. A host installed from a package, built from source, or
	// upgraded before this existed sends none, and a rollout converges such a host
	// on its version while recording that no manifest proved it.
	InstalledDigest string `json:"installed_digest,omitempty"`
	// GuestContract is the guest contract the node's build boots a Firecracker guest image
	// by (VersionGuestContract), or empty for a node that is not a Firecracker one or does
	// not say.
	GuestContract string `json:"guest_contract,omitempty"`
	// GuestDisks is what the node found of the guest-disks rules its host's udev reads
	// (VersionGuestDisks), one of config.GuestDisks's states, or empty for a node that does
	// not say.
	GuestDisks config.GuestDisks   `json:"guest_disks,omitempty"`
	Node       string              `json:"node"`
	Provider   config.ProviderKind `json:"provider"`
	// GuestOS is what this host can boot. Placement already checks it at Bind;
	// sending it lets the server refuse an obviously wrong pairing at
	// registration instead of at the first launch.
	GuestOS []config.GuestOS `json:"guest_os,omitempty"`
	// Architectures are the processor architectures this node's provider can
	// launch: the host's own for a provider that runs work on it, an EC2 node's
	// shapes' (each declared with its arch), a CodeBuild node's environment's.
	// From VersionArchitectures; empty is "reports none", which places the node
	// only for tiers that name no architecture.
	Architectures []config.Arch `json:"architectures,omitempty"`
	// MemoryGuard is what this node's memory guard holds its purchases to
	// (VersionMemoryGuard, #754), absent for a node that is not guarded.
	MemoryGuard *MemoryGuard `json:"memory_guard,omitempty"`
	// Site is where this machine is, or empty in a deployment that has one place.
	Site string `json:"site,omitempty"`
	// SiteStore is the store this node's caches use, sent from VersionSiteStore by a
	// Firecracker node that uses ebs-s3 and by no other; empty is the store its
	// provider has always used (Ceph for Firecracker, ebs-s3 for EC2). The plane
	// accepts a Firecracker node at an ebs-s3 site only on this word.
	SiteStore config.SiteStoreKind `json:"site_store,omitempty"`
	// VCPU and Memory are what this host CONTRIBUTES, which is what it detected
	// unless its own config said otherwise.
	//
	// REPORTED BY THE HOST, NOT CONFIGURED CENTRALLY, for the same reason the
	// provider is: the machine knows what it has and the person running it knows
	// what it should give, while the control plane knows neither. Required — a
	// registration carrying zero is refused, because a node that contributes
	// nothing joins the fleet, is never chosen, and produces no error to find.
	VCPU   int             `json:"vcpu"`
	Memory config.ByteSize `json:"memory"`
	// EC2Shapes are the ordered purchasable shapes of whichever REMOTE backend this
	// node runs — EC2 instance types, or CodeBuild compute types. Empty for a
	// host-backed provider, whose capacity is the machine; a remote registration
	// without them cannot back an advertisement.
	//
	// THE FIELD NAME IS HISTORICAL AND STAYS. It is the wire spelling every node in
	// the field already sends and the ledger column already stores, and renaming a
	// shipped field to tidy a name is a flag day for nothing. What matters is that
	// one validator sees every catalogue — see config.CheckRemoteShapes, which takes
	// the provider so its diagnostics name the config key the operator wrote.
	EC2Shapes []config.RemoteShape `json:"ec2_shapes,omitempty"`
	// CodeBuildFleet is the arn of the reserved-capacity fleet this node's builds
	// run on, or empty for on-demand compute.
	//
	// SENT SO THE CONTROL PLANE CAN REFUSE A SECOND NODE DRAWING ON THE SAME POOL.
	// A reserved fleet's capacity is shared, so two nodes naming one fleet each
	// advertise all of it — and that is not visible from either node's own config,
	// because neither is wrong by itself. Empty is the ordinary on-demand case and
	// carries no such claim, so nothing is refused for it.
	CodeBuildFleet string `json:"codebuild_fleet,omitempty"`
	// CodeBuildJITParameterPath and CodeBuildRegion are where a codebuild node
	// stages each build's single-use runner registration, and the region it does
	// it in.
	//
	// SENT SO THE CONTROL PLANE CAN SWEEP THE PATH. A node that dies between staging
	// a registration and removing it leaks one parameter, and only the ledger can
	// authorise deleting it: the lease terminal, closed longer ago than any build
	// could still run. The control plane holds the ledger and no node.codebuild
	// block, so the path has to arrive here. Empty for every other backend, and for
	// a codebuild node below VersionCodeBuildRegistrationPath — which is reported
	// by `billet status` as unswept, never refused.
	CodeBuildJITParameterPath string `json:"codebuild_jit_parameter_path,omitempty"`
	CodeBuildRegion           string `json:"codebuild_region,omitempty"`
	// Instances are the lease ids this host is ACTUALLY RUNNING right now, taken
	// from the provider rather than from anything the plane told it.
	//
	// PROOF THAT A CONTAINER IS GONE, which nothing else can supply. A lease
	// whose holder stopped heartbeating is quarantined rather than terminalized —
	// its capacity stays charged until the compute is confirmed destroyed —
	// and the node's sweep only fires for a container that still exists. A host
	// that rebooted has none, so without this its quarantined capacity would
	// never come back. A quarantined lease missing from this list has no
	// container by definition.
	Instances []string `json:"instances,omitempty"`
	// InventoryKnown says the list above is complete rather than absent.
	//
	// AN EMPTY LIST AND A MISSING ONE MEAN OPPOSITE THINGS. A host that is
	// genuinely running nothing must be able to free the capacity its quarantined
	// leases hold — that is the reboot case, and the main reason this exists. A
	// host whose provider could not be reached knows nothing, and treating its
	// silence as "running nothing" would free capacity for containers that are
	// still there. Only a list the node vouches for is acted on.
	InventoryKnown bool `json:"inventory_known,omitempty"`
	// Workspaces is what this node can do with workspaces, from VersionWorkspaces;
	// absent is nothing. An older plane's strict decoder refuses it, so a node sends
	// it only when its provider can do something with workspaces.
	Workspaces *WorkspaceCapability `json:"workspaces,omitempty"`
	// Deployment is the identity the node labels its compute with. Sent so the
	// server can refuse a node that belongs to a different installation rather
	// than accepting commands it will label unrecognisably.
	Deployment string `json:"deployment"`
	// Incarnation is a fresh random value for THIS node process.
	//
	// IT DISTINGUISHES A RESTART FROM A DUPLICATE, which the node name alone
	// cannot. A name is configuration and a certificate can be copied, so two
	// hosts can arrive claiming to be the same node — and once they have, the
	// control plane's answer to "whose compute is this" is a coin toss. Commands
	// go to whichever polled last, and each host's reconciliation reasons about
	// leases the other one owns.
	//
	// A restart is the benign case and looks identical at the name level: the new
	// process supersedes the old, which is gone. What separates them is whether
	// the OLD incarnation keeps talking afterwards, and that is a question only a
	// per-process value can answer.
	Incarnation string `json:"incarnation"`
	// Images are the guest images, of those the last accepted answer asked about
	// (RegisterResponse.GuestImages), this node holds a generation of that passed
	// verification for its guest contract, and ImagesKnown says the list was read
	// rather than not (VersionGuestImages, #1544). Sent only once the wire carrying
	// them was negotiated: absent is a node that has not said, never one holding none.
	Images      []string `json:"images,omitempty"`
	ImagesKnown bool     `json:"images_known,omitempty"`
}

// RegisterResponse tells a node what it needs to behave correctly.
type RegisterResponse struct {
	// Version is the NEGOTIATED version — the highest both builds speak, not
	// the control plane's own. It governs what this node may send and what it
	// may be asked to do for the life of this incarnation.
	Version int `json:"version"`
	// MinVersion and MaxVersion are the control plane's own range, so a node can
	// log the window it joined and an operator reading one node's log can see
	// how much room the rollout has left. Informational: the node acts on
	// Version. Absent from a control plane that predates the negotiated wire,
	// which is why they are not what Version is checked against.
	MinVersion int `json:"min_version,omitempty"`
	MaxVersion int `json:"max_version,omitempty"`
	// LogIndexID names the index of job logs this control plane holds, from
	// VersionJobLogs and empty where it holds none. A node ships what it holds to an id it
	// has not shipped to.
	LogIndexID string `json:"log_index_id,omitempty"`
	// Deployment is which installation answered.
	//
	// SO THE NODE CAN CHECK TOO. TLS already binds this — the node verifies the
	// server against a per-deployment CA — but a node that never looks has no way
	// to say WHICH installation it is working for, and "am I doing work for the
	// right control plane" is a question an operator asks during an incident.
	Deployment string `json:"deployment,omitempty"`
	// LeaseTTLSeconds is how long a lease survives without a heartbeat. The node
	// needs it to pick its own renewal cadence; it is NOT free to invent one,
	// because the reaper on the other side is what enforces it.
	LeaseTTLSeconds int `json:"lease_ttl_seconds"`
	// PollSeconds bounds a command long-poll, so a node and a server agree on
	// when silence means "nothing to do" rather than "the connection is dead".
	PollSeconds int `json:"poll_seconds"`
	// ImagesAccept is what the control plane's images.accept names, sorted, from
	// VersionImageAcceptance. Absent at that version means it accepts none.
	ImagesAccept []string `json:"images_accept,omitempty"`
	// MacOSVMLimit is how many macOS guests the control plane places on this node, from
	// VersionTartVerified. A pointer so zero, which runs none, is told from silence.
	MacOSVMLimit *int `json:"macos_vm_limit,omitempty"`
	// GuestImages are the guest images a tier this node could launch names by
	// `@verified`, sorted, from VersionGuestImages and only to a Firecracker node: what
	// the node says, at its next registration, whether it holds (RegisterRequest.Images,
	// #1544). Absent at that version is a catalogue naming none.
	GuestImages []string `json:"guest_images,omitempty"`
	// ListedAfter is the plane's time as it answered, from VersionInventoryDated: the marker
	// the node's next reconciliation carries back if it is the newest the process holds when it
	// begins its list.
	ListedAfter string `json:"listed_after,omitempty"`
}

// HeaderIncarnation carries the node process's identity on every request.
//
// A HEADER RATHER THAN A BODY FIELD, because it has to be on requests that have
// no body — the long poll, the lease reads — and on every one of them. The
// registration is where an incarnation is CLAIMED; this is how each later
// request proves it is still the process that claimed it.
const HeaderIncarnation = "Billet-Incarnation"

// HeaderCustodyHash is a registration's custody hash (VersionPredecessorCustody): the hex SHA-256
// of the registering process's custody secret, which the plane records on what it gives that
// process, so a later process of this host may prove a lease it left is the host's own. A header,
// so an older plane, which reads none it does not know, registers the node as it always did.
const HeaderCustodyHash = "Billet-Custody-Hash"

// HeaderChannelDial carries, on a relay channel's dial, the dialling process's own
// number for it: one more than its last dial, from 1. THE NODE NUMBERS IT, before the
// request leaves, because only the node knows which of two dials it gave up on; a
// number the plane gave as each arrived would rank a dial that was stalled on the way
// above the retry that replaced it (#511, VersionRelayChannel).
const HeaderChannelDial = "Billet-Channel-Dial"

// HeaderDestroysRunning carries, on a poll, the command ids of the destroys the
// node holds: queued or running beside its loop. The plane gives back as lost only
// a destroy this process was handed and does not name here (VersionDestroysBeside).
// Comma-separated; absent means none.
const HeaderDestroysRunning = "Billet-Destroys-Running"

// CommandTimeout is how long a control plane waits for a command's answer unless it is told otherwise. A node that
// waits on a launch it already began waits no longer: whoever asked has stopped waiting by then.
const CommandTimeout = 10 * time.Minute

// MaxDestroysRunning is the most destroys a node holds beside its loop, and so the
// most HeaderDestroysRunning names: a node at it runs the next destroy in line, and
// a plane reads no more. ONE BOUND FOR BOTH SIDES, because a destroy a node holds
// and its poll leaves out is given back as lost on every poll. Sized so the header
// stays far inside the node wire's 16 KiB header limit (128 ids of 32 hex digits
// is about 4 KiB).
const MaxDestroysRunning = 128

// Command is one instruction, delivered in answer to a long poll.
//
// ID exists so the node can report the outcome of a specific instruction and so
// a REDELIVERY is recognisable. Redelivery is expected rather than exceptional:
// a node that dies between receiving a launch and reporting it will be told
// again, and the runner's adoption path is what makes that safe.
type Command struct {
	ID   string      `json:"id"`
	Kind CommandKind `json:"kind"`

	// Lease is carried in full for a launch rather than by id.
	//
	// The node needs vCPU, memory, guest OS and provider to start anything, and
	// fetching them separately would open a window where the lease changed
	// between the command and the read. It also keeps a launch answerable from
	// one message, which is what makes redelivery idempotent.
	Lease *lease.Lease `json:"lease,omitempty"`
	Job   *Job         `json:"job,omitempty"`

	// Tier is the shape of the machine to start, carried so a node needs no tier
	// catalogue of its own.
	//
	// THE CONTROL PLANE IS THE ONE AUTHORITY ON WHAT A TIER IS. A node that read
	// its own copy needed that copy to match the server's, and nothing checked:
	// a missing tier refused the launch loudly, but a tier whose `image:` had
	// drifted ran the WRONG image with no error anywhere.
	Tier *TierSpec `json:"tier,omitempty"`

	// Golden is the runner golden a launch's runner is restored from (#939), named only to a node at
	// VersionRunnerGolden that holds a copy; none boots it cold.
	Golden *RunnerGolden `json:"golden,omitempty"`

	// BarrierID is the compute barrier an inventory command belongs to.
	//
	// ECHOED BACK so an answer cannot be attributed to a barrier it was not asked
	// under. The command id already makes each dispatch unique; this makes the
	// association legible on the wire and lets the recording transaction refuse a
	// result for a barrier a waiter has since replaced.
	BarrierID string `json:"barrier_id,omitempty"`
	// ListedAfter is, on a sweep, the plane's time as it queued the command (#1163): the node
	// lists only once the command reaches it, so its list is known to be taken after it, and the
	// node holds it as its marker (ReconcileRequest.ListedAfter) when it is newer than the one it
	// holds. An older node ignores it.
	ListedAfter string `json:"listed_after,omitempty"`
	// RequestID is what a destroy names. Destroy is by request rather than by
	// lease because it must work for compute whose lease is already gone.
	RequestID int64 `json:"request_id,omitempty"`
	// JobResult is GitHub's authoritative conclusion for a completion-triggered
	// destroy. It is empty for shutdown, sweep and other teardown paths.
	JobResult string `json:"job_result,omitempty"`
	// CacheAuthority is what the completed job's caches may publish, decided by
	// the control plane from GitHub's evidence. Absent means nothing may, which
	// is also what an older control plane sends.
	CacheAuthority *CacheAuthority `json:"cache_authority,omitempty"`

	// Upgrade is the release an upgrade command names, and the rollout that asked
	// for it.
	Upgrade *UpgradeSpec `json:"upgrade,omitempty"`

	// LogRead is what CommandReadLog asks for.
	LogRead *LogReadSpec `json:"log_read,omitempty"`

	// UsageRead is what CommandReadUsage asks for (VersionLiveUsage).
	UsageRead *UsageReadSpec `json:"usage_read,omitempty"`

	// Attach is what CommandAttach asks for.
	Attach *AttachSpec `json:"attach,omitempty"`

	// Workspace is what a workspace or golden command asks (VersionWorkspaces).
	Workspace *WorkspaceCommand `json:"workspace,omitempty"`
}

// LogValue renders a command by its id and kind alone: slog's JSON handler encodes a
// struct with encoding/json, which writes every credential a command carries (an
// attach's stream token, a workspace's repository token) as the wire does.
func (c Command) LogValue() slog.Value {
	return slog.GroupValue(slog.String("id", c.ID), slog.String("kind", string(c.Kind)))
}

// AttachSpec names a lease's guest, and the stream to carry it on: a name and a single-use token,
// which prove to the plane that a command asked for this stream.
type AttachSpec struct {
	Lease  string `json:"lease"`
	Stream string `json:"stream"`
	Token  string `json:"token"`
}

// HeaderStreamToken carries a stream's single-use token, and StreamProtocol is what a stream's
// connection upgrades to.
const (
	HeaderStreamToken = "Billet-Stream-Token"
	StreamProtocol    = "billet-stream"
)

// The most a CommandReadLog answer carries. JSON can spell a byte of text in six, and a
// line costs about 50 bytes of its own, so an answer at both bounds fits the 1 MiB body.
const (
	MaxLogReadBytes = 128 << 10
	MaxLogReadLines = 2 << 10
)

// LogLineRange is an inclusive range of a job's line numbers.
type LogLineRange struct {
	First int64 `json:"first"`
	Last  int64 `json:"last"`
}

// LogReadSpec names lines of one lease's log.
type LogReadSpec struct {
	Lease    string         `json:"lease"`
	Ranges   []LogLineRange `json:"ranges"`
	MaxBytes int            `json:"max_bytes"`
}

// LogLine is one line of a job's log. WHAT THE JOB WROTE, on the guest's clock.
type LogLine struct {
	Line     int64  `json:"line"`
	AtMillis int64  `json:"at_ms,omitempty"`
	Text     string `json:"text"`
}

// LogReadResult is a node's answer. Held false is a node that holds nothing of the lease,
// which is never no such lines; Cut says a bound stopped the read; Unreadable counts the
// chunks that could not be read back.
type LogReadResult struct {
	Held       bool      `json:"held"`
	Cut        bool      `json:"cut,omitempty"`
	Unreadable int       `json:"unreadable,omitempty"`
	Lines      []LogLine `json:"lines,omitempty"`
}

// MaxUsageReadBytes bounds a CommandReadUsage answer's encoded series. A node thins a
// longer one to fit, which keeps every total, since each column but memory is cumulative.
const MaxUsageReadBytes = 128 << 10

// UsageReadSpec names the running lease whose usage so far the plane asks for.
type UsageReadSpec struct {
	Lease string `json:"lease"`
}

// UsageReadResult is a node's answer to CommandReadUsage. Measuring false is a node that is
// not measuring the lease now (its job never ran here, has ended, or the node keeps no
// sampler), which is never a job that used nothing, and everything else is empty then.
type UsageReadResult struct {
	Measuring bool `json:"measuring"`
	// IntervalMillis is how often the node samples, and Samples how many samples it took
	// before the series was thinned to fit.
	IntervalMillis int64 `json:"interval_ms,omitempty"`
	Samples        int64 `json:"samples,omitempty"`
	// Unmeasured names the groups the node could not read so far, in the usage report's
	// words (cpu, memory, io, net, energy and others), sorted.
	Unmeasured []string `json:"unmeasured,omitempty"`
	// Series is the samples so far in the usage report's clocked encoding with each unseen
	// interval's cause (lease.UsageSeriesCodecGaps), at most MaxUsageReadBytes.
	Series []byte `json:"series,omitempty"`
}

// UpgradeSpec is one instruction to replace a node's own billet.
type UpgradeSpec struct {
	// Version is the exact release, never a channel. See CommandUpgrade.
	Version string `json:"version"`

	// ManifestSHA256 is the digest of that release's manifest, so the node
	// verifies the same bytes the control plane decided on rather than whatever a
	// channel says now.
	ManifestSHA256 string `json:"manifest_sha256"`

	// RolloutID and Generation are the fence.
	//
	// A DELAYED INSTRUCTION MUST NOT INSTALL A RELEASE THE FLEET HAS MOVED PAST.
	// Commands cross a network and are retried; without a generation a node that
	// was unreachable for an hour would come back, receive a queued instruction
	// from a rollout that has since been aborted, and take itself off to a
	// version nobody is converging on any more.
	RolloutID  string `json:"rollout_id"`
	Generation int64  `json:"generation"`
}

// RequestIDOf is the request a command concerns, wherever it is carried.
//
// A destroy names the request directly; a launch carries it inside the job. The
// two spellings exist because a destroy must work for compute whose lease is
// already gone, and asking each caller to remember which field applies is how
// one of them reads the wrong zero.
func (c Command) RequestIDOf() int64 {
	if c.Job != nil {
		return c.Job.RequestID
	}

	return c.RequestID
}

// TierSpec is everything about a tier a node needs to start an instance and to
// mint a registration for it.
//
// Only the fields the lease does not already carry. vCPU, memory, guest OS and
// the acceptable providers ride on the lease, which is the authority for them
// precisely because it was snapshotted when the reservation was made.
type TierSpec struct {
	Label string               `json:"label"`
	Image string               `json:"image"`
	Trust config.WorkloadTrust `json:"trust"`
	// Command starts the runner inside the instance. Empty means the image's
	// stock entrypoint.
	Command []string `json:"command,omitempty"`
	// Disk and SHM size the instance. Zero means the backend's default.
	Disk config.ByteSize `json:"disk,omitempty"`
	SHM  config.ByteSize `json:"shm,omitempty"`
	// RunnerGroup is part of a tier's ADDRESS: resolving a scale set without one
	// silently means "the default group", so a tier deliberately placed elsewhere
	// would have its registrations refused.
	RunnerGroup string `json:"runner_group,omitempty"`
	// Workflows is the exact workflow allowlist revalidated before a trusted
	// registration is minted.
	Workflows []string `json:"workflows,omitempty"`
	// BuildKitCacheMountLimit is the operator's ceiling for each persistent
	// BuildKit cache-mount record in this tier.
	BuildKitCacheMountLimit config.ByteSize `json:"buildkit_cache_mount_limit"`
	// Intercept enables the authenticated Actions results proxy for this tier.
	Intercept  bool               `json:"intercept,omitempty"`
	CacheScope *config.CacheScope `json:"cache_scope,omitempty"`
	// Cache is the tier's effective cache configuration, every default applied,
	// so a node needs no copy of the rules. An older control plane sends none,
	// and the node then keeps the legacy behaviour.
	Cache *config.CacheSpec `json:"cache,omitempty"`
	// Arch is the architecture the tier's jobs run on, or empty for a tier that
	// names none (ADR-022). From VersionArchitectures: an older node would ignore
	// it, so the plane sends a tier naming one only to a node that speaks it, and
	// checks again at delivery.
	Arch config.Arch `json:"arch,omitempty"`
	// Attach says the tier's guests serve a terminal, and HoldOnFailure is how long a failed
	// job's VM is kept, as the job's log says it, empty for none. From VersionJobAttach; an
	// older node ignores both and starts a guest with no terminal.
	Attach        bool   `json:"attach,omitempty"`
	HoldOnFailure string `json:"hold_on_failure,omitempty"`
	// Egress is the tier's allowlist, nil for an open tier (VersionEgress). A node
	// that cannot apply it refuses the launch.
	Egress *config.TierEgress `json:"egress,omitempty"`
	// SSH is where the job's triggering user reaches its VM, as the job's log prints it,
	// nil for a tier that does not let them (VersionSSHAttach). The plane fills it in
	// from its gateway; TierSpecOf leaves it nil.
	SSH *SSHAttachSpec `json:"ssh,omitempty"`
}

// SSHAttachSpec is the SSH gateway a job's triggering user dials, as the job's log prints
// it: the host and port, and the gateway's host key by its SHA256 fingerprint, which the
// user checks the key their client is shown against.
type SSHAttachSpec struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	HostKey string `json:"host_key"`
}

// Valid reports whether the spec is one a guest may be given: a host of a name's or an
// address's characters, a port, and an OpenSSH SHA256 fingerprint. Each lands in the
// guest's metadata and a line of its log, so nothing else is passed on.
func (s *SSHAttachSpec) Valid() bool {
	if s == nil || s.Port < 1 || s.Port > 65535 || s.Host == "" || len(s.Host) > 253 {
		return false
	}

	for _, c := range []byte(s.Host) {
		if !alphanumeric(c) && c != '.' && c != '-' && c != ':' {
			return false
		}
	}

	key, ok := strings.CutPrefix(s.HostKey, "SHA256:")
	if !ok || len(key) != 43 {
		return false
	}

	for _, c := range []byte(key) {
		if !alphanumeric(c) && c != '+' && c != '/' {
			return false
		}
	}

	return true
}

// alphanumeric reports whether c is an ASCII letter or digit.
func alphanumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// TierSpecOf renders the parts of a tier that travel to the selected provider's
// node. The selection happens before this shape crosses the wire, so nodes do not
// need a second copy of the catalogue or its other backends' image names.
func TierSpecOf(t config.Tier, provider config.ProviderKind) *TierSpec {
	return &TierSpec{
		Label:       t.Label,
		Image:       t.ImageFor(provider),
		Trust:       t.Trust.Effective(),
		Command:     t.RunnerCommandFor(provider),
		Disk:        t.Disk,
		SHM:         t.SHM,
		RunnerGroup: t.RunnerGroup,
		Workflows:   slices.Clone(t.Workflows),
		Intercept:   t.Intercept,
		CacheScope:  t.CacheScope,
		Cache:       new(t.EffectiveCache()),
		Arch:        t.Arch,
		Attach:      t.Attachable(),
		HoldOnFailure: func() string {
			if d := t.HoldDuration(); d > 0 {
				return d.String()
			}

			return ""
		}(),
		Egress: t.EgressOf(),
		BuildKitCacheMountLimit: func() config.ByteSize {
			if t.BuildKitCacheMountLimit > 0 {
				return t.BuildKitCacheMountLimit
			}

			return config.DefaultBuildKitCacheMountLimit
		}(),
	}
}

// EnrollRequest asks to join a deployment.
//
// UNAUTHENTICATED BY DESIGN: a machine that has never been enrolled has no
// certificate to authenticate with. What makes it safe is that asking grants
// nothing — the request sits as `pending` until an operator compares its
// fingerprint against what the node printed and approves it.
type EnrollRequest struct {
	Node   string `json:"node"`
	CSRPEM string `json:"csr_pem"`
	// JoinToken is a short-lived credential from `billet ca token`.
	//
	// It admits nothing on its own — the request still waits for an operator to
	// compare fingerprints — but without one this endpoint is open to anyone who
	// can reach the port, who could then fill the pending list or take a name
	// before the machine that should have it.
	JoinToken string `json:"join_token"`
	// IdentityDocument and IdentitySignature are what the host's platform signed about
	// it (an EC2 instance identity document and its base64 signature), which a pool
	// host sends so its order's source can vouch for it (ADR-030). Sent only by a pool
	// host, whose control plane runs the pool and so decodes them; an older plane's
	// strict decoder refuses a request carrying them (VersionPoolJoin).
	IdentityDocument  string `json:"identity_document,omitempty"`
	IdentitySignature string `json:"identity_signature,omitempty"`
}

// EnrollResponse is the decision, or that there is not one yet.
type EnrollResponse struct {
	// State is pending, approved or denied.
	State string `json:"state"`
	// Fingerprint is what an operator has to compare, echoed so the node can
	// print the same value the server will show.
	Fingerprint string `json:"fingerprint"`
	// CertPEM and CAPEM are set once approved.
	CertPEM string `json:"cert_pem,omitempty"`
	CAPEM   string `json:"ca_pem,omitempty"`
}

// CAResponse is the authority a node verifies the control plane against.
//
// SERVED UNAUTHENTICATED, and that is not a leak: a CA certificate is public by
// construction — every node already has it and every TLS handshake presents the
// chain. What matters is that the node checks the FINGERPRINT it was given out
// of band before trusting what this returns.
type CAResponse struct {
	CAPEM       string `json:"ca_pem"`
	Fingerprint string `json:"fingerprint"`
	Deployment  string `json:"deployment"`
}

// WithdrawRequest is a node saying it will not poll again.
//
// EMPTY, AND STILL A BODY. The node is named by its certificate and the path,
// and the process by HeaderIncarnation, exactly as on every other request; what
// the message carries is the intent, and sending `{}` keeps it decodable by the
// plane's strict decoder while leaving room for a field a later version needs.
//
// WHAT IT AUTHORISES IS NARROW. A withdrawal removes the host from PLACEMENT and
// nothing else: it releases no lease, marks no disruption, proves nothing to a
// compute barrier and does not decommission the host. It is accepted only from
// the process currently registered under the name — a superseded incarnation
// withdrawing would take its replacement out of the fleet — and it is fenced in
// the ledger on both the registration epoch and that incarnation.
type WithdrawRequest struct{}

// RenewRequest asks the control plane to sign a new certificate for the node
// that is already authenticated on this connection.
//
// A CSR RATHER THAN A REQUEST FOR A BUNDLE, so the private key never crosses the
// wire: the node generates the key, keeps it, and asks only for a signature.
type RenewRequest struct {
	CSRPEM string `json:"csr_pem"`
}

// RenewResponse is the signed certificate and the authority that signed it.
//
// The CA travels too, because a node that renews across a CA rotation needs the
// new authority to keep verifying the control plane it is talking to.
type RenewResponse struct {
	CertPEM string `json:"cert_pem"`
	CAPEM   string `json:"ca_pem"`
}

// CacheAuthority is the wire's shape of what a job's caches may do.
//
// Its own type rather than the server's, so the wire keeps a stable shape
// whatever the server's struct grows. The zero value authorises nothing.
type CacheAuthority struct {
	LeaseID        string `json:"lease_id"`
	JobID          string `json:"job_id"`
	RunID          int64  `json:"run_id"`
	Owner          string `json:"owner"`
	Repository     string `json:"repository"`
	Event          string `json:"event"`
	Ref            string `json:"ref,omitempty"`
	BaseRef        string `json:"base_ref,omitempty"`
	DefaultRef     string `json:"default_ref,omitempty"`
	Proven         bool   `json:"proven"`
	WriteOwnRef    bool   `json:"write_own_ref"`
	PublishDefault bool   `json:"publish_default"`
	// Provisional is VersionCacheRunHint's: an answer for reads only, given before
	// the job was bound, to a node that named its job's run. A plane below it
	// never sends one, and a node below it never names a run to be given one.
	Provisional bool `json:"provisional,omitempty"`
	// NoPullRequest is VersionNoPullRequest's: an unproven answer that is definite
	// the job's run is no pull request of the repository's. A plane below it never
	// sends one, so its node waits past every unproven answer; a node below it ignores
	// it, and is given no ref-scoped tier's job.
	NoPullRequest bool `json:"no_pull_request,omitempty"`
}

// CacheAuthorityRunParam is the cache-authority request's query parameter that
// names the run the job's own Actions token names (VersionCacheRunHint). It is a
// hint, never trusted: the plane proves the job from GitHub's record of that run.
const CacheAuthorityRunParam = "run"

// CacheAuthorityResponse answers a node asking what one of its leases' job may
// do with a cache, while the job runs.
type CacheAuthorityResponse struct {
	Authority CacheAuthority `json:"authority"`
}

// ClosedPullRequestsResponse is which of a repository's pull requests GitHub listed as closed
// (#1733), as of when it was asked, and whether the list reached the window the plane reads; a
// node retires only the caches of these, and only those last used before AsOf.
type ClosedPullRequestsResponse struct {
	Numbers []int64   `json:"numbers"`
	AsOf    time.Time `json:"as_of"`
	Whole   bool      `json:"whole"`
}

// ClosedPullRequestsOwnerParam and ClosedPullRequestsRepositoryParam are the closed pull
// requests request's query parameters: the repository a tier caches for by proof.
const (
	ClosedPullRequestsOwnerParam      = "owner"
	ClosedPullRequestsRepositoryParam = "repository"
)

// CachePolicyResponse is the control plane's current interception decision.
type CachePolicyResponse struct {
	Allowed bool `json:"allowed"`
}

// Job is the scale-set assignment a launch is for.
//
// Declared here rather than reusing internal/server's so the wire has its own
// stable shape: the server's struct is free to grow fields that are nobody
// else's business, and a protocol that silently follows an internal type is one
// refactor away from a breaking change nobody noticed.
type Job struct {
	RequestID   int64  `json:"request_id"`
	RunID       int64  `json:"run_id"`
	Event       string `json:"event"`
	Owner       string `json:"owner"`
	Repository  string `json:"repository"`
	WorkflowRef string `json:"workflow_ref"`
	// JobID is GitHub's workflow-job id, empty for a pooled runner launched
	// before GitHub chose its job. See VersionJobUsage.
	JobID string `json:"job_id,omitempty"`
}

// CommandResult reports what happened.
//
// Error is a STRING because it crosses a process boundary: the node's error
// values mean nothing on the other side, and the server's only sane responses
// are to log it and release the lease. Anything the server must branch on gets
// its own field rather than being matched out of prose.
type CommandResult struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`

	// Start is how a launch's runner started (#939), sent only at VersionRunnerGolden: an older
	// plane's strict decoder refuses it.
	Start *StartReport `json:"start,omitempty"`

	// Custody says the node MAY have started something and is keeping the lease.
	//
	// Its own field because the server branches on it and must not read it out of
	// the prose above. In-process this is dispatch.ErrCustody, and the difference it
	// makes is total: a clean failure releases the lease, while custody means the
	// node has taken the lease into its own janitor, is still heartbeating it, and
	// will release it once the compute is confirmed gone. Releasing as well would
	// re-advertise capacity that a container may still be using.
	//
	// A LOST RESULT MEANS CUSTODY TOO. If the node dies between launching and
	// reporting, the server learns nothing — and "nothing" is indistinguishable
	// from "it started". The ambiguity resolves the same way it does in-process:
	// assume something is running, keep the lease, and let the node's recovery
	// adopt it. The opposite default releases capacity that is genuinely in use.
	Custody bool `json:"custody,omitempty"`

	// Draining says a launch was refused because the node is draining: nothing
	// started, and no launch will until the process registers again. Sent only
	// on a wire at or above VersionNodeDraining.
	Draining bool `json:"draining,omitempty"`

	// BarrierID echoes the inventory command's barrier, and Instances is what the
	// host's provider actually holds.
	//
	// OK CARRIES WHETHER THE LIST MEANS ANYTHING, and there is deliberately no
	// second flag beside it. An empty list with OK is "I looked and found
	// nothing"; anything else is "I could not tell", which resets the run. A
	// separate `known` bool would be two ways to spell those and one of them
	// would eventually be read as the other — the mistake RegisterRequest.
	// InventoryKnown exists to prevent, not to be copied.
	BarrierID string   `json:"barrier_id,omitempty"`
	Instances []string `json:"instances,omitempty"`

	// Log is CommandReadLog's answer.
	Log *LogReadResult `json:"log,omitempty"`

	// Usage is CommandReadUsage's answer (VersionLiveUsage).
	Usage *UsageReadResult `json:"usage,omitempty"`

	// Workspace is a workspace or golden command's answer (VersionWorkspaces).
	Workspace *WorkspaceResult `json:"workspace,omitempty"`
}

// UpgradeClaimRequest is a node's report of its host's upgrade claim
// (VersionUpgradeClaim): internal/upgradeclaim's words in the wire's own shape, so
// the wire keeps its encoding whatever that package grows.
type UpgradeClaimRequest struct {
	State       string `json:"state"`
	Kind        string `json:"kind,omitempty"`
	Dir         string `json:"dir,omitempty"`
	Step        string `json:"step,omitempty"`
	Failure     string `json:"failure,omitempty"`
	RolloutID   string `json:"rollout_id,omitempty"`
	FromVersion string `json:"from_version,omitempty"`
	ToVersion   string `json:"to_version,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// Answers is the plane's question this claim was read after the node had
	// (VersionClaimQuestion), empty where it was asked none.
	Answers string `json:"answers,omitempty"`
}

// UpgradeClaimResponse is the plane's answer to a report where it asks something
// (VersionClaimQuestion); with nothing to ask it answers no body.
type UpgradeClaimResponse struct {
	// Question is to be carried by a claim read after this is received, never by one
	// already read.
	Question string `json:"question,omitempty"`
}

// MemoryGuard is a node's memory guard as its registration states it (#754).
type MemoryGuard struct {
	MinAvailableBytes int64   `json:"min_available_bytes"`
	MaxFullPressure   float64 `json:"max_full_pressure"`
}

// MemoryReportRequest is one reading of a guarded node's host memory
// (VersionMemoryGuard): the kernel's MemAvailable, its memory `full avg10` in
// percent, and the leases whose guests it had running. The plane stamps it with its
// own clock when it arrives.
type MemoryReportRequest struct {
	AvailableBytes int64   `json:"available_bytes"`
	FullPressure   float64 `json:"full_pressure"`
	// RunningLeases are the leases whose guests the node launched and had running when
	// it measured, snapshotted before MemAvailable: the open charges the reading
	// includes whole. Every other charge on the host counts against it.
	RunningLeases []string `json:"running_leases,omitempty"`
	// AdoptedMemory is, by lease, the bytes each guest the node adopted and proved
	// running held throughout (VersionAdoptedMemory): THE LESSER OF WHAT IT HELD JUST
	// BEFORE AND JUST AFTER MemAvailable was read, since either alone credits what a guest
	// gave back or took in between. So much of the lease's charge the reading includes,
	// and the rest counts against it.
	AdoptedMemory map[string]int64 `json:"adopted_memory,omitempty"`
}

// MaxRunningLeases bounds a memory report's running leases, and its adopted ones: far
// past what one host runs at once.
const MaxRunningLeases = 4096
