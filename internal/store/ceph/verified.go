package ceph

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"
)

// VerifiedKey records that a generation was proved to work. The full key is this
// plus "." plus the generation.
//
// IN THE CLUSTER, BECAUSE PROMOTION IS A FLEET-WIDE FACT. The alternative is a
// config file naming a generation, edited on every node and restarted — which is why
// nothing was ever promoted in practice: the schedule published a verified image
// every week and the fleet went on booting whatever somebody last typed.
const VerifiedKey = "billet.verified"

// OwedKey records, per generation, the node that imported it to verify it next and has not
// said whether it passes (#2416). Written before the generation exists, and removed by a
// verification, by the image's own failure of one, and by an operator's unpromote, so a
// generation a person or its guest ruled out is never verified again for it.
const OwedKey = "billet.verification_owed"

// WithdrawnKey records, per generation, the latest unpromote of it, a value no other unpromote has (#2497), so a
// verification that ran across one is not recorded over it. Removed once a later verification is.
const WithdrawnKey = "billet.verification_withdrawn"

// Probed is a generation as its store held it before a verification of it began (Client.Probing). A verdict is
// recorded or settled only against what still holds: a name can be reaped and used again while its probe boots, and
// a person can take it back.
type Probed struct {
	Image, Generation string

	// Snapshot is the id of the snapshot that held the name, which one made again under it does not keep.
	Snapshot uint64
	// Verified is whether it was marked so, and Withdrawal what its latest unpromote recorded, empty for none.
	Verified   bool
	Withdrawal string
}

// Withdrawn reports whether a person took the generation back and nothing has verified it since.
func (p Probed) Withdrawn() bool { return p.Withdrawal != "" && !p.Verified }

// Verified is the generation reference a tier can name to mean "the newest one that
// was proved to work with this node's guest contract".
//
// A WORD RATHER THAN AN IMPLICIT DEFAULT. A bare image name stays refused: choosing
// a generation for somebody who did not choose one is how a job silently boots
// something nobody decided on. Naming `@verified` IS the decision — it says "whatever
// passed, most recently" — and a tier that wants one exact generation still pins it
// and gets it forever.
const Verified = "verified"

// MarkVerified records that a generation booted, registered and ran a container.
// It excludes reaping and proves the generation still exists with the expected
// guest contract before publishing it.
func (c *Client) MarkVerified(
	ctx context.Context,
	image, expectedContract string,
	at time.Time,
) (err error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	name, generation, found := strings.Cut(strings.TrimSpace(image), "@")
	if !found || strings.TrimSpace(generation) == "" {
		return fmt.Errorf("ceph: %q names no generation to mark verified", image)
	}

	if _, ok := ParseGeneration(generation); !ok {
		return fmt.Errorf("ceph: %q is not a generation billet published, so marking it "+
			"verified would put a claim on something nothing can resolve", generation)
	}

	lock, lockErr := c.TakePublishLock(ctx, at)
	if lockErr != nil {
		return fmt.Errorf("ceph: could not mark %s verified because the publish lock is held; "+
			"a reap, verification, or publish is in progress: %w", image, lockErr)
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
		defer cancel()

		if releaseErr := lock.Release(releaseCtx); releaseErr != nil && err == nil {
			err = releaseErr
		}
	}()

	generations, err := c.Generations(ctx, name)
	if err != nil {
		return err
	}

	present := false
	for _, gen := range generations {
		if gen.Name == generation {
			present = true

			break
		}
	}
	if !present {
		return fmt.Errorf("ceph: %s no longer exists, so it cannot be marked verified", image)
	}

	contract, recorded, err := c.GuestContract(ctx, name, generation)
	if err != nil {
		return err
	}
	if !recorded || contract != expectedContract {
		return fmt.Errorf("ceph: %s cannot be promoted for this binary: it records guest contract %q, but this binary requires %q; boot-verify it with this binary instead",
			image, contract, expectedContract)
	}

	return c.markVerified(ctx, name, generation, at)
}

