package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/api/apiwire"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// removalPlace is where runHomes' homes are.
const removalPlace = "efs us-west-2 fs-0123456789abcdef0"

// The access points removals in these tests are bound to.
const (
	targetA = "fsap-0123456789abcdef1"
	targetB = "fsap-0123456789abcdef2"
)

// runHomes is the homes a run of an EFS removal asks: the target it finds, each target the file system
// holds and its removal tag, and every send it was asked, each checked against the window its removal
// recorded before it.
type runHomes struct {
	mu sync.Mutex

	a *alloc.Allocator
	// now is the clock the run records its windows on, nil where a test reads no window.
	now    func() time.Time
	target string
	// targetErr fails every search for the owner's target; asked counts them, and owners says whose.
	targetErr error
	asked     int
	owners    []agentauth.Owner
	held      map[string]bool
	tags      map[string]string
	// authorizeErr fails every tag; authorityErr every read of one; afterAuthorize is run once a tag
	// is written, holding the lock.
	authorizeErr error
	authorityErr error
	// unknownSaid answers every read could-not-tell with no error, as no reader should; reads counts the
	// reads that got past authorityErr.
	unknownSaid    bool
	reads          int
	afterAuthorize func(h *runHomes)
	// stillThere is how many more deletes EFS still describes a target after, untaken;
	// goneButDescribed how many take it and still answer it described.
	stillThere       int
	goneButDescribed int
	authorized       []string
	readied          []string
	deleted          []string
	// outside is every send whose deadline was not before the window its removal recorded.
	outside []string
}

// inWindow records what was sent with ctx unless the open removal of owner 9/10 recorded a window, on
// the run's clock, that ends at least a step's bound from now and after ctx's deadline: a step sent
// under a window an earlier step recorded, or none, is recorded, and so is a removal that could not
// be read.
func (h *runHomes) inWindow(ctx context.Context, what string) {
	if h.a == nil {
		return
	}

	deadline, bounded := ctx.Deadline()

	r, found, err := h.a.OpenHomeRemoval(context.Background(), 9, 10)
	if err != nil || !found {
		h.mu.Lock()
		h.outside = append(h.outside, fmt.Sprintf("%s (no open removal: %t, %v)", what, found, err))
		h.mu.Unlock()

		return
	}

	// THE DEADLINE ON ITS OWN, by the wall clock it runs on: a send's context neither ended nor past a
	// step's bound from now.
	if left := time.Until(deadline); ctx.Err() != nil || bounded && (left <= 0 || left > removalStepBound) {
		h.mu.Lock()
		h.outside = append(h.outside, fmt.Sprintf("%s (deadline %s away, %v, a step's bound %s)", what,
			time.Until(deadline), ctx.Err(), removalStepBound))
		h.mu.Unlock()
	}

	until, err := time.Parse(time.RFC3339Nano, r.AttemptedUntil)
	if !bounded || err != nil || !deadline.Before(until) || until.Before(h.now().Add(removalStepFence-
		time.Second)) {
		h.mu.Lock()
		h.outside = append(h.outside, fmt.Sprintf("%s (deadline %v %t, window %q at %s)", what, deadline, bounded,
			r.AttemptedUntil, h.now()))
		h.mu.Unlock()
	}
}

func (h *runHomes) RemovalTarget(_ context.Context, owner agentauth.Owner) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.asked++
	h.owners = append(h.owners, owner)

	return h.target, h.targetErr
}

func (*runHomes) Where() string      { return removalPlace }
func (*runHomes) FileSystem() string { return "fs-0123456789abcdef0" }

func (h *runHomes) RemovalAuthority(ctx context.Context, target, authority string,
) (RemovalAuthority, string, error) {
	h.inWindow(ctx, "a read of "+target)

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.authorityErr != nil {
		return authorityUnknown, "", h.authorityErr
	}

	h.reads++

	if h.unknownSaid {
		return authorityUnknown, "", nil
	}

	tag, tagged := h.tags[target]

	switch {
	case !h.held[target]:
		return authorityGone, "", nil
	case !tagged:
		return authorityMissing, "", nil
	case authority != "" && tag == authority:
		return authorityHeld, "", nil
	default:
		return authorityOther, tag, nil
	}
}

func (h *runHomes) AuthorizeRemoval(ctx context.Context, target, authority string) error {
	h.inWindow(ctx, "a tag of "+target)

	h.mu.Lock()
	defer h.mu.Unlock()

	h.authorized = append(h.authorized, target+" "+authority)

	switch {
	case h.authorizeErr != nil:
		return h.authorizeErr
	case !h.held[target]:
		return errors.New("AccessPointNotFound")
	}

	if h.tags == nil {
		h.tags = map[string]string{}
	}

	h.tags[target] = authority

	if h.afterAuthorize != nil {
		h.afterAuthorize(h)
	}

	return nil
}

func (h *runHomes) RemovalHome(ctx context.Context, owner agentauth.Owner, removal, target string,
) (nodeapi.HomeDelivery, bool, error) {
	h.inWindow(ctx, "a home of "+target)

	h.mu.Lock()
	defer h.mu.Unlock()

	h.readied = append(h.readied, removal+" "+target)

	if !h.held[target] {
		return nodeapi.HomeDelivery{}, true, nil
	}

	return nodeapi.HomeDelivery{Backend: config.HomesEFS, Owner: nodeapi.HomeOwner{Org: owner.Org, User: owner.User},
		EFS: &nodeapi.EFSHomeDelivery{
			FileSystem: "fs-0123456789abcdef0", Region: "us-west-2", AccessPoint: target,
			AccessPointARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + target,
			MountTargets:   []string{"10.2.1.10"}, UID: 1000000000, AccessKeyID: "ASIAEXAMPLEEXAMPLE12",
			SecretAccessKey: nodeapi.NewCredential("removal-secret-padding"),
			SessionToken:    nodeapi.NewCredential("removal-token-padding"),
			ExpiresAt:       h.expiry(),
		}}, false, nil
}

// expiry is when a credential the homes mint now expires: an hour on the run's clock, or a fixed
// instant where the homes read no clock.
func (h *runHomes) expiry() time.Time {
	if h.now == nil {
		return time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	}

	return h.now().Add(time.Hour)
}

func (h *runHomes) DeleteHome(ctx context.Context, target, authority string) (bool, error) {
	h.inWindow(ctx, "a delete of "+target)

	h.mu.Lock()
	defer h.mu.Unlock()

	// EVERY DELETE ASKED, whatever the fake then answers, so a test's "nothing deleted" is nothing asked.
	h.deleted = append(h.deleted, target)

	switch {
	case !h.held[target]:
		return true, nil
	case h.tags[target] != authority:
		return false, errRemovalNotHeld
	}

	if h.stillThere > 0 {
		h.stillThere--

		return false, nil
	}

	delete(h.held, target)

	if h.goneButDescribed > 0 {
		h.goneButDescribed--

		return false, nil
	}

	return true, nil
}

// emptyAnswer is one answer a runEmptier gives: a reply, or an error.
type emptyAnswer struct {
	reply HomeEmptyReply
	err   error
}

// runEmptier is the control plane's emptying: each ask in order, answered by answers in order, then
// by node-a's emptied; onAsk is run with each ask before it is answered.
type runEmptier struct {
	mu      sync.Mutex
	answers []emptyAnswer
	asks    []HomeEmptyAsk
	onAsk   func(ask HomeEmptyAsk)
	// unbounded is every ask sent with no deadline, or one past a step's bound from now.
	unbounded []string
}

func (e *runEmptier) empty(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error) {
	e.mu.Lock()
	e.asks = append(e.asks, ask)

	if deadline, bounded := ctx.Deadline(); !bounded || time.Until(deadline) > removalStepBound {
		e.unbounded = append(e.unbounded, fmt.Sprintf("ask %d (deadline %v, %t)", len(e.asks), deadline, bounded))
	}

	answer := emptyAnswer{reply: HomeEmptyReply{Node: "node-a",
		Answer: &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyDone, Removed: 3}}}
	if len(e.answers) > 0 {
		answer, e.answers = e.answers[0], e.answers[1:]
	}

	onAsk := e.onAsk
	e.mu.Unlock()

	if onAsk != nil {
		onAsk(ask)
	}

	if err := ctx.Err(); err != nil {
		return HomeEmptyReply{}, err
	}

	return answer.reply, answer.err
}

