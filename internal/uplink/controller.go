// Package uplink keeps a host's own traffic from filling the queue of the
// internet line it shares with the rest of its site.
//
// A fleet pulls images and caches in bursts at whatever the line carries, and a
// residential or office gateway holds one queue for everybody behind it: while
// the fleet fills it, a call stutters and a game lags (the shared-uplink record).
// The host cannot see the gateway's queue, but it can see what the queue does to
// a few public reflectors' answers. The controller here shapes the host's own
// egress and ingress with CAKE, and moves each rate from three observations: how
// far the round trip to the reflectors has risen above its idle baseline, how
// many of their answers the line lost, and how much the host is moving in that
// direction.
//
// The approach and most thresholds follow cake-autorate
// (github.com/lynxthecat/cake-autorate), which has tuned them on routers for
// years; no code is taken from it. Three things differ on purpose. Nothing about
// the line has to be configured: cake-autorate needs a minimum, base and maximum
// rate per direction, while this starts each direction low, climbs while the
// line stays clear, and learns the line by cutting to below what was flowing
// when the queue rose or the line dropped. The delay that counts as a queue is
// 15 ms, not 30, because a residential line measured 7 ms idle and 22 to 29 ms
// full: at 30 the lag a game felt would never have been seen.
//
// And loss is a signal of its own. cake-autorate detects bufferbloat from delay
// alone and treats a reflector's missing answers as the reflector misbehaving
// (an answer later than a second is an offence, three offences in a minute
// rotate the reflector out). That fits a gateway that queues. A gateway that
// drops rather than queues barely moves the round trip as the line fills, and
// loses packets instead: on one 500 Mbit/s site a host moving 378 Mbit/s down
// and 180 up gave every device there 2.5% loss, and on another day the round
// trip rose only about 11 ms while the host sent up to 888 Mbit/s and a laptop
// behind the same gateway lost its connections (the shared-uplink record).
// Delay-based transports answer loss as well as delay: LEDBAT (RFC 6817) backs
// off on loss as TCP does, and BBRv2 takes loss above 2% in a round trip as the
// line's limit. Three probes a round cannot resolve a rate like 2% in a few
// seconds, so the rule is stated in reflectors and rounds, chosen so one broken
// reflector and one stray drop are never enough: the line is dropping when at
// least LossRounds of the last Window rounds lost a probe, the reflectors that
// went unanswered in them are a strict majority of those counted, and this
// round lost one too. Simulated with three reflectors and independent losses,
// 10% probe loss is seen in about 5 s on average, 5% in about 13 s and 2.5% in
// about 40 s; a background loss of 0.1% sets it off by chance about once in
// five hours (0.5%, about every eleven minutes), and even then it cuts only a
// direction busy with traffic of its own. A loss cut is the deepest one,
// DeepCut, as TCP's halving and BBR's 0.7 are: a dropping line says the queue
// has already overflowed, and gives no measure of by how much.
//
// BUT ONLY WHAT THIS HOST CAUSES IS CUT FOR (account.go). An access line drops
// and spikes on its own: on the reference node a round lost a probe as often
// with the host quiet as busy, and in one hour each of its five cuts followed a
// one-second loss or spike at the provider's first hops that a Mac behind the
// same gateway saw too, while the node moved a third of its line (2026-12-08).
// So each direction counts how often a loss, and a delay, showed in the rounds
// the host was quiet in, those it probed past its line in, and its other busy
// ones; a signal shown in rounds like this one less than Correlation times as
// often as in quiet ones is the line's own, and withheld, but only while it
// is no longer than a blip (Params.Blip) and has not recurred (Params.Recur):
// anything that lasts, or comes back seconds later, is cut for, since a line
// that shrank, a neighbour sharing it or a gentle overrun lasts as long as the
// traffic does. Too few quiet rounds to tell is the shaper as it
// was: the signal cuts.
//
// A round whose delay was not measured, because most of the reflectors went
// unanswered, is never read as the reflectors' delay: it counts as neither
// delayed nor clear by them, so it never raises a rate and cuts only by the loss
// rule or a confirmed gateway stall. A round that counted no reflector at all is
// a could-not-tell, and neither cuts nor raises.
//
// The default route's gateway is asked each round too, against a baseline of
// its own, because a host beside the reference node saw its gateway stall (1.6
// ms to spikes of 128 ms) while the round trip to the reflectors rose about 11
// ms (2026-10-14). Its rise past Bloat confirmed by another high reading at
// most four rounds before it (readGateway), a reply slipped between them or
// not, though a quiet pair between ends the stall, makes a round delayed for a
// cut as the reflectors' does, so its stall cuts as their delay would, save a
// lone spike; with no reply read between them, the pair covers at most one
// earlier round too, the nearest that counted a reflector, its first reading's
// included, so a gateway answering one probe in three still cuts and three high
// readings in a row cut on the third; but never more, so two pings alone never
// do. One high reading keeps an episode from ending and a rate from rising, and
// a quiet reading clears a stall unless a high one stands just before it, one
// reply slipping through. All of it only in a round that counted a reflector,
// and while the gateway stalls a round it gave no reading in is not clear. A
// cut's effect is judged on two readings too, and on the reflectors' loss only
// when the line was dropping at the cut. Its unanswered probes are never loss,
// because a gateway answers ICMP when it has the time (the reference node's
// went unanswered about 2% of the time with the line quiet, 2026-10-16), and
// read as loss they would cut a busy host on every miss.
//
// A rate near the interface's speed is not a signal. The shaper cannot tell a
// line as fast as the interface, where such a rule would throttle a healthy host
// for good, from a slower one, where a gateway that drops shows as loss to the
// reflectors, which the loss rule reads. What a configured ceiling once stood in
// for is where the line was last found full, each direction's Limit: what it
// was moving at its last cut, or what a probe past it has carried since. A rate
// climbs back to near it quickly, probes one step past it at a time, and falls
// back to it when the probe did not carry more; near it or with none found it
// rises only while CAKE is what holds the traffic back. So a gateway that drops
// before its round trip rises is overrun by one probe for the seconds the loss
// rule takes to see it, now and then, rather than at every climb, and a burst
// meets the line the host found rather than a rate it climbed to while another
// burst filled CAKE; and a run with nothing learned starts low (Params.Start),
// never at the interface's speed, which on 2026-10-14 let a node send 888
// Mbit/s into a 500 Mbit/s line. A ceiling (MaxUp, MaxDown) remains for an operator who
// wants one, and nothing needs it.
//
// And what a run learned outlives it: the rates CAKE was last set to, and each
// direction's Limit, are kept under the unit's state directory, and the next run
// starts from them as they were (learned.go), where every restart, and so every
// upgrade, used to start at the ceiling again.
package uplink

import "time"