// markVerified writes the verification while its caller holds the publish lock.
func (c *Client) markVerified(
	ctx context.Context,
	name, generation string,
	at time.Time,
) error {
	if _, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "set", name,
		VerifiedKey+"."+generation, at.UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("ceph: record %s@%s as verified: %w", name, generation, err)
	}

	// BEST EFFORT: what is verified is never read as owed (OwedVerification) nor as withdrawn (Probed).
	c.removeGenerationMetadata(ctx, name, generation, OwedKey, WithdrawnKey)

	return nil
}

// Probing is image@generation as the store holds it now, read before a verification of it begins.
func (c *Client) Probing(ctx context.Context, image, generation string) (Probed, error) {
	// ONE CLUSTER FOR BOTH READS (#2369).
	ctx, err := c.pinOperation(ctx)
	if err != nil {
		return Probed{}, err
	}

	if err := checkCloneName(image); err != nil {
		return Probed{}, err
	}

	if _, ok := ParseGeneration(generation); !ok {
		return Probed{}, fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	// THE MARKS BEFORE THE SNAPSHOT: a name reaped and used again between the two reads then pairs the earlier one's
	// marks with the later snapshot, whose own are read again under the lock.
	fields, err := c.generationFields(ctx, image, generation)
	if err != nil {
		return Probed{}, err
	}

	id, found, err := c.snapshotID(ctx, image, generation)
	if err != nil {
		return Probed{}, err
	}

	if !found {
		return Probed{}, fmt.Errorf("ceph: %s@%s does not exist, so there is nothing to verify", image, generation)
	}

	_, verified := fields[VerifiedKey]

	return Probed{Image: image, Generation: generation, Snapshot: id, Verified: verified,
		Withdrawal: fields[WithdrawnKey]}, nil
}

// snapshotID is the id of the snapshot that holds a generation's name now, and false for none.
func (c *Client) snapshotID(ctx context.Context, image, generation string) (uint64, bool, error) {
	snaps, err := c.snapshotList(ctx, image)
	if err != nil {
		return 0, false, err
	}

	for _, snap := range snaps {
		if snap.Name != generation {
			continue
		}

		// NO SNAPSHOT HAS ID 0, and two that said nothing of theirs would read as one.
		if snap.ID == 0 {
			return 0, false, fmt.Errorf("ceph: rbd answered no id for %s@%s, so which snapshot it is cannot be told",
				image, generation)
		}

		return snap.ID, true, nil
	}

	return 0, false, nil
}

// generationFields is everything image records of a snapshot's name, by key without the name, whether or not the
// snapshot exists. An image rbd says is not there is an error: it answers the same for one it cannot open.
func (c *Client) generationFields(ctx context.Context, image, snapshot string) (map[string]string, error) {
	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "list", image)
	if err != nil {
		return nil, fmt.Errorf("ceph: read what %s/%s records of %s: %w", c.cfg.ImagePool, image, snapshot, err)
	}

	fields := map[string]string{}

	for line := range strings.SplitSeq(string(out), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		if field, ok := strings.CutSuffix(key, "."+snapshot); ok {
			fields[field] = strings.TrimSpace(value)
		}
	}

	return fields, nil
}

// ForgiveVerification forgets that a generation is owed a verification, because one said it does not pass. One that
// owed none is no error, nor is one whose name no longer holds the snapshot that was judged (#2497): another made
// under it owes its own. Under the publish lock, so one that is being recorded (RecordVerification) either reads it
// forgotten or was recorded first.
func (c *Client) ForgiveVerification(ctx context.Context, probed Probed) (err error) {
	image, generation := probed.Image, probed.Generation

	// ONE CLUSTER FOR EVERY STEP (#2369).
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	lock, lockErr := c.TakePublishLock(ctx, time.Now())
	if lockErr != nil {
		return fmt.Errorf("ceph: could not forget the verification %s@%s is owed because the publish lock "+
			"is held, so the next refresh runs it again: %w", image, generation, lockErr)
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
		defer cancel()

		if releaseErr := lock.Release(releaseCtx); releaseErr != nil && err == nil {
			err = releaseErr
		}
	}()

	id, found, err := c.snapshotID(ctx, image, generation)
	if err != nil {
		return err
	}

	if !found || id != probed.Snapshot {
		return nil
	}

	return c.forgiveVerification(ctx, image, generation)
}