// runFixture is a removal of owner 9/10's home bound to targetA, run against runHomes and a runEmptier
// over one clock, which the ledger reads too and every wait moves on.
type runFixture struct {
	a       *alloc.Allocator
	db      *state.DB
	clock   *tokenClock
	homes   *runHomes
	emptier *runEmptier

	mu    sync.Mutex
	slept []time.Duration
}

func newRunFixture(t *testing.T) *runFixture {
	t.Helper()

	// THE WALL CLOCK'S INSTANT TO BEGIN WITH, so a deadline taken from it is comparable with a window
	// the run records on this one, which only moves on.
	clock := &tokenClock{t: time.Now().UTC()}
	_, a, _, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)})

	probedAt(t, a, "node-a", nodeapi.VersionHomeEmpty)

	return &runFixture{a: a, db: db, clock: clock, emptier: &runEmptier{},
		homes: &runHomes{a: a, now: clock.now, target: targetA, held: map[string]bool{targetA: true, targetB: true}}}
}

func (f *runFixture) run() efsRemoval {
	return efsRemoval{ledger: f.a, homes: f.homes, empty: f.emptier.empty, now: f.clock.now,
		sleep: func(ctx context.Context, d time.Duration) error {
			f.mu.Lock()
			f.slept = append(f.slept, d)
			f.mu.Unlock()

			if d > 0 {
				f.clock.advance(d)
			}

			return ctx.Err()
		}}
}

func (f *runFixture) remove(t *testing.T) (alloc.HomeRemoval, error) {
	t.Helper()

	return f.run().remove(t.Context(), 9, 10, "operator ana")
}

// past moves the clock past every window a run may have recorded.
func (f *runFixture) past() { f.clock.advance(removalStepFence + time.Second) }

// staged is owner 9/10's removal bound to targetA, moved to phase by an earlier run whose window has
// passed, as a run that ended or a restored ledger leaves it.
func (f *runFixture) staged(t *testing.T, phase string) alloc.HomeRemoval {
	t.Helper()

	ctx := t.Context()

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if phase != alloc.HomeRemovalAdmitted {
		if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, targetA, "earlier", f.clock.now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}

		if err := f.a.MarkHomeRemovalEmptied(ctx, r.ID, targetA, "earlier", "emptied before"); err != nil {
			t.Fatal(err)
		}
	}

	if phase == alloc.HomeRemovalDeleting {
		if err := f.a.ClaimHomeRemovalDeleting(ctx, r.ID, targetA, "earlier", f.clock.now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	f.past()

	return removalOf(t, f.a, 10, r.ID)
}

// probedAt registers node at wire, and records its probe of the homes' file system, reaching it.
func probedAt(t *testing.T, a *alloc.Allocator, node string, wire int) {
	t.Helper()

	probedWith(t, a, node, wire, nodeapi.ProbeReached)
}

// probedWith registers node at wire, and records its probe of the homes' file system as outcome.
func probedWith(t *testing.T, a *alloc.Allocator, node string, wire int, outcome string) {
	t.Helper()

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: node, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: wire, WireVersion: wire, RunsWorkspaces: true,
		BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true, Incarnation: "inc-" + node,
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: node, Incarnation: "inc-" + node,
		FileSystem: "fs-0123456789abcdef0", Targets: []alloc.EFSHomeProbeTarget{{
			Target: netip.MustParseAddr("10.2.1.10"), Outcome: outcome}}}); err != nil {
		t.Fatalf("RecordEFSHomeProbe: %v", err)
	}
}

// removalOf reads owner 9/user's removal id back.
func removalOf(t *testing.T, a *alloc.Allocator, user int64, id string) alloc.HomeRemoval {
	t.Helper()

	got, found, err := a.HomeRemoval(t.Context(), id)
	if err != nil || !found || got.User != user {
		t.Fatalf("removal %s of owner 9/%d: %+v, %t, %v", id, user, got, found, err)
	}

	return got
}

// runAuthorityRe is a run's own authority on its removal's access point: the removal's id, then 128
// random bits of the run's.
var runAuthorityRe = regexp.MustCompile(`^[0-9a-f]{32}\.[0-9a-f]{32}$`)

// AN EFS HOME'S REMOVAL IS ADMITTED ONLY WHERE A NODE CAN CARRY IT OUT, AND BOUND TO WHAT IT FINDS
// (#1465): with no node at the emptying's wire that proved it reaches the file system nothing is
// opened, since an open removal holds the owner's starts; nor when its target could not be found; and
// an owner holding none has nothing to remove, done at once, nothing asked of a node.
func TestAnEFSHomesRemovalIsAdmittedOnlyWhereItCanBeCarriedOut(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Now().UTC()}
	_, a, _, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)})
	ctx := t.Context()
	homes := &runHomes{a: a, target: targetA, held: map[string]bool{targetA: true}}
	emptier := &runEmptier{}
	run := efsRemoval{ledger: a, homes: homes, empty: emptier.empty, now: clock.now,
		sleep: func(context.Context, time.Duration) error { return nil }}

	probedAt(t, a, "older", nodeapi.VersionHomeEmpty-1)
	probedWith(t, a, "unreaching", nodeapi.VersionHomeEmpty, nodeapi.ProbeUnreachable)

	if r, err := run.remove(ctx, 9, 10, "operator ana"); !errors.Is(err, ErrHomeRemovalUnavailable) ||
		!strings.Contains(err.Error(), fmt.Sprintf("wire %d", nodeapi.VersionHomeEmpty)) || r.ID != "" {
		t.Fatalf("with no node at the emptying's wire that reached the file system: %+v, %v; want unavailable, "+
			"nothing opened", r, err)
	}

	if _, open, err := a.OpenHomeRemoval(ctx, 9, 10); err != nil || open || homes.asked != 0 {
		t.Fatalf("an unavailable removal opened %t (%v), its target asked %d times", open, err, homes.asked)
	}

	probedAt(t, a, "current", nodeapi.VersionHomeEmpty)

	homes.targetErr = errors.New("the listing was cut short")

	if r, err := run.remove(ctx, 9, 10, "operator ana"); err == nil || r.ID != "" {
		t.Fatalf("a target not found: %+v, %v; want refused, nothing opened", r, err)
	}

	homes.targetErr, homes.target = nil, ""

	none, err := run.remove(ctx, 9, 11, "operator ana")
	if err != nil || none.Open || !strings.Contains(none.Detail, "nothing to remove") || len(emptier.asks) != 0 ||
		len(homes.authorized) != 0 {
		t.Fatalf("an owner holding no access point: %+v, %v, %d asks, tagged %v; want it done, nothing to remove, "+
			"nothing sent", none, err, len(emptier.asks), homes.authorized)
	}
}

// A RUN EMPTIES ITS OWN ACCESS POINT, THEN DELETES IT, EACH STEP INSIDE THE WINDOW IT RECORDED (#1465):
// the access point tagged with the run's own authority; a node asked to empty the home through that
// access point and no other, until its answer is emptied; only then the access point, and no other,
// deleted, asked again while EFS still describes it, and the removal done once it is gone by id.
// Every send's deadline falls before the window recorded for it, which an abandon waits out.
func TestARunEmptiesItsOwnAccessPointThenDeletesItInsideEachWindow(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	f.homes.stillThere = 1
	f.emptier.answers = []emptyAnswer{{reply: HomeEmptyReply{Node: "node-a",
		Answer: &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyPartial, Removed: 900}}}}

	// EACH ASK SENT ONLY ONCE ITS WINDOW IS RECORDED PAST IT, and only while the tag is the run's.
	var asked []string

	f.emptier.onAsk = func(ask HomeEmptyAsk) {
		r := removalOf(t, f.a, 10, ask.Removal)
		until, err := time.Parse(time.RFC3339Nano, r.AttemptedUntil)

		// EACH STEP'S OWN WINDOW: the next is sent most of a window later, so one sent under this one's
		// window is outside it.
		defer f.clock.advance(removalStepBound)

		f.homes.mu.Lock()
		tag := f.homes.tags[targetA]
		f.homes.mu.Unlock()

		asked = append(asked, fmt.Sprintf("%s %s %t %t", ask.Home.AccessPoint, ask.FileSystem,
			err == nil && ask.NotAfter.Before(until), runAuthorityRe.MatchString(tag) &&
				tag == ask.Removal+"."+ask.Run && r.Run == ask.Run))
	}

	r, err := f.remove(t)
	if err != nil || r.Open {
		t.Fatalf("remove: %+v, %v; want it done", r, err)
	}

	want := targetA + " fs-0123456789abcdef0 true true"
	if !slices.Equal(asked, []string{want, want}) {
		t.Errorf("asked %v; want the home emptied twice through %s, each inside its window under the run's tag",
			asked, targetA)
	}

	if !slices.Equal(f.homes.deleted, []string{targetA, targetA}) {
		t.Errorf("deleted %v; want %s alone, asked again while it was still described", f.homes.deleted, targetA)
	}

	if len(f.homes.outside) != 0 || len(f.emptier.unbounded) != 0 {
		t.Errorf("sent outside its window: %v; asks unbounded: %v", f.homes.outside, f.emptier.unbounded)
	}

	if !strings.Contains(r.Detail, "deleted and proved gone by id") || r.Abandoned {
		t.Errorf("the removal reads %+v; want it done on the access point's proof", r)
	}

	if len(f.homes.authorized) != 1 || !strings.HasPrefix(f.homes.authorized[0], targetA+" "+r.ID+".") {
		t.Errorf("tagged %v; want %s tagged once with this run's authority", f.homes.authorized, targetA)
	}
}