// Params are the controller's thresholds. The zero value is not usable; start
// from DefaultParams.
type Params struct {
	// Bloat is how far above its baseline the round trip must rise for a sample
	// to count as delayed.
	Bloat time.Duration
	// Severe is the delay at which a cut is deepest; between Bloat and Severe
	// the cut grows from GentleCut to DeepCut.
	Severe time.Duration
	// Window and Detect: the queue is taken to be full when at least Detect of
	// the last Window rounds came back delayed, so one slow answer changes
	// nothing; a round with no measured delay is not a delayed one.
	Window, Detect int
	// LossRounds is how many of the last Window rounds must have lost a probe,
	// from a strict majority of the reflectors between them, for the line to be
	// taken as dropping: one round's blip, or one reflector that stopped
	// answering, is never enough.
	LossRounds int
	// GentleCut and DeepCut are the fractions a busy direction is cut to, at a
	// delay of Bloat and of Severe and beyond; a cut on loss, and one after a cut
	// that did not shorten the queue, is DeepCut.
	GentleCut, DeepCut float64
	// Busy is the share of a direction's recent peak it must be moving to be
	// blamed for a full queue: a delay that rises while the host is quiet is
	// somebody else's traffic, and cutting the host's rate would help nobody.
	Busy float64
	// MinBlame is the least a direction must be moving, in Mbit/s, to be blamed
	// at all. A host carrying a trickle beside somebody else's stream is its own
	// recent peak, and without a floor on the blame it would be cut for a queue
	// it did not fill; nothing is cut below Floor, so a direction moving less
	// than that could gain nothing from a cut, while one just above it, a
	// saturated upload on a slow line, still can.
	MinBlame float64
	// Futile is how many cuts in a row may leave the delay and the loss no
	// lower before a direction stops being cut until the queue clears: a cut
	// that does not shorten the queue says the queue is not this host's.
	Futile int
	// Cooldown is the least time between two cuts in one direction, so the
	// queue a cut is meant to drain has the chance to drain before the next.
	Cooldown time.Duration
	// Full is the share of the current rate a direction must be moving, with no
	// full queue, before its rate is raised: a rate is only probed upward while
	// it is what holds the traffic back.
	Full float64
	// Raise is the factor a full direction's rate grows by each step, below
	// Near of the line it found.
	Raise float64
	// Start is the rate, in Mbit/s, a direction a run has learned nothing for
	// starts at, under its ceiling: low enough that a host never comes up
	// filling the line it shares, and climbed from at Raise.
	Start float64
	// Near is the share of a direction's Limit from which its rate is probed
	// upward slowly: ProbeRaise at most once every ProbeEvery.
	Near float64
	// ProbeFull is the share of the current rate a direction must be moving
	// for a raise where the line has not been found or is near: CAKE is then
	// what holds the traffic back, and a rate the line itself stops short of
	// is never raised further.
	ProbeFull float64
	// ProbeRaise and ProbeEvery are how a rate near its Limit grows, to one
	// ProbeRaise above the Limit at most, and how long a probe above it has to
	// carry more before it falls back, and the least wait between two probes,
	// doubled for each that carried nothing (probeWait): ProbeRaise at least
	// the two percent a rise must reach to be applied (worthApplying), so what
	// ProbeFull compares what flows with is what CAKE holds, never a raise it
	// was not given.
	ProbeRaise float64
	ProbeEvery time.Duration
	// PeakWindow is how long a direction's peak throughput is remembered.
	PeakWindow time.Duration
	// Correlation, AccountHalfLife, QuietNeed and QuietHits decide whether a
	// signal is this host's (account.caused): it is, and cuts, unless it showed
	// in rounds like this one less than Correlation times as often as in the
	// rounds the host was quiet in, over a record that halves every
	// AccountHalfLife of rounds, once it holds QuietNeed of quiet rounds and
	// QuietHits of them that showed it. Short of that it cannot tell, and cuts as
	// it always did.
	Correlation     float64
	AccountHalfLife time.Duration
	QuietNeed       time.Duration
	QuietHits       float64
	// Blip is the longest a signal the accounts call the line's own is withheld
	// for, its first showing to its last: an access line's own losses and spikes
	// lasted a second, and anything longer is cut for whatever they say. Recur is
	// how soon after one withheld a second blip of the same signal is no blip but
	// the same overrun come back: an overrun into a gateway that drops loses in
	// bursts a few seconds apart, each as short as a blip, where the reference
	// line's own blips were minutes apart (2026-12-08).
	Blip, Recur time.Duration
	// Standing is whether a rise that lasts is read once the host is quiet
	// (standing.go); without it every rise is this host's queue.
	Standing bool
}

// DefaultParams are cake-autorate's defaults where they carry over (a window
// of 6 with 3 delayed, cuts from 0.99 to 0.75 reaching the deepest at 60 ms, a
// high-load share of 0.75, a raise of 1.04), with the threshold a residential
// line calls for and the loss rule the package comment explains. The cooldown
// is longer than the two seconds throughput is measured over, so a cut is never
// judged on traffic from before it.
func DefaultParams() Params {
	return Params{
		Bloat:      15 * time.Millisecond,
		Severe:     60 * time.Millisecond,
		Window:     6,
		Detect:     3,
		LossRounds: 2,
		GentleCut:  0.99,
		DeepCut:    0.75,
		Busy:       0.5,
		MinBlame:   Floor,
		Futile:     2,
		Cooldown:   3 * time.Second,
		Full:       0.75,
		Raise:      1.04,
		Start:      25,
		Near:       0.9,
		ProbeFull:  0.9,
		ProbeRaise: 1.02,
		ProbeEvery: 10 * time.Second,
		PeakWindow: time.Minute,

		Correlation:     2,
		AccountHalfLife: 6 * time.Hour,
		QuietNeed:       30 * time.Minute,
		QuietHits:       10,
		Blip:            time.Second,
		Recur:           30 * time.Second,
		Standing:        true,
	}
}

// Floor is the lowest rate either direction is ever cut to, in Mbit/s, so a
// misread delay can slow the host but never cut it off.
const Floor = 10.0

// foundShare is the least share of its rate a direction must be moving at a
// cut for what it moves to be taken as the line: half, well under the three
// quarters a direction filling the line moves at the least (Full), so a line
// that has slowed under a high rate is still found, while one moving a little
// of a high rate is not.
const foundShare = 0.5

// ackShare is the least share of the other direction's throughput a direction
// must be moving at a cut for what it moves to be taken as the line. The
// acknowledgements a download draws are about 2 to 3% of it, and a cut leaves
// an upload carrying only them with a rate they fill, so no share of its own
// rate tells them from a full upload; an upload filling its own 50 Mbit/s
// beside a 600 Mbit/s download on a cable line is 8% of it. Under a twentieth
// (a 1000/35 line) nothing tells them apart beside a busy download, so such an
// upload's line is found while the download is quiet, and kept.
const ackShare = 0.05

// lossShare is the least share of its line a direction must be moving to be
// cut on anything but a queue the reflectors confirm by themselves (their
// delay past Bloat in Detect of the window's rounds, this one included): on a
// loss, a gateway stall, or a rise not yet confirmed. Of its rate, or of the
// line it found when that is lower.
// Busy is judged against the direction's own last minute, which after a quiet
// minute is the trickle itself, so a loss somebody else caused cut a direction
// moving 19 Mbit/s under a 905 Mbit/s rate and a line found at 602, and
// another moving 18 under about 600, each to about 14 (#592): 3% of the line,
// which a tenth refuses with room to spare. A gateway's stall beside such a loss
// is no more the trickle's doing. A queue the reflectors confirm is cut for as
// before, by its own evidence, which also covers a line that queues.
//
// WHAT A TENTH GIVES UP, all on a line that drops rather than queues and stands
// under a tenth of the rate: one that shrank since the last climb, one under a
// rate that LAN traffic raised with no line found yet (the interface's counters
// and CAKE's ingress carry both), and traffic that overruns it in bursts too
// short to reach a tenth of the line over the two-second window, which no
// average of the counters tells from a trickle. Their loss cuts nothing until
// the rate comes down.
const lossShare = 0.1

// improvement is the least a cut must shorten the queue by to count as having
// helped, when a tenth of the delay is less.
const improvement = 2 * time.Millisecond

// Cause is what a step's cut was taken on.
type Cause int

const (
	// CauseNone is a step that cut nothing.
	CauseNone Cause = iota
	// CauseDelay is a cut on a measured delay.
	CauseDelay
	// CauseLoss is a cut on probes the line lost.
	CauseLoss
	// CauseDelayAndLoss is a cut on both at once.
	CauseDelayAndLoss
)

// with is c and o together: a delay and a loss are both.
func (c Cause) with(o Cause) Cause {
	delay := c == CauseDelay || c == CauseDelayAndLoss || o == CauseDelay || o == CauseDelayAndLoss
	loss := c == CauseLoss || c == CauseDelayAndLoss || o == CauseLoss || o == CauseDelayAndLoss

	return causeOf(delay, loss)
}

// causeOf is the cause of a cut on delay, loss or both.
func causeOf(delay, loss bool) Cause {
	switch {
	case delay && loss:
		return CauseDelayAndLoss
	case loss:
		return CauseLoss
	case delay:
		return CauseDelay
	}

	return CauseNone
}