// forgiveVerification is ForgiveVerification while its caller holds the publish lock.
func (c *Client) forgiveVerification(ctx context.Context, image, generation string) error {
	if err := checkCloneName(image); err != nil {
		return err
	}

	if _, ok := ParseGeneration(generation); !ok {
		return fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	if _, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "remove", image,
		OwedKey+"."+generation); err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: forget the verification %s@%s is owed: %w", image, generation, err)
	}

	return nil
}

// OwedVerification is the newest live generation of image that speaks contract, that node
// imported to verify and has not said of whether it passes, and that is newer than every
// verified one: an older one's verification would move nothing.
func (c *Client) OwedVerification(
	ctx context.Context,
	image, contract, node string,
) (Generation, bool, error) {
	// ONE CLUSTER FOR BOTH READS (#2369).
	ctx, err := c.pinOperation(ctx)
	if err != nil {
		return Generation{}, false, err
	}

	if strings.TrimSpace(contract) == "" || node == "" {
		return Generation{}, false, fmt.Errorf("ceph: what %s owes a verification needs a contract and a node", image)
	}

	owed, found, err := c.selectGeneration(ctx, image, contract, owedBy(node))
	if err != nil || !found {
		return Generation{}, false, err
	}

	verified, marked, err := c.NewestVerifiedForContract(ctx, image, contract)
	if err != nil {
		return Generation{}, false, err
	}

	if marked && !owed.Built.After(verified.Built) {
		return Generation{}, false, nil
	}

	return owed, true, nil
}

// UnmarkVerified withdraws that claim, which is how a fleet is rolled back.
//
// IDEMPOTENT, because the thing an operator does in a hurry should not fail for
// having already worked.
func (c *Client) UnmarkVerified(ctx context.Context, image string) (err error) {
	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	name, generation, found := strings.Cut(strings.TrimSpace(image), "@")
	if !found || strings.TrimSpace(generation) == "" {
		return fmt.Errorf("ceph: %q names no generation to unmark", image)
	}

	// BEFORE ANYTHING IS SAID OF IT: a completion root holds a name of its own that nothing promotes.
	if _, ok := ParseGeneration(generation); !ok {
		return fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	lock, lockErr := c.TakePublishLock(ctx, time.Now())
	if lockErr != nil {
		return fmt.Errorf("ceph: could not unmark %s because the publish lock is held; a "+
			"reap, verification, or publish is in progress: %w", image, lockErr)
	}

	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
		defer cancel()

		if releaseErr := lock.Release(releaseCtx); releaseErr != nil && err == nil {
			err = releaseErr
		}
	}()

	// SAID BEFORE ANYTHING IS TAKEN BACK, so a verification that runs now cannot record over it (#2497). Of a name no
	// snapshot holds there is nothing to say, and one that cannot be told may hold one.
	if _, found, err := c.snapshotID(ctx, name, generation); err != nil || found {
		if err := c.setGenerationMeta(ctx, WithdrawnKey, name, generation,
			time.Now().UTC().Format(time.RFC3339)+"/"+rand.Text()); err != nil {
			return fmt.Errorf("ceph: %s was not unpromoted: %w", image, err)
		}
	}

	// WHAT IT IS OWED FIRST: a refresh would otherwise verify again what a person took back.
	if err := c.forgiveVerification(ctx, name, generation); err != nil {
		return err
	}

	if _, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "remove", name,
		VerifiedKey+"."+generation); err != nil {
		if isNoSuchFile(err) {
			return nil
		}

		return fmt.Errorf("ceph: withdraw the verification of %s: %w", image, err)
	}

	return nil
}

// NewestVerified resolves an image to the most recent generation that passed,
// without filtering by guest contract. Operator commands use this to describe the
// publication history; a node launch uses NewestVerifiedForContract instead.
//
// BY BUILD TIME, NOT BY WHEN IT WAS VERIFIED. Re-verifying an older generation — the
// obvious thing to do while investigating a bad one — would otherwise promote it over
// a newer one that has been serving jobs for a week.
//
// NOT FOUND IS NOT AN ERROR here, and the caller must not treat it as one: a fleet
// whose newest generations have all failed verification has nothing to resolve to,
// and the honest answer is to say so rather than to fall back to something unproven.
func (c *Client) NewestVerified(ctx context.Context, image string) (Generation, bool, error) {
	return c.newestVerified(ctx, image, "")
}