// A STEP IS SENT ONLY WHILE THE ACCESS POINT CARRIES THIS RUN'S TAG (#1465): an abandon that took it off,
// another run's, or a read that could not tell, each before the home is emptied and before the access
// point is deleted, stops the run with nothing more sent, the removal open, saying why.
func TestAStepIsSentOnlyWhileTheAccessPointCarriesThisRunsTag(t *testing.T) {
	t.Parallel()

	takes := map[string]struct {
		take func(h *runHomes)
		says string
	}{
		"untagged":      {func(h *runHomes) { delete(h.tags, targetA) }, "an abandon took it off"},
		"another run's": {func(h *runHomes) { h.tags[targetA] = strings.Repeat("c", 32) + ".x" }, "another authority"},
		"could not be told": {func(h *runHomes) { h.authorityErr = errors.New("ThrottlingException") },
			"could not be told"},
	}

	for name, take := range takes {
		for _, before := range []string{"emptying", "deleting"} {
			t.Run(name+" before "+before, func(t *testing.T) {
				t.Parallel()

				f := newRunFixture(t)

				if before == "emptying" {
					f.homes.afterAuthorize = take.take
				} else {
					f.emptier.onAsk = func(HomeEmptyAsk) {
						f.homes.mu.Lock()
						take.take(f.homes)
						f.homes.mu.Unlock()
					}
				}

				r, err := f.remove(t)
				if err == nil || !strings.Contains(err.Error(), take.says) || !r.Open ||
					!strings.Contains(r.Detail, take.says) {
					t.Fatalf("remove: %+v, %v; want it open, saying %q", r, err, take.says)
				}

				wantAsks := map[string]int{"emptying": 0, "deleting": 1}[before]
				if len(f.emptier.asks) != wantAsks || len(f.homes.deleted) != 0 {
					t.Errorf("asked %d emptyings and deleted %v; want %d and nothing", len(f.emptier.asks),
						f.homes.deleted, wantAsks)
				}
			})
		}
	}
}

// A TAG THAT COULD NOT BE TOLD WRITTEN STOPS THE RUN BEFORE ANYTHING IS SENT (#1465), the removal open,
// saying so; run again once its window passed, it goes on.
func TestATagThatCouldNotBeToldStopsTheRunBeforeAnythingIsSent(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	f.homes.authorizeErr = errors.New("ThrottlingException")

	r, err := f.remove(t)
	if err == nil || !r.Open || len(f.emptier.asks) != 0 || len(f.homes.readied) != 0 || len(f.homes.deleted) != 0 {
		t.Fatalf("remove: %+v, %v, %d asks, readied %v, deleted %v; want it open, nothing sent", r, err,
			len(f.emptier.asks), f.homes.readied, f.homes.deleted)
	}

	f.homes.authorizeErr = nil
	f.past()

	if r, err := f.remove(t); err != nil || r.Open {
		t.Fatalf("run again: %+v, %v; want it done", r, err)
	}
}

// ONLY AN EMPTIED ANSWER MOVES A REMOVAL ON (#1465): a home a node found an entry in it could not remove,
// and an answer of an outcome billet does not define, each stop the run, nothing deleted, the removal
// admitted still.
func TestOnlyAnEmptiedAnswerMovesARemovalOn(t *testing.T) {
	t.Parallel()

	for name, outcome := range map[string]string{"stuck": nodeapi.HomeEmptyStuck, "undefined": "",
		"another word": "removed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			f.emptier.answers = []emptyAnswer{{reply: HomeEmptyReply{Node: "node-a",
				Answer: &nodeapi.HomeEmptiedAnswer{Outcome: outcome}}}}

			r, err := f.remove(t)
			if err == nil || !r.Open || r.Phase != alloc.HomeRemovalAdmitted || len(f.homes.deleted) != 0 {
				t.Fatalf("remove: %+v, %v, deleted %v; want it open and admitted, nothing deleted", r, err,
					f.homes.deleted)
			}
		})
	}
}

// A NODE THAT CAN EMPTY A HOME IS REACHED HOWEVER MANY FAIL BEFORE IT (#1465): one that did not answer is
// followed by the next after it, asked only once the last one's window has passed, so no two nodes
// empty one home at once.
func TestANodeThatCanEmptyAHomeIsReachedHoweverManyFailBeforeIt(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	f.emptier.answers = []emptyAnswer{
		{reply: HomeEmptyReply{Node: "node-a", Unanswered: "node node-a did not answer its emptying"}},
		{reply: HomeEmptyReply{Node: "node-b", Unanswered: "node node-b could not tell what became of the home"}},
	}

	var overlapped []string

	var last time.Time

	f.emptier.onAsk = func(ask HomeEmptyAsk) {
		if now := f.clock.now(); !last.IsZero() && now.Before(last) {
			overlapped = append(overlapped, fmt.Sprintf("asked at %s before %s", now, last))
		}

		last = ask.NotAfter
	}

	r, err := f.remove(t)
	if err != nil || r.Open {
		t.Fatalf("remove: %+v, %v; want it done", r, err)
	}

	var after []string
	for _, ask := range f.emptier.asks {
		after = append(after, ask.After)
	}

	if !slices.Equal(after, []string{"", "node-a", "node-b"}) {
		t.Errorf("each ask came after %q; want the node last asked passed over", after)
	}

	if len(overlapped) != 0 {
		t.Errorf("a node was asked inside the last one's window: %v", overlapped)
	}
}

// A REMOVAL WHOSE ACCESS POINT IS GONE IS DONE ONLY WHERE ITS DELETE WAS CLAIMED (#1465): admitted, or
// emptied with no delete of it ever claimed, whoever took the access point away the files may remain,
// so the run says to abandon it, nothing sent; deleting, an earlier run's delete landed with its answer
// lost, and the run records it done, nothing sent again.
func TestARemovalWhoseAccessPointIsGoneIsDoneOnlyWhereItsDeleteWasClaimed(t *testing.T) {
	t.Parallel()

	for _, phase := range []string{alloc.HomeRemovalAdmitted, alloc.HomeRemovalEmptied, alloc.HomeRemovalDeleting} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			f.staged(t, phase)
			delete(f.homes.held, targetA)

			got, err := f.remove(t)
			if len(f.emptier.asks) != 0 || len(f.homes.deleted) != 0 || len(f.homes.authorized) != 0 {
				t.Errorf("asked %d emptyings, deleted %v, tagged %v; want nothing sent", len(f.emptier.asks),
					f.homes.deleted, f.homes.authorized)
			}

			if phase == alloc.HomeRemovalDeleting {
				if err != nil || got.Open || !strings.Contains(got.Detail, "whose delete this removal claimed") {
					t.Fatalf("remove: %+v, %v; want it done on its claimed delete", got, err)
				}

				return
			}

			if !errors.Is(err, ErrHomeUnreachable) || !got.Open {
				t.Fatalf("remove: %+v, %v; want it open, to be abandoned", got, err)
			}
		})
	}
}