func (c Cause) String() string {
	switch c {
	case CauseDelay:
		return "delay"
	case CauseLoss:
		return "loss"
	case CauseDelayAndLoss:
		return "delay and loss"
	}

	return "none"
}

// Direction is one direction's shaper.
type Direction struct {
	// Max is the rate the shaper never exceeds: the interface's own speed, at
	// which CAKE holds nothing back, or the ceiling configured below it.
	Max float64
	// Capped is whether Max is a configured ceiling, which a line may be expected to
	// reach, rather than the interface's speed; low is since when the Limit has stood
	// far under what it may be expected to (noteLow).
	Capped bool
	low    time.Time
	// Rate is the rate CAKE is set to now, in Mbit/s.
	Rate float64
	// Limit is what this direction was moving, in Mbit/s, when its last cut was
	// taken, or what a probe past it has carried since (settle): the line as
	// last found, zero until a cut finds it.
	Limit float64

	peak      float64
	peakAt    time.Time
	lastCut   time.Time
	cutSince  bool
	lastRaise time.Time
	// uncarried is how many probes past the line in a row fell back with
	// nothing more carried, each doubling the wait before the next (probeWait).
	uncarried int
	// dwell is what the probe past the line now has shown (settle).
	dwell dwell
	// episode is whether a cut has been taken since the queue last cleared;
	// cutReflectors, cutGateway and cutTally are that cut's evidence, which the
	// next cut in the same episode must improve on.
	episode       bool
	cutReflectors measured
	cutGateway    measured
	// cutBaselines and cutGatewayBase are the baselines the two were measured
	// against, which the next cut's readings are judged against too.
	cutBaselines   map[string]time.Duration
	cutGatewayBase time.Duration
	cutTally       tally
	futile         int
	// loss and delay are how often each signal showed while this direction filled
	// its line and while it was quiet (account), which says whether it is this
	// host's to cut for; lastCause is what this direction's last cut was taken on.
	loss, delay account
	lastCause   Cause
	// withheld is what this direction's step would have cut on but for the
	// accounts: a signal no longer than a blip, shown in rounds like this one
	// less than Correlation times as often as while the host is quiet. band is
	// this round's, which its signal is judged against.
	withheld Cause
	band     band
	// lossWithheld and delayWithheld are when this direction last withheld each
	// signal, which a blip of it within Recur, past the one withheld, is not.
	lossWithheld, delayWithheld time.Time
	// drift is the Limit's way back after a rise nobody could read (standing.go).
	drift drift
	// opened is the rate it held before the first cut of the episode under way, or now.
	opened float64
}

// measured is one source's delay at a cut, and whether that source measured
// it.
type measured struct {
	delay time.Duration
	known bool
}

// shorter is whether now is shorter than then by a margin, both measured: at
// least improvement, and at least one part in share of the delay then.
func (now measured) shorter(then measured, share time.Duration) bool {
	return now.known && then.known && now.delay <= then.delay-max(improvement, then.delay/share)
}

// The shares of a delay a cut must take off to have helped: a tenth of the
// reflectors' median, and a fifth of the gateway's, whose one ping a round
// wanders more (a steady 60 ms stall read 50 to 70 ms).
const (
	reflectorsShare = 10
	gatewayShare    = 5
)

// NewDirection starts a direction at its ceiling; a run starts it at
// Params.Start instead (newRunController).
func NewDirection(maxMbit float64) Direction {
	if maxMbit < Floor {
		maxMbit = Floor
	}

	return Direction{Max: maxMbit, Rate: maxMbit}
}

// Observation is what one step saw.
type Observation struct {
	At time.Time
	// Interval is how long the byte counts below cover.
	Interval time.Duration
	// SentBits and ReceivedBits are what the interface moved in Interval.
	SentBits, ReceivedBits uint64
	// Sample is what the round's probes said. A delay that is not known counts
	// as neither delayed nor clear, and a round with no probes measured
	// nothing.
	Sample
	// Gateway is what the round's probe of the first hop said: its rise above
	// its own baseline when it answered. Its loss is never read, because many
	// gateways answer ICMP only when they have the time.
	Gateway Sample
	// Router is the same of the provider's first router, at RouterAddr, empty when
	// none has answered. It never cuts, raises or counts as loss: it says only what a
	// rise that lasts is (standing.go).
	Router     Sample
	RouterAddr string
}

// gatewayRoundTrip is what the gateway's answer measured, against no baseline. A
// sample that names none stands above a baseline of nothing.
func (o Observation) gatewayRoundTrip() time.Duration {
	for _, rtt := range o.Gateway.RoundTrips {
		return rtt
	}

	return o.Gateway.Delay
}

// gatewayCounts reports whether the gateway's rise is evidence this round: it
// answered, and the round counted a reflector. A round that counted none is a
// could-not-tell that neither cuts nor raises, gateway or not, so a line whose
// far end has gone quiet is never shaped by its first hop alone.
func (o Observation) gatewayCounts() bool {
	return o.Gateway.DelayKnown && len(o.Probes) > 0
}

// gatewayUnmeasured reports whether a gateway being counted (it has a baseline
// and has not gone silent) gave no rise this round. While it stalls, such a
// round is not clear: a stalled gateway that misses a few probes has not
// cleared, and a round that cannot tell must neither end an episode nor raise a
// rate. One whose stall a quiet reading has cleared holds nothing up, so a
// gateway that answers only some of its probes slows no raise.
func (o Observation) gatewayUnmeasured() bool {
	return len(o.Gateway.Probes) > 0 && !o.Gateway.DelayKnown
}

// gatewayPairRounds is how many rounds apart two of the gateway's readings may
// be and still pair: four, two seconds at Tick, so a gateway that answers ICMP
// once a second, never two rounds in a row, still confirms a stall. Counted in
// rounds, not time: a round's time is taken once its probes are in, up to 400
// ms after its tick, so readings four rounds apart are 1.6 to 2.4 s apart.
const gatewayPairRounds = 4

// gatewayRound is what one round's gateway reading says, beside the one before.
type gatewayRound struct {
	// high is a counted reading over Bloat, and quiet one at or under it; a
	// round may be neither, when the gateway gave no counted reading.
	high, quiet bool
	// confirmed is a high reading with another high one at most
	// gatewayPairRounds before it, a reply slipped between them or not, though a
	// quiet pair between ends the stall: a stall, not one ping's spike. rise is
	// the lesser of the two, the stall both reached. spans is how many rounds
	// before this one the stall covers, the first reading's included, when the
	// gateway gave no counted reading between the two.
	confirmed bool
	rise      time.Duration
	spans     int
	// calm is a quiet reading whose last counted reading, at most
	// gatewayPairRounds before it, was quiet too: the stall gone. slipped is
	// a quiet one whose last, as near, was high: one reply slipped through a
	// stall, which has not cleared.
	calm    bool
	slipped bool
	// roundTrip is what the pair measured, the lesser of a confirmed stall's two
	// round trips and the greater of a calm pair's, against no baseline: the two
	// may have been read against different ones.
	roundTrip time.Duration
}

// reflectorsDelayed is whether the reflectors measured a delay past Bloat.
func (o Observation) reflectorsDelayed(bloat time.Duration) bool {
	return o.DelayKnown && o.Delay > bloat
}

// queue is the deepest queue the round measured, the reflectors' delay or the
// gateway's confirmed rise, and whether it measured either.
func (o Observation) queue(g gatewayRound) (time.Duration, bool) {
	delay, known := o.Delay, o.DelayKnown

	if g.confirmed && (!known || g.rise > delay) {
		delay, known = g.rise, true
	}

	return delay, known
}