// NewestVerifiedForContract resolves an image to the newest verified generation
// that speaks one exact host/guest protocol.
//
// CONTRACT-RELATIVE SO A ROLLING UPGRADE DOES NOT ADVANCE OLD NODES. A candidate
// binary may publish a newer verified generation while nodes on the prior binary
// are still serving jobs. Those nodes must keep resolving @verified to their newest
// compatible generation rather than booting a guest that will reject their metadata.
func (c *Client) NewestVerifiedForContract(
	ctx context.Context,
	image, contract string,
) (Generation, bool, error) {
	if strings.TrimSpace(contract) == "" {
		return Generation{}, false, fmt.Errorf("ceph: no guest contract to resolve %s against", image)
	}

	return c.newestVerified(ctx, image, contract)
}

// NewestForContract resolves an image to the newest live generation that records
// one exact host/guest protocol, whether or not that generation is verified yet,
// and never one a person took back, which a boot of it would mark again (#2497).
// Upgrade compatibility checks use it to boot-verify an already imported image
// instead of requiring a redundant download.
func (c *Client) NewestForContract(
	ctx context.Context,
	image, contract string,
) (Generation, bool, error) {
	if strings.TrimSpace(contract) == "" {
		return Generation{}, false, fmt.Errorf("ceph: no guest contract to resolve %s against", image)
	}

	return c.selectGeneration(ctx, image, contract, func(marks generationMarks) bool {
		return marks.verified || !marks.withdrawn
	})
}

func (c *Client) newestVerified(ctx context.Context, image, contract string) (Generation, bool, error) {
	return c.selectGeneration(ctx, image, contract, func(marks generationMarks) bool { return marks.verified })
}

// generationMarks is what a generation records of its verification: that it passed one, that a person took it back,
// and the node that owes it one.
type generationMarks struct {
	verified, withdrawn bool
	owedBy              string
}

// owedBy admits a generation node owes a verification, and never one a person took back whose unpromote was cut
// short before it settled that.
func owedBy(node string) func(generationMarks) bool {
	return func(marks generationMarks) bool {
		return marks.owedBy == node && (marks.verified || !marks.withdrawn)
	}
}

// selectGeneration is the newest live generation of image that admit takes, that speaks contract
// where one is named, and that is not another machine's.
func (c *Client) selectGeneration(
	ctx context.Context,
	image, contract string,
	admit func(generationMarks) bool,
) (Generation, bool, error) {
	name, _, _ := strings.Cut(strings.TrimSpace(image), "@")
	if name == "" {
		return Generation{}, false, fmt.Errorf("ceph: no image to resolve")
	}

	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "list", name)
	if err != nil {
		if isNoSuchFile(err) {
			return Generation{}, false, nil
		}

		return Generation{}, false, fmt.Errorf("ceph: read the verifications of %s/%s: %w",
			c.cfg.ImagePool, name, err)
	}

	// INTERSECTED WITH THE SNAPSHOTS THAT ACTUALLY EXIST.
	//
	// A verification key is not proof the generation is still there. A reap that
	// removed a snapshot and failed to remove its key, or one that raced a verify,
	// leaves a key describing nothing -- and resolving `@verified` from metadata
	// alone then points every launch at a generation that is gone. The clone fails,
	// and the message is about a missing snapshot rather than about the alias that
	// chose it.
	existing, err := c.Generations(ctx, name)
	if err != nil {
		return Generation{}, false, err
	}

	live := make(map[string]bool, len(existing))
	for _, gen := range existing {
		live[gen.Name] = true
	}

	marked := map[string]generationMarks{}
	contracts := map[string]string{}
	arches := parseGenerationArches(out)

	// THE TABLE IS PARSED RATHER THAN ASKED PER KEY, because the generations are not
	// known in advance. `image-meta list` prints a heading and then `key<spaces>value`
	// rows. Contract values carry no whitespace, but trimming the remainder also
	// tolerates the table alignment RBD adds.
	for _, line := range strings.Split(string(out), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}

		if generation, isVerification := strings.CutPrefix(key, VerifiedKey+"."); isVerification {
			marks := marked[generation]
			marks.verified = true
			marked[generation] = marks

			continue
		}

		if generation, isWithdrawal := strings.CutPrefix(key, WithdrawnKey+"."); isWithdrawal {
			marks := marked[generation]
			marks.withdrawn = true
			marked[generation] = marks

			continue
		}

		if generation, isOwed := strings.CutPrefix(key, OwedKey+"."); isOwed {
			marks := marked[generation]
			marks.owedBy = strings.TrimSpace(value)
			marked[generation] = marks

			continue
		}

		if generation, isContract := strings.CutPrefix(key, GuestContractKey+"."); isContract {
			if _, isGeneration := ParseGeneration(generation); isGeneration {
				contracts[generation] = strings.TrimSpace(value)
			}
		}
	}

	var (
		newest Generation
		found  bool
	)

	for generation := range live {
		gen, _ := ParseGeneration(generation)

		if !admit(marked[gen.Name]) {
			continue
		}
		if contract != "" && contracts[gen.Name] != contract {
			continue
		}
		// NEVER ANOTHER MACHINE'S (ADR-022). One that records none resolves as it
		// always did, on any host.
		if c.otherMachine(arches[gen.Name]) {
			continue
		}

		if !found || gen.Built.After(newest.Built) {
			newest, found = gen, true
		}
	}

	return newest, found, nil
}