// A RUN PROVES THE HOME EMPTY ITSELF BEFORE IT DELETES (#1465): a removal the ledger says was emptied,
// as one put back by a restore may, is emptied again through its access point before the delete, and
// a home that answers it holds an entry is never deleted.
func TestARunProvesTheHomeEmptyItselfBeforeItDeletes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		phase string
		stuck bool
	}{
		{alloc.HomeRemovalEmptied, false}, {alloc.HomeRemovalEmptied, true},
		{alloc.HomeRemovalDeleting, false}, {alloc.HomeRemovalDeleting, true},
	} {
		stuck := tc.stuck

		t.Run(tc.phase+map[bool]string{false: ", emptied", true: ", stuck"}[stuck], func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			f.staged(t, tc.phase)

			if stuck {
				f.emptier.answers = []emptyAnswer{{reply: HomeEmptyReply{Node: "node-a",
					Answer: &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyStuck, Removed: 1}}}}
			}

			var deletedAtAsk []int

			f.emptier.onAsk = func(HomeEmptyAsk) {
				f.homes.mu.Lock()
				deletedAtAsk = append(deletedAtAsk, len(f.homes.deleted))
				f.homes.mu.Unlock()
			}

			got, err := f.remove(t)

			if !slices.Equal(deletedAtAsk, []int{0}) {
				t.Errorf("deletes before each ask: %v; want the home asked once, before any delete", deletedAtAsk)
			}

			if stuck {
				if err == nil || !got.Open || len(f.homes.deleted) != 0 {
					t.Fatalf("remove: %+v, %v, deleted %v; want it open, nothing deleted", got, err, f.homes.deleted)
				}

				return
			}

			if err != nil || got.Open || !slices.Equal(f.homes.deleted, []string{targetA}) {
				t.Fatalf("remove: %+v, %v, deleted %v; want it done, %s deleted", got, err, f.homes.deleted, targetA)
			}
		})
	}
}

// A SECOND RUN WHILE ONE RUNS IS REFUSED, AND SAYS NOTHING OVER IT (#1465): its claim refused while the
// first's window holds, it tags nothing and leaves the first's detail as it was.
func TestASecondRunWhileOneRunsIsRefusedAndSaysNothingOverIt(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)

	var (
		second       error
		before, then string
	)

	f.emptier.answers = []emptyAnswer{{reply: HomeEmptyReply{Node: "node-a",
		Answer: &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyPartial, Removed: 1}}}}
	f.emptier.onAsk = func(ask HomeEmptyAsk) {
		if second != nil || len(f.emptier.asks) != 2 {
			return
		}

		before = removalOf(t, f.a, 10, ask.Removal).Detail
		_, second = f.run().remove(t.Context(), 9, 10, "operator bo")
		then = removalOf(t, f.a, 10, ask.Removal).Detail
	}

	r, err := f.remove(t)
	if err != nil || r.Open {
		t.Fatalf("the first run: %+v, %v; want it done", r, err)
	}

	if !errors.Is(second, alloc.ErrHomeRemovalRefused) || !strings.Contains(second.Error(), "another run") {
		t.Errorf("a second run while the first ran: %v; want it refused", second)
	}

	if before == "" || then != before || len(f.homes.authorized) != 1 {
		t.Errorf("the detail went from %q to %q, tagged %v; want the first run's left as it was, tagged once",
			before, then, f.homes.authorized)
	}
}

// revoker is the homes an abandon takes a removal's tag off through.
type revoker struct {
	place   string
	err     error
	revoked []string
	// outside is every untag sent with a context ended, unbounded, or bounded past a removal untag's own.
	outside []string
}

func (r *revoker) Where() string { return r.place }

func (r *revoker) RevokeRemoval(ctx context.Context, target, removal string) error {
	r.revoked = append(r.revoked, target+" "+removal)

	if deadline, bounded := ctx.Deadline(); ctx.Err() != nil || !bounded || time.Until(deadline) > removalUntagBound {
		r.outside = append(r.outside, fmt.Sprintf("an untag (deadline %v, %t, %v)", deadline, bounded, ctx.Err()))
	}

	return r.err
}