// Controller decides both directions' rates.
type Controller struct {
	Params Params
	Up     Direction
	Down   Direction
	// Cause is what the last step's cut was taken on, CauseNone when it cut
	// nothing; Withheld is what it would have cut on but did not, the signal
	// no longer than a blip and no more this host's than the line's own
	// (account).
	Cause, Withheld Cause
	// cutStall is the confirmed gateway stall the last step's cut was taken
	// beside, for its log; not known when there was none.
	cutStall measured

	// recent and losses are the rounds' delays and probes since the last cut,
	// which a cut is judged on; delayTrail and trail are the last Window
	// rounds', kept across cuts, which say whether the line has stopped
	// queueing and dropping. A cut forgets the evidence that caused it, but not
	// that the queue is still there: a round after it that forgot would read as
	// clear and end a futile episode. reflectorRecent is recent with the
	// reflectors' own delays only, the one queue a direction carrying a trickle
	// is not exempt beside (lossShare): a gateway's stall fills recent too.
	recent, delayTrail, reflectorRecent []bool
	// readDelays and lossRounds are the rounds' delays as read, the reflectors'
	// past Bloat or any high gateway reading, with nothing a stall's span marked,
	// and whether they lost a probe, over the rounds the windows hold: how far
	// apart their first and last are says whether a signal lasted longer than a
	// blip (Params.Blip), which a span would stretch.
	readDelays, lossRounds []bool
	losses, trail          [][]Probe
	// round counts the rounds stepped. lastGateway and lastHigh are the
	// gateway's last counted reading and its last one over Bloat since its last
	// quiet pair, with the rounds they were read in, which a reading now pairs
	// with; gatewayStalled is whether the last counted reading was over Bloat, or
	// quiet beside one that was, which decides what a round it gave no reading in
	// says.
	round                                   int
	lastGateway, lastHigh                   measured
	lastGatewayRoundTrip, lastHighRoundTrip time.Duration
	lastGatewayRound, lastHighRound         int
	gatewayStalled                          bool

	// rise is the lasting rise not yet read, reading the last one read, and proof the
	// router seen to show this line's queue (standing.go). Rebase is, after a step
	// that read a longer path, the reflectors' new baselines.
	rise    *rise
	reading lineReading
	proof   proof
	Rebase  map[string]time.Duration
	// shown is what the router has shown toward a proof, up and down, and calm where
	// it stood when the line last showed nothing. Fell is which lines this round took
	// back to where it began, and halved that Bloat is, for the drift.
	shown  [2]showing
	calm   calmRouter
	Fell   [2]bool
	halved bool
}

// readGateway judges this round's gateway reading against the last counted one.
func (c *Controller) readGateway(o Observation) gatewayRound {
	if !o.gatewayCounts() {
		return gatewayRound{}
	}

	bloat, reading, roundTrip := c.params().Bloat, o.Gateway.Delay, o.gatewayRoundTrip()
	g := gatewayRound{high: reading > bloat, quiet: reading <= bloat}

	if g.high && c.lastHigh.known && c.round-c.lastHighRound <= gatewayPairRounds {
		g.confirmed, g.rise = true, min(reading, c.lastHigh.delay)
		g.roundTrip = min(roundTrip, c.lastHighRoundTrip)

		// A REPLY BETWEEN SAYS WHAT THE ROUNDS BETWEEN WERE, so only a stall read
		// at both ends with nothing in the middle spans them, its first reading's
		// round included.
		if c.lastGatewayRound == c.lastHighRound {
			g.spans = c.round - c.lastHighRound
		}
	}

	if g.quiet && c.lastGateway.known && c.round-c.lastGatewayRound <= gatewayPairRounds {
		if c.lastGateway.delay <= bloat {
			g.calm, g.roundTrip = true, max(roundTrip, c.lastGatewayRoundTrip)
		} else {
			g.slipped = true
		}
	}

	return g
}

// evidence is the gateway's reading as a cut keeps it and as helped judges it: a
// confirmed stall's lesser reading, or a quiet pair's greater one, each against base,
// the gateway's baseline at the cut being judged. One reading alone is evidence of
// neither, so a reply that slips through a stall does not read as the stall gone.
func (g gatewayRound) evidence(base time.Duration) measured {
	if !g.confirmed && !g.calm {
		return measured{}
	}

	return measured{g.roundTrip - base, true}
}

// verdict is what one step's evidence says, the same for both directions.
type verdict struct {
	// full is a window that says the line is full, by delay or by loss.
	full bool
	// onDelay and onLoss are a full window whose evidence is there in this
	// round too: a cut is taken only on a queue that is there now.
	onDelay, onLoss bool
	// clear is a round that measured the line and found no queue: a known delay
	// under Bloat, and a line that has not been dropping over the last Window
	// rounds, cuts or no cuts.
	clear bool
	// refused is a round that shows a queue or a dropping line: the
	// reflectors' delay over Bloat, any high gateway reading or one slipped
	// through a stall, a stall gone unread, or a dropping trail. Unlike clear
	// it needs no measured delay, so a round most reflectors missed still
	// refuses a probe on what it did see.
	refused bool
	// cleared is a clear round whose trail, kept across cuts, is not full of
	// delays either, which ends an episode of cuts. The windows a cut empties
	// are not enough: the round after a cut would find them empty with the
	// queue still there, and an episode that ended on that would never latch.
	cleared bool
	// reflectorQueue is a queue the reflectors confirm by themselves: their
	// delay past Bloat in Detect of the window's rounds, this one included.
	reflectorQueue bool
	// tally is each reflector's probes and misses since the last cut, and
	// dropping whether they say the line is dropping.
	tally    tally
	dropping bool
	// gateway is what this round's gateway reading said.
	gateway gatewayRound
	// delayed is this round's own delay, the reflectors' past Bloat or a
	// confirmed gateway stall, which a direction's delay account counts;
	// delayBlip and lossBlip are whether the delays and the losses read since
	// the last cut, first to last, are no longer than Params.Blip, so an account
	// may withhold them; delayCut is the cut a delay alone calls for.
	delayed, delayBlip, lossBlip bool
	delayCut                     float64
}