// RecordVerification records a generation's kernel pairing and its verification
// together, under the publish lock, having proved the generation still exists.
//
// THREE THINGS THAT WERE SEPARATE AND HAD TO STOP BEING.
//
// The two writes were unordered against reaping. A reap landing between them
// leaves a generation VERIFIED BUT UNPAIRED -- every node takes it up through
// `@verified` and each boots it against its own kernel -- which is the exact state
// the write order was chosen to prevent. Holding the publish lock is what makes
// the pair indivisible with respect to the only thing that removes generations.
//
// And neither write proved the generation was still there. Both validate the NAME
// and nothing else, so a reap completing first left both keys recreated for a
// snapshot that no longer exists. The existence check happens under the lock, so
// it cannot go stale between the check and the writes.
//
// AN EMPTY KERNEL IS NOT ALWAYS BENIGN, which is why the caller says which case it
// is rather than this inferring it. "Already paired" needs no write; "this node's
// kernel is not one billet manages" means the generation would become @verified
// with nothing recorded -- and every node resolving that alias then boots it
// against whatever it happens to be configured with, which is the state this
// function exists to prevent. The second case is refused unless the caller has
// been told to allow it.
//
// AGAINST THE GENERATION THAT WAS PROBED (#2497): its name must still hold the snapshot it held then, and nobody
// may have taken it back since (stillStands).
//
// owedBy names the node a verification was run for because it owed one (OwedKey), empty for one a
// person asked for: it is recorded only while the node still owes it, or a person who took the
// generation back while its probe booted would find it verified again.
func (c *Client) RecordVerification(
	ctx context.Context,
	probed Probed,
	kernel, guestContract string,
	paired, allowUnpaired bool,
	owedBy string,
	at time.Time,
) (err error) {
	image, generation := probed.Image, probed.Generation

	// ONE CLUSTER FOR EVERY STEP (#2369): what it reads and what it changes or removes are answered by the
	// cluster it began on.
	ctx, pinErr := c.pinOperation(ctx)
	if pinErr != nil {
		return pinErr
	}

	if kernel == "" && !paired && !allowUnpaired {
		return fmt.Errorf("ceph: %s@%s booted, but the kernel that proved it is not one "+
			"billet manages, so nothing can record which kernel this generation needs. "+
			"Marking it verified would publish it to every node through @verified, and each "+
			"would boot it against whatever it is configured with -- which is the mismatch "+
			"that fails inside a job rather than at launch. Pull the image so its kernel is "+
			"installed and paired, or pass --allow-unpaired if every node in this deployment "+
			"is configured with the same kernel", image, generation)
	}

	if err := checkCloneName(image); err != nil {
		return err
	}

	if _, ok := ParseGeneration(generation); !ok {
		return fmt.Errorf("ceph: %q is not a generation billet published", generation)
	}

	lock, lockErr := c.TakePublishLock(ctx, at)
	if lockErr != nil {
		return fmt.Errorf("ceph: could not record the verification of %s@%s because the "+
			"publish lock is held; a reap or a publish is in progress and recording now "+
			"could describe a generation it is removing: %w", image, generation, lockErr)
	}

	defer func() {
		// ON A CONTEXT STRIPPED OF CANCELLATION, because a leaked publish lock blocks
		// every publisher on every node for hours.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.wait)
		defer cancel()

		// REPORTED WHEN NOTHING ELSE FAILED, which ImportGeneration already does and
		// these did not. Release stops the heartbeat before removing the lock, so a
		// transient failure leaves every publish, verification and reap on every node
		// blocked until StaleLockAfter -- six hours -- while the command that caused
		// it printed success.
		if releaseErr := lock.Release(releaseCtx); releaseErr != nil && err == nil {
			err = releaseErr
		}
	}()

	// PROVED UNDER THE LOCK. Checked before taking it, this would be a fact about a
	// moment that has passed.
	id, found, err := c.snapshotID(ctx, image, generation)
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("ceph: %s@%s no longer exists, so there is nothing to record a "+
			"verification against. It was removed while it was being verified -- the probe "+
			"still booted because a clone outlives the snapshot it came from", image, generation)
	}

	if id != probed.Snapshot {
		return fmt.Errorf("ceph: %s@%s is another generation than the one that was verified: it was removed "+
			"and its name used again while the probe ran, so nothing is recorded of it", image, generation)
	}

	if err := c.stillStands(ctx, probed, owedBy != ""); err != nil {
		return err
	}

	if owedBy != "" {
		if err := c.stillOwed(ctx, image, generation, owedBy); err != nil {
			return err
		}
	}

	// THE PAIRING FIRST, so a failure between the two leaves the generation
	// unverified rather than verified-and-unpaired. Unverified is a state nothing
	// acts on; verified-and-unpaired is one every node acts on wrongly.
	if kernel != "" {
		if err := c.SetKernel(ctx, image, generation, kernel); err != nil {
			return err
		}
	}

	// THE CONTRACT BEFORE THE VERIFICATION, for the same reason as the kernel.
	// A verified generation without it cannot be judged during an upgrade; writing
	// the verification first would let the fleet take up a generation while the
	// compatibility fact its next binary depends on is still absent.
	if err := c.SetGuestContract(ctx, image, generation, guestContract); err != nil {
		return err
	}

	return c.markVerified(ctx, image, generation, at)
}