// AN EFS REMOVAL'S ABANDON WAITS OUT ITS RUN, THEN TAKES ITS TAG OFF (#1465): refused, nothing untagged,
// while a step of a run may still run; refused, the row open, where its tag could not be taken off;
// and otherwise untagged, then abandoned. One whose file system this control plane no longer reaches is
// refused until its operator says its tag came off by hand.
func TestAnEFSRemovalsAbandonWaitsOutItsRunThenTakesItsTagOff(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, targetA, "run-a", f.clock.now().Add(removalStepFence)); err != nil {
		t.Fatal(err)
	}

	homes := &revoker{place: removalPlace}

	// ITS OWN WAIT, A STEP'S WHOLE WINDOW, after the tag came off; onWait runs within it.
	var (
		waited []time.Duration
		onWait func()
	)

	wait := func(ctx context.Context, d time.Duration) error {
		waited = append(waited, d)

		if onWait != nil {
			onWait()
		}

		f.clock.advance(d)

		return ctx.Err()
	}

	if err := abandonHomeRemoval(ctx, f.a, homes, r.ID, "operator ana", false, f.clock.now, wait); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || len(homes.revoked) != 0 {
		t.Fatalf("an abandon while a run may run: %v after revoking %v; want it refused, nothing revoked", err,
			homes.revoked)
	}

	f.past()
	homes.err = errors.New("ThrottlingException")

	if err := abandonHomeRemoval(ctx, f.a, homes, r.ID, "operator ana", false, f.clock.now, wait); err == nil ||
		!removalOf(t, f.a, 10, r.ID).Open {
		t.Fatalf("an abandon whose untag failed: %v; want it refused, the removal open", err)
	}

	homes.err, homes.revoked = nil, nil

	// THE FAILED ABANDON'S CLAIM PASSED.
	f.clock.advance(abandonHold + time.Second)

	// WHILE THE ABANDON HOLDS THE REMOVAL no run claims it; and a ledger put back meanwhile to the record
	// it first read, as a restore from before its claim leaves it, abandons nothing, no second untag sent.
	before := removalOf(t, f.a, 10, r.ID)

	onWait = func() {
		if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, targetA, "run-b", f.clock.now().Add(removalStepFence)); !errors.Is(err,
			alloc.ErrHomeRemovalRefused) {
			t.Errorf("a run while the abandon held the removal answered %v; want it refused", err)
		}

		if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE home_removals SET run = $1, attempted_until = $2 WHERE id = $3`,
				before.Run, before.AttemptedUntil, r.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := abandonHomeRemoval(ctx, f.a, homes, r.ID, "operator ana", false, f.clock.now, wait); !errors.Is(err,
		alloc.ErrHomeRemovalRefused) || !removalOf(t, f.a, 10, r.ID).Open {
		t.Fatalf("an abandon whose claim a restore took away: %v; want it refused, the removal open", err)
	}

	if len(homes.revoked) != 1 {
		t.Errorf("an abandon whose claim a restore took away revoked %v; want only its first untag", homes.revoked)
	}

	// A TAG A RESTORED LEDGER FORGOT, landing while the abandon waits, is taken off after the wait.
	revokedAtWait := -1
	onWait = func() { revokedAtWait = len(homes.revoked) }
	waited, homes.revoked = nil, nil
	f.past()

	if err := abandonHomeRemoval(ctx, f.a, homes, r.ID, "operator ana", false, f.clock.now, wait); err != nil {
		t.Fatalf("an abandon once no run may run: %v", err)
	}

	if len(waited) != 1 || waited[0] < removalStepFence {
		t.Errorf("the abandon waited %v after its untag; want a step's whole window, %s", waited, removalStepFence)
	}

	if got := removalOf(t, f.a, 10, r.ID); got.Open || !got.Abandoned ||
		!slices.Equal(homes.revoked, []string{targetA + " " + r.ID, targetA + " " + r.ID}) || revokedAtWait != 1 {
		t.Errorf("the removal reads %+v after revoking %v (%d before the wait); want it abandoned, %s untagged of "+
			"it before and after the wait", got, homes.revoked, revokedAtWait, targetA)
	}

	onWait = nil

	// ELSEWHERE: refused until its operator says the tag came off by hand.
	other, err := f.a.BeginHomeRemoval(ctx, 9, 20, config.HomesEFS, "efs us-east-1 fs-0123456789abcdef9", targetB,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	homes.revoked = nil

	if err := abandonHomeRemoval(ctx, f.a, homes, other.ID, "operator ana", false, f.clock.now, wait); !errors.Is(err,
		ErrRemovalTagLeft) || !strings.Contains(err.Error(), "untag-resource") || len(homes.revoked) != 0 {
		t.Fatalf("an abandon of a removal elsewhere: %v after revoking %v; want it refused, saying how", err,
			homes.revoked)
	}

	if err := abandonHomeRemoval(ctx, f.a, homes, other.ID, "operator ana", true, f.clock.now, wait); err != nil {
		t.Fatalf("an abandon of a removal elsewhere, untagged by hand: %v", err)
	}

	if got := removalOf(t, f.a, 20, other.ID); got.Open || len(homes.revoked) != 0 {
		t.Errorf("the removal elsewhere reads %+v after revoking %v; want it abandoned, nothing revoked here", got,
			homes.revoked)
	}

	if err := abandonHomeRemoval(ctx, f.a, homes, strings.Repeat("f", 32), "operator ana", false,
		f.clock.now, wait); err == nil {
		t.Error("an abandon of a removal not recorded answered nil")
	}
}

// passHomes is a controller's EFS homes that would carry a removal out, as runHomes does, if anything
// asked it to.
type passHomes struct {
	*fakeHomes
	*runHomes
}

// NO CONTROL PLANE CARRIES OUT A REMOVAL (#1465): a controller whose homes could carry an open removal
// out, its node reaching the file system at the emptying's wire, asks nothing of the homes or the node
// however many passes run, and leaves the removal as it was; the operator's command, over the same
// homes and ledger, carries it out.
func TestNoControlPlanePassCarriesOutARemoval(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Now().UTC()}
	homes := &runHomes{target: targetA, held: map[string]bool{targetA: true}}

	ctl, a, wire, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)}, workspacectl.WithClock(clock.now),
		workspacectl.WithHomes(passHomes{fakeHomes: &fakeHomes{renew: 30 * time.Minute, clock: clock}, runHomes: homes}))

	homes.a, homes.now = a, clock.now

	wire.mu.Lock()
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	// ITS NODE THE ONE THE WIRE ANSWERS FOR, at the emptying's wire, its current process's probe reached.
	probedAt(t, a, ctlNode, nodeapi.VersionHomeEmpty)

	wire.mu.Lock()
	wire.incarnation = "inc-" + ctlNode
	wire.mu.Unlock()

	eligible := &operatorServer{plane: socketPlane{wire}, homes: &operatorHomes{ledger: a,
		fileSystem: "fs-0123456789abcdef0"}}

	if node, err := eligible.emptyingNode(t.Context(), "fs-0123456789abcdef0", "", clock.now()); err != nil ||
		node.Node != ctlNode {
		t.Fatalf("the relay would choose %+v, %v; want %s, so a pass could reach it", node, err, ctlNode)
	}

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	for range 3 {
		if err := ctl.Pass(t.Context()); err != nil {
			t.Fatalf("Pass: %v", err)
		}

		clock.advance(removalStepFence)
	}

	if len(emptyingsSent(wire)) != 0 || len(homes.authorized) != 0 || len(homes.readied) != 0 ||
		len(homes.deleted) != 0 {
		t.Fatalf("passes asked emptyings of %v, tagged %v, readied %v, deleted %v; want nothing",
			emptyingsSent(wire), homes.authorized, homes.readied, homes.deleted)
	}

	if got := removalOf(t, a, 10, r.ID); !got.Open || got.Run != "" || got.AttemptedUntil != "" ||
		got.Phase != alloc.HomeRemovalAdmitted {
		t.Fatalf("after the passes the removal reads %+v; want it as it was admitted", got)
	}

	// THE OPERATOR'S COMMAND, over the same homes and ledger, carries it out.
	emptier := &runEmptier{}
	run := efsRemoval{ledger: a, homes: homes, empty: emptier.empty, now: clock.now,
		sleep: func(context.Context, time.Duration) error { return nil }}

	if got, err := run.remove(t.Context(), 9, 10, "operator ana"); err != nil || got.Open ||
		!slices.Equal(homes.deleted, []string{targetA}) {
		t.Fatalf("the operator's command: %+v, %v, deleted %v; want it done", got, err, homes.deleted)
	}
}

// readThenAbandoned is a ledger whose open removal is abandoned just after the first read of it, as an
// operator's abandon landing between a command's read and its next step.
type readThenAbandoned struct {
	*alloc.Allocator

	done bool
}

func (l *readThenAbandoned) OpenHomeRemoval(ctx context.Context, org, user int64) (alloc.HomeRemoval, bool, error) {
	r, found, err := l.Allocator.OpenHomeRemoval(ctx, org, user)
	if found && !l.done {
		l.done = true

		if abandonErr := l.AbandonHomeRemoval(ctx, r.ID, "operator bo"); abandonErr != nil {
			return r, found, abandonErr
		}
	}

	return r, found, err
}

// A RESUME IS OF THE REMOVAL IT READ, NEVER ONE ADMITTED IN ITS PLACE (#1465): one abandoned between the
// command's read and its run is refused at the claim, no removal begun again, nothing tagged or sent.
func TestAResumeAnAbandonOvertookBeginsNothingInItsPlace(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	staged := f.staged(t, alloc.HomeRemovalAdmitted)

	run := f.run()
	run.ledger = &readThenAbandoned{Allocator: f.a}

	got, err := run.remove(t.Context(), 9, 10, "operator ana")
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || got.ID != staged.ID || !got.Abandoned {
		t.Fatalf("remove: %+v, %v; want the abandoned removal, refused", got, err)
	}

	if _, open, err := f.a.OpenHomeRemoval(t.Context(), 9, 10); err != nil || open {
		t.Fatalf("a removal is open after the abandon (%t, %v); want none begun in its place", open, err)
	}

	if len(f.homes.authorized) != 0 || len(f.emptier.asks) != 0 || len(f.homes.deleted) != 0 {
		t.Errorf("tagged %v, asked %d emptyings, deleted %v; want nothing sent", f.homes.authorized,
			len(f.emptier.asks), f.homes.deleted)
	}
}

// A RUN THAT LOST ITS CLAIM WRITES AND SENDS NOTHING MORE (#1465): another run that claimed the removal
// once its window passed holds it, and the first records no emptying, notes nothing over the second and
// deletes nothing.
func TestARunThatLostItsClaimWritesAndSendsNothingMore(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	staged := f.staged(t, alloc.HomeRemovalAdmitted)

	f.emptier.onAsk = func(HomeEmptyAsk) {
		f.past()

		if err := f.a.ClaimHomeRemovalRun(t.Context(), staged.ID, targetA, "other-run", f.clock.now().Add(removalStepFence)); err != nil {
			t.Errorf("another run's claim: %v", err)
		}

		if err := f.a.NoteHomeRemovalOfRun(t.Context(), staged.ID, "other-run", "the other run's word"); err != nil {
			t.Errorf("the other run's note: %v", err)
		}
	}

	got, err := f.remove(t)
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || !got.Open || got.Run != "other-run" ||
		got.Phase != alloc.HomeRemovalAdmitted || got.Detail != "the other run's word" {
		t.Fatalf("remove: %+v, %v; want it refused, the other run's, admitted, its word kept", got, err)
	}

	if len(f.homes.deleted) != 0 || len(f.emptier.asks) != 1 {
		t.Errorf("deleted %v after %d asks; want one ask and nothing deleted", f.homes.deleted, len(f.emptier.asks))
	}
}

// A NODE THAT TOOK NOTHING IS PASSED OVER AT ONCE (#1465): the plane delivered it nothing, so no window
// is waited out before the next node is asked.
func TestANodeThatTookNothingIsPassedOverAtOnce(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	f.emptier.answers = []emptyAnswer{{reply: HomeEmptyReply{Node: "node-a", NotTaken: true}}}

	if r, err := f.remove(t); err != nil || r.Open {
		t.Fatalf("remove: %+v, %v; want it done", r, err)
	}

	if len(f.emptier.asks) != 2 || f.emptier.asks[1].After != "node-a" {
		t.Fatalf("asked %+v; want node-a, then the node after it", f.emptier.asks)
	}

	for _, d := range f.slept {
		if d > 0 {
			t.Errorf("waited %s in a run whose only node not answering took nothing; want no wait", d)
		}
	}
}

// unreadAfterFinish is a ledger that answers no read once a removal is recorded done.
type unreadAfterFinish struct {
	*alloc.Allocator

	finished bool
}

func (l *unreadAfterFinish) FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error {
	err := l.Allocator.FinishHomeRemovalOfRun(ctx, id, target, run, by, detail)
	l.finished = err == nil

	return err
}

func (l *unreadAfterFinish) HomeRemoval(ctx context.Context, id string) (alloc.HomeRemoval, bool, error) {
	if l.finished {
		return alloc.HomeRemoval{}, false, errors.New("the ledger did not answer")
	}

	return l.Allocator.HomeRemoval(ctx, id)
}

// WHAT BECAME OF A REMOVAL THAT COULD NOT BE READ IS SAID SO (#1465), never taken for the record read
// before the run.
func TestARemovalThatCouldNotBeReadAgainIsSaidSo(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	run := f.run()
	run.ledger = &unreadAfterFinish{Allocator: f.a}

	if _, err := run.remove(t.Context(), 9, 10, "operator ana"); !errors.Is(err, ErrRemovalUnread) {
		t.Fatalf("remove: %v; want what became of it unread", err)
	}
}

// A REMOVAL OPEN ELSEWHERE IS NEVER REPLACED (#1465): one begun on another backend or file system is
// refused, saying to abandon it, and none is begun here in its place, even once it is abandoned between
// the command's read and its admission.
func TestARemovalOpenElsewhereIsNeverReplaced(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)

	r, err := f.a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, "efs us-east-1 fs-0123456789abcdef9",
		targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	run := f.run()
	run.ledger = &readThenAbandoned{Allocator: f.a}

	got, err := run.remove(t.Context(), 9, 10, "operator ana")
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || !errors.Is(err, ErrRemovalElsewhere) || got.ID != r.ID ||
		got.Open || !got.Abandoned {
		t.Fatalf("remove: %+v, %v; want the removal begun elsewhere refused, said as it stands now, abandoned", got,
			err)
	}

	if _, open, err := f.a.OpenHomeRemoval(t.Context(), 9, 10); err != nil || open {
		t.Errorf("a removal is open (%t, %v); want none begun in the abandoned one's place", open, err)
	}

	if f.homes.asked != 0 || len(f.homes.authorized) != 0 || len(f.emptier.asks) != 0 {
		t.Errorf("its target asked %d times, tagged %v, %d emptyings; want nothing", f.homes.asked,
			f.homes.authorized, len(f.emptier.asks))
	}
}

// lostFinish is a ledger whose every finish is recorded and its answer lost.
type lostFinish struct{ *alloc.Allocator }

func (l lostFinish) FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error {
	if err := l.Allocator.FinishHomeRemovalOfRun(ctx, id, target, run, by, detail); err != nil {
		return err
	}

	return errors.New("the ledger's answer was lost")
}

// A FINISH WHOSE ANSWER WAS LOST, READ BACK DONE, IS DONE (#1465): never said unrecorded to the operator.
func TestAFinishWhoseAnswerWasLostIsDone(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	run := f.run()
	run.ledger = lostFinish{Allocator: f.a}

	got, err := run.remove(t.Context(), 9, 10, "operator ana")
	if err != nil || got.Open || got.Abandoned {
		t.Fatalf("remove: %+v, %v; want it done", got, err)
	}
}

// A FIRST READ THAT SAYS NOTHING IT KNOWS STOPS THE RUN (#1465): a verdict of could-not-tell, even with
// no error beside it, tags nothing and sends nothing.
func TestAFirstReadThatCouldNotTellTagsNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	f.homes.unknownSaid = true

	r, err := f.remove(t)
	if err == nil || !strings.Contains(err.Error(), "could not be told") || !r.Open || r.Run == "" {
		t.Fatalf("remove: %+v, %v; want it claimed and open, saying what it could not tell", r, err)
	}

	if f.homes.reads != 1 || len(f.homes.authorized) != 0 || len(f.homes.readied) != 0 || len(f.emptier.asks) != 0 ||
		len(f.homes.deleted) != 0 {
		t.Errorf("read %d times, tagged %v, readied %v, %d asks, deleted %v; want the one read and nothing sent",
			f.homes.reads, f.homes.authorized, f.homes.readied, len(f.emptier.asks), f.homes.deleted)
	}
}

// AN ABANDON ACTS NOT AT ALL ON A RECORD THIS LEDGER NEVER WROTE (#1465): a removal emptied that no run
// holds, a run with no window, a window in another zone that has passed by its time, or an open EFS
// removal bound to no access point, each refused as damaged, its tag never taken off and nothing waited.
func TestAnAbandonActsNotAtAllOnADamagedRecord(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]string{
		"emptied, no run":    `UPDATE home_removals SET phase = 'emptied' WHERE id = $1`,
		"a run, no window":   `UPDATE home_removals SET run = 'x' WHERE id = $1`,
		"bound to nothing":   `UPDATE home_removals SET target = '' WHERE id = $1`,
		"another backend":    `UPDATE home_removals SET backend = 'cephfs' WHERE id = $1`,
		"a passed zone time": `UPDATE home_removals SET run = 'x', attempted_until = '2000-01-01T00:00:00.000000000+01:00' WHERE id = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			r := f.staged(t, alloc.HomeRemovalAdmitted)

			if err := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), set, r.ID)

				return err
			}); err != nil {
				t.Fatal(err)
			}

			homes := &revoker{place: removalPlace}
			waited := false

			err := abandonHomeRemoval(t.Context(), f.a, homes, r.ID, "operator ana", false, f.clock.now,
				func(context.Context, time.Duration) error { waited = true; return nil })
			if !errors.Is(err, alloc.ErrHomeRemovalDamaged) || len(homes.revoked) != 0 || waited {
				t.Fatalf("an abandon of a removal %s: %v after revoking %v (waited %t); want it refused as damaged, "+
					"nothing taken off", name, err, homes.revoked, waited)
			}

			if got := removalOf(t, f.a, 10, r.ID); !got.Open {
				t.Errorf("the damaged removal reads %+v; want it open", got)
			}
		})
	}
}