// Step applies one observation and reports whether either rate changed.
func (c *Controller) Step(o Observation) bool {
	c.Cause, c.Withheld, c.cutStall, c.Rebase = CauseNone, CauseNone, measured{}, nil
	c.Fell, c.halved = [2]bool{}, c.Up.drifted() || c.Down.drifted()

	if o.Interval <= 0 {
		return false
	}

	p := c.params()

	// EVERY ROUND AGES THE WINDOWS, one that measured nothing included, so what
	// was seen before an outage is not still evidence a minute later. A round
	// with no measured delay is not a delayed one, and one that counted no
	// reflector lost nothing.
	//
	// A CUT WAITS FOR A CONFIRMED GATEWAY STALL, AN EPISODE ENDS ONLY WITHOUT
	// ANY HIGH READING: the windows that decide a cut take the gateway's stall
	// once two readings confirm it, so one spike cuts nothing, while the trail
	// that decides whether a queue has gone takes every high reading, so a stall
	// with one quiet reply in four never reads as cleared.
	//
	// A CONFIRMED STALL COVERS ONE OF THE EARLIER ROUNDS IT SPANS, nearest first:
	// its first reading's, when the two are in a row, so a stall high one second
	// in two fills a window as the reflectors' delay in the same rounds would;
	// or the nearest it went unread in, so a stalled gateway that answers one
	// probe in three still does, rather than holding every rate with no cut ever
	// coming. Only the rounds that counted a reflector, as for any gateway
	// reading, and never so many that one pair alone fills the window: a gateway
	// that drops its replies as it delays them would otherwise cut a host on two
	// pings.
	c.round++
	g := c.readGateway(o)
	reflectors := o.reflectorsDelayed(p.Bloat)
	c.recent = lastRounds(append(c.recent, reflectors || g.confirmed), p.Window)
	c.readDelays = lastRounds(append(c.readDelays, reflectors || g.high), p.Window)
	c.reflectorRecent = lastRounds(append(c.reflectorRecent, reflectors), p.Window)
	c.delayTrail = lastRounds(append(c.delayTrail, reflectors || g.high), p.Window)
	c.losses = lastRounds(append(c.losses, o.Probes), p.Window)
	c.lossRounds = lastRounds(append(c.lossRounds, o.Lost() > 0), p.Window)
	c.trail = lastRounds(append(c.trail, o.Probes), p.Window)

	if most := p.Detect - 2; g.spans > 0 && most > 0 {
		spanned(c.recent, c.losses, g.spans, most)
		spanned(c.delayTrail, c.trail, g.spans, most)
	}

	v := c.judge(o, g)

	if o.gatewayCounts() {
		c.lastGateway, c.lastGatewayRound = measured{o.Gateway.Delay, true}, c.round
		c.lastGatewayRoundTrip = o.gatewayRoundTrip()
		// A CALM PAIR IS THE STALL GONE, so a high reading after it is a fresh
		// one: spikes three rounds apart with quiet pairs between are not one
		// stall, while the rounds between them read clear.
		switch {
		case g.high:
			c.lastHigh, c.lastHighRound = c.lastGateway, c.round
			c.lastHighRoundTrip = c.lastGatewayRoundTrip
		case g.calm:
			c.lastHigh = measured{}
		}

		c.gatewayStalled = g.high || g.slipped
	}

	seconds := o.Interval.Seconds()
	sent, received := float64(o.SentBits)/seconds/1e6, float64(o.ReceivedBits)/seconds/1e6
	quiet := sent < p.MinBlame && received < p.MinBlame
	held := [2]float64{c.Up.Rate, c.Down.Rate}
	moving := [2]float64{sent, received}

	// WHAT EACH WAS LET BEFORE ANYTHING LOWERED IT for the queue there is now. A rise
	// nobody could read is no queue of its own: its episode lasts as long as it stands,
	// and a queue on top of it starts from what each is let by then.
	unread := c.rise != nil && c.rise.told && !c.rise.onTop(c.rise.stood, p.Bloat)
	for _, d := range c.directions() {
		if !d.episode || unread {
			d.opened = d.Rate
		}
	}

	c.watch(o, v, moving, quiet)

	was := [2]float64{c.Up.Limit, c.Down.Limit}
	upChanged, upCut := c.step(&c.Up, sent, received, quiet, v, o)
	downChanged, downCut := c.step(&c.Down, received, sent, quiet, v, o)
	c.noteCuts(o.At, v, was, moving, [2]bool{upCut, downCut})

	// A CUT IS JUDGED ON FRESH EVIDENCE: the samples that caused it are
	// forgotten, so the next cut needs the windows to fill with delays and
	// losses seen after it.
	if upCut || downCut {
		c.recent, c.reflectorRecent, c.readDelays, c.losses, c.lossRounds = nil, nil, nil, nil, nil
	}

	for _, d := range []struct {
		dir *Direction
		cut bool
	}{{&c.Up, upCut}, {&c.Down, downCut}} {
		if d.cut {
			c.Cause = c.Cause.with(d.dir.lastCause)
		}

		c.Withheld = c.Withheld.with(d.dir.withheld)
	}

	return upChanged || downChanged || held != [2]float64{c.Up.Rate, c.Down.Rate}
}

func countTrue(window []bool) int {
	n := 0

	for _, b := range window {
		if b {
			n++
		}
	}

	return n
}

// spanned marks up to most of the n rounds before a window's last as delayed,
// nearest first and as many as it still holds, but only those whose probes, the
// same rounds counted from the end of a window kept beside it, counted a
// reflector.
func spanned(window []bool, probes [][]Probe, n, most int) {
	for k, marked := 1, 0; k <= n && marked < most; k++ {
		i, j := len(window)-1-k, len(probes)-1-k
		if i < 0 || j < 0 {
			return
		}

		if len(probes[j]) > 0 {
			window[i] = true
			marked++
		}
	}
}

func lastRounds[T any](rounds []T, n int) []T {
	if len(rounds) > n {
		return rounds[len(rounds)-n:]
	}

	return rounds
}

// judge reads the windows and this round into what both directions act on.
func (c *Controller) judge(o Observation, g gatewayRound) verdict {
	p := c.params()

	delayFull := countTrue(c.recent) >= p.Detect
	stillDelayed := countTrue(c.delayTrail) >= p.Detect
	dropping := c.dropping(c.losses, o)
	stillDropping := c.dropping(c.trail, o)
	reflectors := o.reflectorsDelayed(p.Bloat)
	stallUnread := o.gatewayUnmeasured() && c.gatewayStalled

	// CLEAR ONLY WHEN THE REFLECTORS MEASURED THE LINE UNDER BLOAT, and the
	// gateway shows no high reading, no quiet one slipped through a stall, and
	// did not go unread while stalled: a gateway alone says nothing about the
	// line beyond it, one high reading not yet confirmed is no evidence the queue
	// has gone, and one reply slipping through a stall is none that it has.
	v := verdict{
		full:      delayFull || dropping,
		onDelay:   delayFull && (reflectors || g.confirmed),
		onLoss:    dropping && o.Lost() > 0,
		refused:   reflectors || g.high || g.slipped || stillDropping || stallUnread,
		tally:     tallyOf(c.losses),
		dropping:  dropping,
		gateway:   g,
		delayed:   reflectors || g.confirmed,
		delayBlip: span(c.readDelays) <= p.blipSpan(),
		lossBlip:  span(c.lossRounds) <= p.blipSpan(),
		delayCut:  1,
	}
	v.clear = o.DelayKnown && !v.refused
	v.cleared = v.clear && !stillDelayed
	v.reflectorQueue = reflectors && countTrue(c.reflectorRecent) >= p.Detect

	if v.onDelay {
		queue, _ := o.queue(g)
		v.delayCut = c.cutFactor(queue)
	}

	return v
}

// dropping reports whether a loss window says the line is dropping. Only the
// reflectors this round counts are read, so one that has since gone silent
// lends the window none of its misses. It needs both kinds of breadth: losses
// in at least LossRounds rounds, so one instant's blip is not a full line, and
// from a strict majority of the counted reflectors, so one reflector that
// stopped answering is not either.
func (c *Controller) dropping(window [][]Probe, o Observation) bool {
	counted := make(map[string]bool, len(o.Probes))
	for _, probe := range o.Probes {
		counted[probe.Reflector] = true
	}

	rounds := 0
	missed := map[string]bool{}

	for _, round := range window {
		lossy := false

		for _, probe := range round {
			if counted[probe.Reflector] && probe.Lost {
				lossy = true
				missed[probe.Reflector] = true
			}
		}

		if lossy {
			rounds++
		}
	}

	return rounds >= c.Params.LossRounds && 2*len(missed) > len(o.Probes)
}

// tally is, for each reflector, how many probes a window sent it and how many
// of them it lost.
type tally map[string]struct{ probes, lost int }

func tallyOf(window [][]Probe) tally {
	t := tally{}

	for _, round := range window {
		for _, probe := range round {
			n := t[probe.Reflector]
			n.probes++

			if probe.Lost {
				n.lost++
			}

			t[probe.Reflector] = n
		}
	}

	return t
}

// lessLossThan is whether this tally lost less than then, by a tenth: each
// reflector's own loss rate, over the reflectors this round counts that both
// of them asked, weighed in both by the fewer probes either window sent it. A
// reflector that joined or left in between, or was asked more often in one
// window than the other, changes a pooled share without the line changing at
// all; and one asked once in either window is one probe's worth of evidence,
// not a third of the verdict. The second answer is whether the tally could judge
// at all: a reflector asked in both, and a loss at the cut, as a delay is
// evidence of a cut only when the cut saw one; and a cut keeps a tally only from
// a window that was dropping. No loss then and none now is not a cut that
// failed.
func (t tally) lessLossThan(then tally, counted []Probe) (bool, bool) {
	var nowLoss, thenLoss, weight float64

	for _, probe := range counted {
		now, ok := t[probe.Reflector]
		before, was := then[probe.Reflector]

		w := float64(min(now.probes, before.probes))
		if !ok || !was || w == 0 {
			continue
		}

		weight += w
		nowLoss += w * float64(now.lost) / float64(now.probes)
		thenLoss += w * float64(before.lost) / float64(before.probes)
	}

	return weight > 0 && nowLoss < thenLoss*0.9, weight > 0 && thenLoss > 0
}