// stillStands refuses a verification a person's unpromote crossed, read while its caller holds the publish lock. A
// billet older than WithdrawnKey only removes the mark, so a mark that was there and is not says the same. One nobody
// asked for, run because it was owed, is refused over any unpromote, whenever it was.
func (c *Client) stillStands(ctx context.Context, probed Probed, owed bool) error {
	fields, err := c.generationFields(ctx, probed.Image, probed.Generation)
	if err != nil {
		return err
	}

	_, verified := fields[VerifiedKey]
	withdrawn := fields[WithdrawnKey]

	if (withdrawn != "" && withdrawn != probed.Withdrawal) || (probed.Verified && !verified) {
		return fmt.Errorf("ceph: %s@%s passed, and is not marked verified: it was unpromoted while its probe ran; "+
			"`billet images verify` by hand marks it", probed.Image, probed.Generation)
	}

	if owed && withdrawn != "" && !verified {
		return fmt.Errorf("ceph: %s@%s passed, and is not marked verified: it was unpromoted; `billet images "+
			"verify` by hand marks it", probed.Image, probed.Generation)
	}

	return nil
}

// stillOwed refuses unless node owes image@generation a verification, read while its caller holds
// the publish lock.
func (c *Client) stillOwed(ctx context.Context, image, generation, node string) error {
	out, err := c.rbdCmd(ctx, false, "-p", c.cfg.ImagePool, "image-meta", "get", image, OwedKey+"."+generation)
	if err != nil && !isNoSuchFile(err) {
		return fmt.Errorf("ceph: read the verification %s@%s is owed: %w", image, generation, err)
	}

	if err != nil || strings.TrimSpace(string(out)) != node {
		return fmt.Errorf("ceph: %s@%s passed, and is not marked verified: the verification %s owed it was "+
			"settled while it ran, by an unpromote or by another verification of it; `billet images verify` "+
			"by hand marks it", image, generation, node)
	}

	return nil
}