// A RESUME OF A RECORD THIS LEDGER NEVER WROTE SAYS SO, AND ASKS NOTHING (#1465): an open removal bound to
// no access point is refused as damaged, nothing claimed, read, tagged, readied, asked or deleted.
func TestAResumeOfADamagedRecordSaysSoAndAsksNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	r := f.staged(t, alloc.HomeRemovalAdmitted)

	if err := f.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE home_removals SET target = '' WHERE id = $1`, r.ID)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	got, err := f.remove(t)
	if !errors.Is(err, alloc.ErrHomeRemovalDamaged) || !got.Open || got.Run != "" {
		t.Fatalf("remove: %+v, %v; want it refused as damaged, unclaimed", got, err)
	}

	if f.homes.reads != 0 || f.homes.asked != 0 || len(f.homes.authorized) != 0 || len(f.homes.readied) != 0 ||
		len(f.emptier.asks) != 0 || len(f.homes.deleted) != 0 {
		t.Errorf("read %d, searched %d, tagged %v, readied %v, %d asks, deleted %v; want nothing", f.homes.reads,
			f.homes.asked, f.homes.authorized, f.homes.readied, len(f.emptier.asks), f.homes.deleted)
	}
}

// rolledBackFinish is a ledger put back, just before its finish, to the removal's record from before its
// delete was claimed.
type rolledBackFinish struct {
	*alloc.Allocator

	db *state.DB
}

func (l rolledBackFinish) FinishHomeRemovalOfRun(ctx context.Context, id, target, run, by, detail string) error {
	if err := l.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE home_removals SET phase = 'emptied' WHERE id = $1`, id)

		return err
	}); err != nil {
		return err
	}

	return l.Allocator.FinishHomeRemovalOfRun(ctx, id, target, run, by, detail)
}

// A FINISH REFUSED ON A RECORD PUT BACK BEFORE ITS DELETE'S CLAIM IS SAID UNREACHABLE (#1465), never told
// to run again: a run would find the access point gone with nothing to finish it on.
func TestAFinishRefusedOnARolledBackRecordIsSaidUnreachable(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	run := f.run()
	run.ledger = rolledBackFinish{Allocator: f.a, db: f.db}

	got, err := run.remove(t.Context(), 9, 10, "operator ana")
	if !errors.Is(err, ErrHomeUnreachable) || !got.Open || got.Phase != alloc.HomeRemovalEmptied {
		t.Fatalf("remove: %+v, %v; want it open, emptied, said unreachable", got, err)
	}
}