// cutFactor grows the cut with the delay, from GentleCut at Bloat to DeepCut
// at Severe, so a queue that is barely full is trimmed and one that is badly
// full is emptied.
func (c *Controller) cutFactor(delay time.Duration) float64 {
	p := c.params()
	span := float64(p.Severe - p.Bloat)
	share := 1.0

	if span > 0 {
		share = min(1, max(0, float64(delay-p.Bloat)/span))
	}

	return p.GentleCut - (p.GentleCut-p.DeepCut)*share
}

// step moves one direction's rate, given what it and the other direction are
// moving, and reports whether it changed and whether that was a cut. Every
// step that counted a reflector then settles a probe past the line (settle); a
// round that counted none is a could-not-tell, and settles nothing.
func (c *Controller) step(d *Direction, moving, other float64, quiet bool, v verdict, o Observation) (bool, bool) {
	before := d.Rate
	d.withheld = CauseNone

	// EVERY ROUND THAT COUNTED A REFLECTOR IS COUNTED, in the band the rate and
	// line it was judged against put it in, before it is judged: the round that
	// shows a signal is one of the rounds that say whose it is. One that counted
	// none cuts nothing, so its band is never read.
	c.notePeak(d, moving, o.At)
	d.band = c.bandOf(d, moving, quiet)
	if len(o.Probes) > 0 {
		// THE LOSS A CUT IS TAKEN ON, the rule's dropping line with a probe lost
		// now: one reflector dropping a reply alone is not it, and a loss spread
		// across the reflectors over the window's rounds is.
		d.loss = d.loss.counted(c.Params, d.band, v.onLoss)
		d.delay = d.delay.counted(c.Params, d.band, v.delayed)
	}

	_, cut := c.move(d, moving, other, v, o)
	if len(o.Probes) > 0 {
		c.settle(d, moving, v.refused, o.At)
	}

	return d.Rate != before, cut
}

// move is step before a probe is settled: a cut, a raise, or nothing.
func (c *Controller) move(d *Direction, moving, other float64, v verdict, o Observation) (bool, bool) {
	p := c.params()

	c.notePeak(d, moving, o.At)

	before := d.Rate

	// THE QUEUE CLEARED, by the trails a cut does not empty: a later one starts
	// a new episode, and its cuts are judged afresh, against nothing from this
	// one. Not within the cooldown of this direction's last cut, while the
	// queue that cut is meant to drain still has the time to show it has not:
	// the trail can thin out under a queue that never left. The trails hold
	// every round the windows do, so a cleared line is never a full one, and
	// this never meets a cut below.
	if v.cleared && (!d.cutSince || o.At.Sub(d.lastCut) >= p.Cooldown) {
		d.futile, d.episode = 0, false
	}

	switch {
	case v.full:
		// BLAMED ONLY WHEN BUSY. The queue is the line's, and a direction carrying
		// a trickle, or little of its own recent peak, is not what filled it.
		if moving < p.MinBlame || moving < p.Busy*d.peak {
			return false, false
		}

		// CUT ONLY ON A QUEUE THAT IS THERE NOW: a window full of delays or losses
		// the queue has since drained says nothing about the next second, and a
		// round that measured nothing says nothing at all.
		if !v.onDelay && !v.onLoss {
			return false, false
		}

		// WITHOUT A QUEUE THE REFLECTORS CONFIRM BY THEMSELVES, A DIRECTION IS
		// BLAMED ONLY WHILE IT FILLS A SHARE OF ITS LINE (lossShare), for a loss,
		// a gateway's stall, or a rise in their round trip not yet confirmed:
		// one round over Bloat is not the queue Detect rounds are, and a
		// gateway's stall is no more a trickle's doing than the loss beside it.
		if !v.reflectorQueue {
			line := d.Rate
			if d.Limit > 0 {
				line = min(line, d.Limit)
			}

			if moving < lossShare*line {
				return false, false
			}
		}

		if d.cutSince && o.At.Sub(d.lastCut) < p.Cooldown {
			return false, false
		}

		// A CUT THAT DID NOT SHORTEN THE QUEUE IS NOT REPEATED FOREVER: the queue
		// is somebody else's, and cutting on would only take this host to the
		// floor. Shorter means by a margin, because a round trip wanders, and a
		// delay is compared only with a delay that was measured, both against the
		// baselines of the cut (helped). And once futile, LATCHED until a clear
		// sample ends the episode.
		if d.futile >= p.Futile {
			return false, false
		}

		// ONLY WHAT THIS HOST CAUSES IS CUT FOR (account): a loss or a delay no
		// longer than a blip that shows in rounds like this one less than
		// Correlation times as often as while the host is quiet is the line's own.
		// ANYTHING LONGER IS CUT FOR, whatever the account says: a line that shrank
		// under the one found, a neighbour sharing it, an overrun gentle enough
		// to dilute in hours of clean rounds, all last as long as the traffic
		// does. Withheld here, past every other rule, so what is withheld is a cut
		// that would have been taken; and before the futility count, which only a
		// cut taken moves.
		//
		// AND NOTHING THAT RECURS: a blip of a signal within Recur of the last one
		// withheld, past that blip's own rounds, is the same overrun come back.
		onDelay := v.onDelay && (!v.delayBlip || recurs(d.delayWithheld, o.At, p) || d.delay.caused(p, d.band))
		onLoss := v.onLoss && (!v.lossBlip || recurs(d.lossWithheld, o.At, p) || d.loss.caused(p, d.band))
		d.withheld = causeOf(v.onDelay && !onDelay, v.onLoss && !onLoss)

		if v.onDelay && !onDelay {
			d.delayWithheld = o.At
		}

		if v.onLoss && !onLoss {
			d.lossWithheld = o.At
		}

		if !onDelay && !onLoss {
			return false, false
		}

		// A CUT WHOSE EFFECT COULD NOT BE JUDGED, no source measured both then and
		// now, still counts toward the latch, so sources that take turns cannot
		// cut a host to the floor; but it is not proof that a cut failed.
		failed := false
		if d.episode {
			shortened, judged := helped(d, v, o)
			failed = judged && !shortened

			if shortened {
				d.futile = 0
			} else {
				d.futile++
			}
		} else {
			d.futile = 0
		}

		if d.futile >= p.Futile {
			return false, false
		}

		// A CUT THAT FOLLOWS ONE PROVED NOT TO HAVE HELPED IS THE DEEPEST: a gentle
		// cut that left the queue alone may only have been too gentle for a queue
		// that is this host's, and the latch would leave it full for good.
		cut := 1.0
		if onDelay {
			cut = v.delayCut
		}

		if onLoss || failed {
			cut = min(cut, p.DeepCut)
		}

		// CUT BELOW WHAT IS FLOWING, not below the old rate: a rate may stand far
		// above anything the line carries, and only what is actually moving says
		// where the line is.
		// A CUT WHILE A PROBE STOOD PAST THE LINE IS THAT PROBE REFUSED: the next
		// step past the line waits twice as long, so a gateway that drops is not
		// overrun by a probe every ProbeEvery. ONLY A CUT THAT OPENS AN EPISODE,
		// with no probe's rounds left in the windows it was taken on, finds the
		// line afresh and ends the doubling: a later cut in the episode a probe
		// started, or one a round after a probe fell back, would otherwise erase
		// the refusal.
		probed := d.Limit > 0 && before > d.Limit

		switch {
		case probed:
			d.uncarried = min(d.uncarried+1, maxUncarried)
		case !d.episode && o.At.Sub(d.lastRaise) >= time.Duration(p.Window)*Tick:
			d.uncarried = 0
		}

		d.Rate = clamp(min(d.Rate, moving)*cut, d.Max)
		d.lastCut, d.cutSince, d.episode, d.lastCause = o.At, true, true, causeOf(onDelay, onLoss)
		// WHAT FLOWED IS THE LINE, FOUND FULL: the rate climbs back to near it
		// quickly and past it only slowly, so a gateway that drops rather than
		// queues is overrun seldom and briefly rather than at every climb. BUT
		// ONLY WHERE THIS DIRECTION WAS FILLING IT, moving a share of what it was
		// let through and more than the other direction's acknowledgements: both
		// directions are cut on one verdict, and an upload carrying a download's,
		// 12 Mbit/s beside 510, says nothing of the line, where taking it as one
		// held the upload near 12 for many minutes after every busy download.
		//
		// A PROBE THE CUT REFUSED FALLS BACK TO THE LINE AT ONCE, its wait for the
		// next probe counted from here: a cut that left it past the line, as one
		// that did not take an upload's acknowledgements as its line can, would
		// otherwise stand past it for another ProbeEvery.
		//
		// AND ONCE FOUND, A CUT ONLY EVER LOWERS THE LINE: past it is a probe's to
		// find, carried over all of its rounds (settle). What a direction moves at
		// a cut above the line it found is a probe's traffic still in the window a
		// round after it fell back, a sender's overshoot arriving, or LAN traffic,
		// and none of them is the line.
		if moving >= foundShare*before && moving >= ackShare*other {
			if d.Limit > 0 {
				d.Limit = min(d.Limit, moving)
			} else {
				d.Limit = moving
			}
		}

		if probed {
			d.Rate, d.lastRaise = min(d.Rate, clamp(d.Limit, d.Max)), o.At
		}
		// ONLY A SOURCE THAT SHOWED THE QUEUE IS EVIDENCE OF IT: a reflector delay
		// under Bloat that wanders from 12 ms to 8 ms says nothing of the gateway's
		// stall the cut was taken on, and crediting it would keep cutting for a
		// queue that is not this host's. Nor does a stray lost probe in a window
		// that was not dropping, which at the 1.7% a reflector loses on a quiet
		// line would credit about one cut in five that changed nothing.
		// AND A DELAY THE CUT DID NOT TAKE IS NOT ITS EVIDENCE either, as a loss is
		// not (below): a withheld spike ends on its own, and would credit the next
		// cut with having helped.
		d.cutReflectors = measured{o.Delay, onDelay && o.DelayKnown && o.Delay > p.Bloat}
		d.cutGateway = measured{v.gateway.rise, onDelay && v.gateway.confirmed}
		d.cutBaselines, d.cutGatewayBase = o.Baselines, v.gateway.roundTrip-v.gateway.rise
		c.cutStall = d.cutGateway
		// AND A LOSS THE CUT DID NOT TAKE IS NOT ITS EVIDENCE: a blip withheld beside
		// a delay that cut ends on its own, and would credit the next cut with
		// having helped.
		d.cutTally = nil
		if v.dropping && onLoss {
			d.cutTally = v.tally
		}

		return d.Rate != before, true
	case v.clear && d.futile < p.Futile && (!d.cutSince || o.At.Sub(d.lastCut) >= p.Cooldown):
		// PROBED UPWARD ONLY WHILE THE RATE IS WHAT HOLDS THE TRAFFIC BACK and this
		// round measured no queue, so a rate climbs back toward the line's speed as
		// fast as the line allows and no faster, and never on a round that could
		// not tell. NOT WITHIN THE COOLDOWN OF A CUT: the throughput window still
		// holds the traffic from before it, which runs above any rate just cut and
		// would undo the cut at once. NOR WHILE LATCHED: a raise could refill the
		// queue with this host's own traffic, and a latched direction could not be
		// cut for it; the latch lifts once the line has cleared.
		c.raise(d, moving, o.At)
	}

	return d.Rate != before, false
}

// raise grows a clear direction's rate by how near it is to the line it found.
//
// BELOW NEAR OF THE LIMIT, the line has carried more, so the rate climbs back at
// Raise each round, never past Near of it. FROM THERE ON, ProbeRaise at most
// once every probeWait, and NO MORE THAN ONE PROBE ABOVE THE LINE (probeTop):
// a line that drops rather than queues shows no rise in the round trip before
// it is full, and is found only by overrunning it, so the rate tests one step
// past what it carried last; but the line moves up only by what a probe
// carried over all of its own rounds, and a probe that did not carry more
// falls back (settle). WITH NO LIMIT, nothing found yet, at Raise from Start.
//
// THE RATE ONCE CLIMBED PAST THE LINE FOR AS LONG AS CAKE HELD THE TRAFFIC
// BACK, to the ceiling and there it stayed: on the reference node, from
// 2026-11-29 to 12-07, the download sat at its 100 Mbit/s ceiling in 96% of the
// five-minute reports and above the line it had found (a median of 87) in 75%,
// the upload above its line in 88%, so every burst met a rate the line had
// never carried.
//
// AND NEAR THE LINE OR WITH NONE FOUND, ONLY WHILE CAKE IS WHAT HOLDS THE
// TRAFFIC BACK (ProbeFull): once the rate passes what the line itself carries,
// what flows stops following it, and the raise stops a ninth above the line
// rather than a third, as Full alone would let it.
func (c *Controller) raise(d *Direction, moving float64, at time.Time) {
	p := c.Params
	near := p.Near * d.Limit

	switch {
	case d.Limit > 0 && d.Rate < near:
		if moving < p.Full*d.Rate {
			return
		}

		d.Rate = clamp(min(d.Rate*p.Raise+0.5, near), d.Max)
	case d.Limit > 0:
		// UNDER THE LINE, A STEP GOES NO FURTHER THAN THE LINE AND WAITS ONLY
		// PROBEEVERY: the line has carried more, and a cut during a probe would
		// otherwise hold the climb back to it to one step every 160 s, or park it
		// a step short. Only a step past the line waits out the doubling.
		top := c.probeTop(d)
		next, wait := min(d.Rate*p.ProbeRaise+0.5, top), c.probeWait(d)
		if d.Rate < d.Limit {
			next, wait = min(d.Rate*p.ProbeRaise+0.5, d.Limit), p.ProbeEvery
		}

		if d.Rate >= top || moving < p.ProbeFull*d.Rate || at.Sub(d.lastRaise) < wait {
			return
		}

		// A PROBE IS JUDGED ON ITS OWN ROUNDS, from its raise (settle).
		d.Rate, d.dwell = clamp(next, d.Max), dwell{}
	default:
		if moving < p.ProbeFull*d.Rate {
			return
		}

		d.Rate = clamp(d.Rate*p.Raise+0.5, d.Max)
	}

	d.lastRaise = at
}

// probeTop is the most a rate near its line may be probed to: one ProbeRaise
// above the line it found.
func (c *Controller) probeTop(d *Direction) float64 {
	return d.Limit*c.Params.ProbeRaise + 0.5
}

// dwell is what a probe past the line has shown since its raise, over the rounds
// whose throughput window holds only its own traffic: how many of them wanted
// at least the line (moving ProbeFull of it), the least moved in those, and
// whether the line refused it in any (a round that showed a queue or a
// dropping line, verdict.refused). That most reflectors' probes went
// unanswered in a round is no refusal of its own: it measured no delay, a
// could-not-tell, and what it did see (the throughput, the gateway, the loss
// rule's trail) still counts.
type dwell struct {
	start   time.Time
	least   float64
	wanted  int
	spoiled bool
}