// AN ABANDON WHOSE CLAIM PASSES WHILE IT WAITS TAKES NOTHING MORE OFF (#1465): paused past its hold, its
// second untag is never sent, it is refused, and the removal stays open.
func TestAnAbandonWhoseClaimPassedTakesNothingMoreOff(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	r := f.staged(t, alloc.HomeRemovalAdmitted)
	homes := &revoker{place: removalPlace}

	err := abandonHomeRemoval(t.Context(), f.a, homes, r.ID, "operator ana", false, f.clock.now,
		func(ctx context.Context, d time.Duration) error {
			f.clock.advance(abandonHold + time.Second)

			return ctx.Err()
		})
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || len(homes.revoked) != 1 || !removalOf(t, f.a, 10, r.ID).Open {
		t.Fatalf("an abandon paused past its hold: %v after revoking %v; want it refused, one untag, the removal "+
			"open", err, homes.revoked)
	}
}

// AN ABANDON SENDS NO UNTAG INTO ITS CLAIM'S LAST SLACK (#1465): woken inside it, its second untag is
// never sent, it is refused, and the removal stays open; every untag it did send was bounded.
func TestAnAbandonSendsNoUntagIntoItsClaimsSlack(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	r := f.staged(t, alloc.HomeRemovalAdmitted)
	homes := &revoker{place: removalPlace}

	err := abandonHomeRemoval(t.Context(), f.a, homes, r.ID, "operator ana", false, f.clock.now,
		func(ctx context.Context, d time.Duration) error {
			f.clock.advance(abandonHold - abandonSlack + time.Second)

			return ctx.Err()
		})
	if !errors.Is(err, alloc.ErrHomeRemovalRefused) || len(homes.revoked) != 1 || !removalOf(t, f.a, 10, r.ID).Open {
		t.Fatalf("an abandon woken inside its claim's slack: %v after revoking %v; want it refused, one untag, the "+
			"removal open", err, homes.revoked)
	}

	if len(homes.outside) != 0 {
		t.Errorf("untags sent unbounded: %v", homes.outside)
	}
}

// AN ABANDON NAMES ITS OPERATOR BEFORE IT TAKES ANYTHING (#1465): with no name, nothing is claimed,
// untagged or waited on.
func TestAnAbandonNamesItsOperatorBeforeItTakesAnything(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	r := f.staged(t, alloc.HomeRemovalAdmitted)
	homes := &revoker{place: removalPlace}
	waited := false

	for _, by := range []string{" ", "operator \xff", "operator a\x00b", "operator " + strings.Repeat("a", 300)} {
		err := abandonHomeRemoval(t.Context(), f.a, homes, r.ID, by, false, f.clock.now,
			func(context.Context, time.Duration) error { waited = true; return nil })
		if !errors.Is(err, alloc.ErrHomeRemovalRefused) || len(homes.revoked) != 0 || waited ||
			removalOf(t, f.a, 10, r.ID).Run != "" {
			t.Fatalf("an abandon by %q: %v after revoking %v (waited %t); want it refused before anything", by,
				err, homes.revoked, waited)
		}
	}
}

// AN OWNER'S REQUEST TO REMOVE THEIR HOME RECORDS THEIR INTENT AND NOTHING MORE (#1465): taken only for a
// home billet gave them in that organisation, bound to the access point the ledger records for them (the
// production resolver, which builds no EFS client, so the request can ask nothing of EFS), refused where
// none is recorded, recorded open and in the removal's trail by their GitHub user id, with nothing
// tagged, asked of a node or deleted; asked again, the same removal. An operator's command then carries it
// out, and the trail says who asked and who carried it out.
func TestAnOwnersRequestRecordsTheirIntentAndAnOperatorCarriesItOut(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	cfg := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{Region: "us-west-2",
			FileSystemID: "fs-0123456789abcdef0"}}}}}
	var targeted int

	resolve := ownerTargetOf(t, cfg)
	edge := &edgeWorkspaces{a: f.a, now: f.clock.now,
		homeTarget: func(ctx context.Context, o agentauth.Owner) (string, string, string, string, error) {
			targeted++

			return resolve(ctx, o)
		}}
	owner := api.WorkspaceOwner{Login: "octocat", ID: 10}

	// NO HOME GIVEN THERE: one that does not exist, nothing recorded.
	if _, err := edge.RequestHomeRemoval(ctx, owner, 9); !isRefusal(err, http.StatusNotFound) {
		t.Fatalf("a request with no home given: %v; want 404", err)
	}

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	// A HOME GIVEN, ITS ACCESS POINT NOT RECORDED: an operator's to see to, nothing opened.
	if _, err := edge.RequestHomeRemoval(ctx, owner, 9); !isRefusal(err, http.StatusConflict) ||
		!errors.Is(err, refuseNoAccessPoint) {
		t.Fatalf("a request with no access point recorded: %v; want 409 saying no access point is recorded", err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a refused request opened a removal (%t, %v)", open, err)
	}

	if err := f.a.RecordEFSHomeAccessPoint(ctx, "fs-0123456789abcdef0", 9, 10, alloc.EFSHomeAccessPoint{ID: targetA,
		ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + targetA}); err != nil {
		t.Fatal(err)
	}

	got, err := edge.RequestHomeRemoval(ctx, owner, 9)
	if err != nil || got.State != apiwire.HomeRemovalOpen || !got.AskedByOwner {
		t.Fatalf("the owner's request: %+v, %v; want it open, asked by them", got, err)
	}

	// ASKED AGAIN, the open removal as it is, its home not looked for again.
	asked := targeted

	again, err := edge.RequestHomeRemoval(ctx, owner, 9)
	if err != nil || again.ID != got.ID || targeted != asked {
		t.Fatalf("asked again: %+v, %v (looked for %d times more); want the same removal, nothing looked for",
			again, err, targeted-asked)
	}

	// NOTHING IS CARRIED OUT BY THE REQUEST: the edge holds the ledger and its resolver alone, no EFS client
	// and no emptier, so what it did is what the ledger records.
	if r := removalOf(t, f.a, 10, got.ID); !r.Open || r.Run != "" || r.AttemptedUntil != "" ||
		r.Target != targetA || r.Place != removalPlace {
		t.Fatalf("the owner's removal reads %+v; want it open, bound to %s, never claimed", r, targetA)
	}

	// THE OPERATOR CARRIES IT OUT, later, its access point proved the owner's one first.
	f.clock.advance(time.Minute)

	done, err := f.remove(t)
	if err != nil || done.ID != got.ID || done.Open || f.homes.asked != 1 {
		t.Fatalf("the operator's command: %+v, %v (the owner's access point asked of EFS %d times); want the "+
			"owner's removal done, its access point asked once", done, err, f.homes.asked)
	}

	// ASKED AGAIN BEFORE A NEW HOME IS GIVEN: the ledger still records the access point the removal deleted,
	// and no removal is bound to it again.
	if _, err := edge.RequestHomeRemoval(ctx, owner, 9); !isRefusal(err, http.StatusConflict) ||
		!errors.Is(err, refuseHomeRemovedAlready) || strings.Contains(err.Error(), targetA) {
		t.Fatalf("a request after the removal was carried out: %v; want 409 in its own words, naming no access "+
			"point", err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a request after the removal was carried out opened one (%t, %v)", open, err)
	}

	events, err := f.a.HomeRemovalEvents(ctx, 9, 10, 10)
	if err != nil || len(events) != 2 || events[1].Kind != alloc.HomeRemovalRequested || !events[1].Actor.Owner ||
		events[1].Actor.ID != 10 || events[0].Kind != alloc.HomeRemovalCarriedOut || events[0].Actor.Owner ||
		events[0].Actor.Name != "operator ana" {
		t.Fatalf("the trail reads %+v, %v; want requested by the owner, then carried out by the operator", events,
			err)
	}

	read, found, err := edge.HomeRemovalOf(ctx, owner, 9)
	if err != nil || !found || read.State != apiwire.HomeRemovalRemoved {
		t.Fatalf("the owner reads %+v (%t, %v); want it removed", read, found, err)
	}
}

// isRefusal is whether err is a refusal of status.
func isRefusal(err error, status int) bool {
	r, ok := errors.AsType[*api.Refusal](err)

	return ok && r.Status == status
}

// AN OWNER'S REQUEST IS CARRIED OUT ONLY THROUGH THEIR ONE ACCESS POINT (#1465): it bound the one the
// ledger records, never asked of EFS, so the operator's run asks EFS first, as an operator's admission
// does, and touches nothing where the owner's access point is another, or could not be told.
func TestAnOwnersRequestIsCarriedOutOnlyThroughTheirOneAccessPoint(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set     func(h *runHomes)
		refused bool
	}{
		"another access point": {func(h *runHomes) { h.target = targetB }, true},
		"could not be told":    {func(h *runHomes) { h.targetErr = errors.New("the listing was cut short") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)

			r, err := f.ownerRequest(t)
			if err != nil {
				t.Fatal(err)
			}

			tc.set(f.homes)

			got, err := f.remove(t)
			if err == nil || errors.Is(err, alloc.ErrHomeRemovalRefused) != tc.refused || got.ID != r.ID ||
				!slices.Equal(f.homes.owners, []agentauth.Owner{{Org: 9, User: 10}}) {
				t.Fatalf("remove: %+v, %v (asked for %v); want it refused %t, owner 9/10 asked once", got, err,
					f.homes.owners, tc.refused)
			}

			if len(f.homes.authorized) != 0 || len(f.homes.readied) != 0 || len(f.emptier.asks) != 0 ||
				len(f.homes.deleted) != 0 {
				t.Errorf("tagged %v, readied %v, %d asks, deleted %v; want nothing", f.homes.authorized,
					f.homes.readied, len(f.emptier.asks), f.homes.deleted)
			}

			if now := removalOf(t, f.a, 10, r.ID); !now.Open || now.Run != "" || now.Target != targetA {
				t.Errorf("the removal reads %+v; want it open, unclaimed, still bound to %s", now, targetA)
			}
		})
	}
}

// AN OPERATOR WHO NAMES A REMOVAL CARRIES ON THAT ONE OR NOTHING (#1465): an owner's request a listing showed,
// closed since, is never followed by another removal of their home, which may since be a new one.
func TestARemovalNamedIsCarriedOnOrNothingIs(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	listed, err := f.ownerRequest(t)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.a.AbandonHomeRemoval(ctx, listed.ID, "operator bo"); err != nil {
		t.Fatal(err)
	}

	named := f.run()
	named.expect = listed.ID

	if got, err := named.remove(ctx, 9, 10, "operator ana"); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		got.ID != "" || !strings.Contains(err.Error(), "the owner has no open removal") {
		t.Fatalf("remove of a closed removal: %+v, %v; want it refused, saying nothing is open, none begun", got, err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open || f.homes.asked != 0 {
		t.Fatalf("a closed removal named began one (%t, %v), its owner's access point asked %d times", open, err,
			f.homes.asked)
	}

	// ANOTHER OPEN IN ITS PLACE: refused, that one untouched; and asked by no one the trail can name, refused
	// before its run claims it.
	other, err := f.ownerRequest(t)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := named.remove(ctx, 9, 10, "operator ana"); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), other.ID) {
		t.Fatalf("remove naming %s while %s is open: %v; want it refused, naming the open one", listed.ID, other.ID,
			err)
	}

	named.expect = other.ID

	for _, by := range []string{"", "operator \xff"} {
		if _, err := named.remove(ctx, 9, 10, by); !errors.Is(err, alloc.ErrHomeRemovalRefused) {
			t.Fatalf("remove by %q: %v; want it refused", by, err)
		}
	}

	if r := removalOf(t, f.a, 10, other.ID); !r.Open || r.Run != "" || len(f.homes.authorized) != 0 ||
		len(f.emptier.asks) != 0 || len(f.homes.deleted) != 0 {
		t.Fatalf("the open removal reads %+v, tagged %v, %d asks, deleted %v; want it open and untouched", r,
			f.homes.authorized, len(f.emptier.asks), f.homes.deleted)
	}

	// THE ONE NAMED, OPEN: carried out.

	if got, err := named.remove(ctx, 9, 10, "operator ana"); err != nil || got.ID != other.ID || got.Open {
		t.Fatalf("remove of the open removal named: %+v, %v; want it done", got, err)
	}
}

// AN OWNER READS THE REMOVAL WHOSE MOVE CAME LAST (#1465): by the trail's sequence, never by when each was
// asked, which a clock stepped back between them orders the other way.
func TestAnOwnerReadsTheRemovalWhoseMoveCameLast(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	cfg := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{Region: "us-west-2",
			FileSystemID: "fs-0123456789abcdef0"}}}}}
	edge := &edgeWorkspaces{a: f.a, now: f.clock.now, homeTarget: ownerTargetOf(t, cfg)}
	owner := api.WorkspaceOwner{Login: "octocat", ID: 10}

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	// A REMOVAL CARRIED OUT, a new access point given, then, the clock stepped back a minute, another asked
	// and declined.
	for i, ap := range []string{targetA, targetB} {
		f.clock.advance(time.Duration(1-2*i) * time.Minute)

		if err := f.a.RecordEFSHomeAccessPoint(ctx, "fs-0123456789abcdef0", 9, 10, alloc.EFSHomeAccessPoint{ID: ap,
			ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + ap}); err != nil {
			t.Fatal(err)
		}

		r, err := edge.RequestHomeRemoval(ctx, owner, 9)
		if err != nil {
			t.Fatal(err)
		}

		if i == 0 {
			removal, _, readErr := f.a.HomeRemoval(ctx, r.ID)
			if readErr != nil {
				t.Fatal(readErr)
			}

			finishByRun(t, f.a, removal, f.clock.now().Add(time.Hour))
		} else {
			err = f.a.AbandonHomeRemoval(ctx, r.ID, "operator bo")
		}

		if err != nil {
			t.Fatal(err)
		}
	}

	read, found, err := edge.HomeRemovalOf(ctx, owner, 9)
	if err != nil || !found || read.State != apiwire.HomeRemovalAbandoned {
		t.Fatalf("the owner reads %+v (%t, %v); want the declined one, whose move came last", read, found, err)
	}
}

// ownerRequest is owner 9/10's own request for their home's removal, through targetA, recorded as their
// access point first, as a start records it.
func (f *runFixture) ownerRequest(t *testing.T) (alloc.HomeRemoval, error) {
	t.Helper()

	if err := f.a.RecordEFSHomeAccessPoint(t.Context(), "fs-0123456789abcdef0", 9, 10, alloc.EFSHomeAccessPoint{
		ID: targetA, ARN: "arn:aws:elasticfilesystem:us-west-2:123456789012:access-point/" + targetA}); err != nil {
		t.Fatal(err)
	}

	return f.a.RequestHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, "fs-0123456789abcdef0", "")
}

// AN OWNER'S REQUEST THAT COULD NOT BE READ IS ANSWERED SO (#1465): 503, never a refusal and never the
// ledger's own words, and nothing opened.
func TestAnOwnersRequestThatCouldNotBeReadIsAnsweredSo(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	ctx := t.Context()

	cfg := &config.Config{Server: &config.ServerConfig{Workspaces: &config.WorkspacesConfig{
		Homes: &config.HomesConfig{Backend: config.HomesEFS, EFS: &config.EFSHomesConfig{Region: "us-west-2",
			FileSystemID: "fs-0123456789abcdef0"}}}}}
	edge := &edgeWorkspaces{a: f.a, now: f.clock.now, homeTarget: ownerTargetOf(t, cfg)}
	owner := api.WorkspaceOwner{Login: "octocat", ID: 10}

	if _, err := f.a.EFSHomeUID(ctx, 9, 10, alloc.EFSUIDRequest{Range: config.UIDRange{First: 1000000000,
		Last: 1000000010}}); err != nil {
		t.Fatal(err)
	}

	// THE ADMISSION'S READ OF THE OWNER'S ACCESS POINT FAILS, everything the edge read before it answering.
	if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE efs_home_access_points RENAME TO efs_home_access_points_away`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, err := edge.RequestHomeRemoval(ctx, owner, 9)
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusServiceUnavailable ||
		strings.Contains(r.Message, "efs_home_access_points") {
		t.Fatalf("a request whose access point could not be read: %v; want 503 in words of its own", err)
	}

	if _, open, err := f.a.OpenHomeRemoval(ctx, 9, 10); err != nil || open {
		t.Fatalf("a request that could not be read opened a removal (%t, %v)", open, err)
	}

	// THE EDGE'S OWN READ OF AN OPEN REMOVAL FAILS.
	if err := f.db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `ALTER TABLE home_removals RENAME TO home_removals_away`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := edge.RequestHomeRemoval(ctx, owner, 9); !isRefusal(err, http.StatusServiceUnavailable) {
		t.Fatalf("a request whose open removal could not be read: %v; want 503", err)
	}
}