// settle judges a rate past its line once the probe that put it there has
// stood ProbeEvery: CARRIED, the line moves up to what it carried, and the next
// probe may follow; REFUSED, the rate falls back to the line, and the next
// probe waits twice as long (probeWait); UNTESTED, it falls back and the wait
// stands. Refused is any round that was not clear, or a probe whose rounds
// that wanted the line moved under halfway from it to the rate. Untested is
// fewer than three quarters of the probe's countable rounds wanting the line
// (nothing wanted it, or the rounds went blind or unmeasured): none of that
// says the line refused it, and counted as refused a line found low would
// climb back one probe in 170 s; nor do a few rounds whose demand dipped under
// the line, which the least leaves out. Carried is the rest with the least the
// rounds that wanted the line moved at least halfway from the line to the
// rate, so no one round, no jitter about the line, and no
// clear round between delayed ones moves the line, and nothing does but
// traffic the line carried for the whole probe; only here does the line move
// up without a cut. A rate held above the line meets the next burst at a rate
// the line never carried, which CAKE then lets through to the line's own queue.
//
// THREE QUARTERS IS OF THE ROUNDS A TICK EVERY HALF SECOND GIVES: a host whose
// rounds overrun Tick, losing ticks, has fewer, and below twelve in a probe's
// countable eight seconds carries nothing; it holds its line.
//
// A ROUND WHOSE WINDOW STILL HOLDS TRAFFIC FROM BEFORE THE RAISE IS NOT THE
// PROBE'S: the window lags the raise by rateWindow, and what moved then is
// what the line carried at the rate before. A ROUND THAT COUNTED NO REFLECTOR
// IS NOT SETTLED AT ALL (step): a could-not-tell holds both rates, a probe's
// included, until a round measures the line again.
func (c *Controller) settle(d *Direction, moving float64, refused bool, at time.Time) {
	if d.Limit <= 0 || d.Rate <= d.Limit {
		d.dwell = dwell{}

		return
	}

	p := c.Params

	start := d.lastRaise
	if !d.dwell.start.IsZero() {
		start = d.dwell.start
	}

	since := at.Sub(start)
	if since >= rateWindow {
		d.dwell.spoiled = d.dwell.spoiled || refused

		if moving >= p.ProbeFull*d.Limit {
			if d.dwell.wanted == 0 || moving < d.dwell.least {
				d.dwell.least = moving
			}

			d.dwell.wanted++
		}
	}

	if since < p.ProbeEvery {
		return
	}

	w, step := d.dwell, d.Rate-d.Limit
	need := max(1, int((p.ProbeEvery-rateWindow)/Tick)*3/4)

	switch {
	case w.spoiled:
		d.uncarried = min(d.uncarried+1, maxUncarried)
	case w.wanted < need:
	case w.least >= d.Limit+step/2:
		whole := w.least >= d.Limit+carriedShare*step

		d.Limit, d.uncarried, d.dwell = w.least, 0, dwell{}
		if whole {
			d.Limit = d.Rate
		}

		// WHAT A PROBE CARRIED IS PROVED, so no drift falls back under it.
		if d.drift.To > 0 {
			d.drift.From = max(d.drift.From, d.Limit)
		}

		// STILL PAST THE LINE IT CARRIED, a new probe from here, unless the next
		// round's raise starts one first.
		if d.Rate > d.Limit {
			d.dwell.start = at
		}

		return
	default:
		d.uncarried = min(d.uncarried+1, maxUncarried)
	}

	d.Rate, d.lastRaise, d.dwell = clamp(d.Limit, d.Max), at, dwell{}
}

// carriedShare is the share of its step, from the line to the rate, a probe's
// least must reach to count as carried whole: the line is then the rate, not
// what moved. Taken as what moved, a probe the line carried whole stood a
// counter's rounding above its line, and was judged again as one the line had
// not carried. Of the step, not of the rate, which a step of two percent is
// well within.
const carriedShare = 0.9

// maxUncarried caps the doubling of probeWait: sixteen ProbeEvery, 160 s, so a
// line that will not carry more is probed past for one ProbeEvery in about
// seventeen, and one that has grown is still found within minutes.
const maxUncarried = 4

// probeWait is how long a direction near its line waits between probes:
// ProbeEvery, doubled for each probe in a row the line did not carry. Without
// the doubling a line that will not carry more stood a probe past it half the
// time, a probe of ProbeEvery and a wait of ProbeEvery.
func (c *Controller) probeWait(d *Direction) time.Duration {
	return c.Params.ProbeEvery << d.uncarried
}

// resting is whether d's rate has come to rest where a climb stops: its
// ceiling, Near of the line it found, where the fast climb ends exactly, the
// line itself, where the climb under it ends, or the one probe above the line,
// any of which the last raise may reach by less than a rise worth applying.
func (c *Controller) resting(d *Direction) bool {
	return d.Rate >= d.Max ||
		d.Limit > 0 && (d.Rate == c.Params.Near*d.Limit || d.Rate == d.Limit || d.Rate == c.probeTop(d))
}

// helped is whether the queue is shorter now than at the direction's last cut:
// a delay lower by a margin than the same source's delay then, the reflectors'
// against the reflectors' and the gateway's against the gateway's, or a share
// of the same reflectors' probes lost that is lower by a tenth; and whether
// any source measured both then and now, so could judge it at all.
//
// SOURCE AGAINST SOURCE: the gateway goes unanswered now and then, and a cut
// taken on its stall judged later against the reflectors' smaller delay would
// read as having helped, and the reverse as having failed.
//
// AND LIKE AGAINST LIKE, ON TWO READINGS: a cut keeps a confirmed stall's
// lesser reading, so the gateway now is judged by a pair too (evidence). A raw
// reading would judge a stall wandering 50 to 70 ms after a cut at 80 by its 70
// and latch a direction whose queue a cut had shortened, and one quiet reply
// slipping through a stall would credit a cut that changed nothing.
//
// AND AGAINST THE BASELINES OF THE CUT, since they moved meanwhile: a baseline
// follows a rise that lasts, so a queue nothing shortened reads lower every round.
// On the reference node a path that grew about 20 ms read 20.3 ms at a
// cut and 17.2 at the next, a minute of quiet later; its baselines had risen some 2.3
// of those 3.1 ms, so a cut that had changed nothing was credited, the count of
// futile ones began again, and the download was cut to the floor (2026-12-22, #2470).
// A path that changes length between two cuts is so read as the queue changing, which
// the next cut, keeping baselines of its own, puts right.
func helped(d *Direction, v verdict, o Observation) (bool, bool) {
	delay, known := o.against(d.cutBaselines)
	reflectors, gateway := measured{delay, known}, v.gateway.evidence(d.cutGatewayBase)
	lessLoss, lossJudged := v.tally.lessLossThan(d.cutTally, o.Probes)

	shortened := reflectors.shorter(d.cutReflectors, reflectorsShare) ||
		gateway.shorter(d.cutGateway, gatewayShare) || lessLoss
	judged := reflectors.known && d.cutReflectors.known ||
		gateway.known && d.cutGateway.known || lossJudged

	return shortened, judged
}

// forgetGateway drops what the controller learned from a gateway it no longer
// asks: the delay windows the old gateway filled and each direction's episode,
// whose futility latch it may have set. Rare, since a route seldom moves, and
// the safe way: a queue still there is seen again within Detect rounds.
func (c *Controller) forgetGateway() {
	c.recent, c.delayTrail, c.reflectorRecent, c.readDelays, c.gatewayStalled = nil, nil, nil, nil, false
	c.lastGateway, c.lastHigh = measured{}, measured{}

	for _, d := range []*Direction{&c.Up, &c.Down} {
		d.episode, d.futile, d.cutGateway = false, 0, measured{}
	}
}

func clamp(rate, maxMbit float64) float64 {
	return max(Floor, min(rate, maxMbit))
}

// notePeak keeps d's peak throughput over PeakWindow, which a direction must be
// moving a share of to be blamed (Busy).
func (c *Controller) notePeak(d *Direction, moving float64, at time.Time) {
	if moving >= d.peak || at.Sub(d.peakAt) > c.Params.PeakWindow {
		d.peak, d.peakAt = moving, at
	}
}

// recurs is whether a signal withheld at then, before at, is recurring: a blip
// seen again within Recur, past the withheld blip's own rounds (Blip).
func recurs(then, at time.Time, p Params) bool {
	if then.IsZero() {
		return false
	}

	since := at.Sub(then)

	return since > p.Blip && since <= p.Recur
}
