package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/dispatch"
	"github.com/billet-dev/billet/internal/provider"
)

// refusing is a ledger that accepts no list while refuse is set, and runs before as a lease is released.
type refusing struct {
	*reportingLedger

	refuse error
	before func()
	// elsewhere says another process of this node holds every lease.
	elsewhere bool
	// reported runs once an inventory was taken.
	reported func()
}

func (l *refusing) Heartbeat(ctx context.Context, id string, epoch int64) error {
	if l.elsewhere {
		return dispatch.ErrHeldElsewhere
	}

	return l.reportingLedger.Heartbeat(ctx, id, epoch)
}

func (l *refusing) Reconcile(ctx context.Context, node string, running []string, at time.Time) (int, error) {
	if l.refuse != nil {
		return 0, l.refuse
	}

	n, err := l.reportingLedger.Reconcile(ctx, node, running, at)
	if l.reported != nil {
		l.reported()
	}

	return n, err
}

func (l *refusing) Release(ctx context.Context, id string, epoch int64, outcome alloc.Phase) error {
	if l.before != nil {
		l.before()
	}

	return l.reportingLedger.Release(ctx, id, epoch, outcome)
}

// A MACHINE NO LIST SHOWS, WHOSE LEASE IS OVER, IS ENDED ONCE IT IS FOUND BY ITS NAME, or a drain would wait for it for
// ever on a host that answers every question; and as any orphan only once the control plane accepted that it is here.
func TestAJobFoundOnlyByItsNameIsEndedOnceItsLeaseIsOver(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)

	plane := &refusing{reportingLedger: ledger, refuse: errors.New("another node's")}
	r.alloc = plane

	if err := ledger.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	p.say(name, nil)
	p.finds = map[string]bool{name: true}

	if err := r.Sweep(t.Context()); err == nil || len(p.destroyed) != 0 || !r.Holding() {
		t.Fatalf("Sweep = %v, %v ended and holding %v; want it kept while the control plane refuses the list",
			err, p.destroyed, r.Holding())
	}

	// NO ANSWER SINCE SAYS NOTHING OF ONE THAT WAS FOUND.
	p.say(name, errListBroke)

	if err := r.Sweep(t.Context()); err != nil || !r.Holding() {
		t.Fatalf("Sweep = %v and holding %v, want what was found still waited for", err, r.Holding())
	}

	p.say(name, nil)

	plane.refuse = nil

	if err := r.Sweep(t.Context()); err != nil || len(p.destroyed) != 1 || r.Holding() {
		t.Errorf("Sweep = %v, %v ended and holding %v; want the machine ended and nothing waited for",
			err, p.destroyed, r.Holding())
	}

	if said := ledger.last(t); len(said) != 1 || said[0] != lease.ID {
		t.Errorf("the list reported is %v, want the machine in it once", said)
	}
}

// A FAILED LAUNCH THAT LANDS AS ITS RELEASE IS SENT runs with its lease over, which is known of from then on.
func TestAMachineShownAsItsReleaseIsSentIsWaitedFor(t *testing.T) {
	t.Parallel()

	for name, shown := range map[string]bool{"a list shows it": true, "nothing does": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := leftBehind(t, config.ProviderDocker)
			clock := time.Now()
			r.now = func() time.Time { return clock }

			if err := r.Recover(t.Context()); err != nil || r.Holding() {
				t.Fatalf("Recover = %v and holding %v, want nothing here", err, r.Holding())
			}

			sent := false
			r.alloc = &refusing{reportingLedger: ledger, before: func() {
				sent = true
				if shown {
					p.finds = map[string]bool{provider.InstanceName(lease.ID): true}
					r.seen(lease.ID)
				}
			}}

			r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)

			for range 2 {
				if err := r.Tend(t.Context()); err != nil {
					t.Fatalf("Tend: %v", err)
				}

				clock = clock.Add(strayGrace)
			}

			if !sent || r.HoldsInCustodyForTest(lease.ID) {
				t.Fatalf("its release was sent %v and it is held %v, want it released", sent, r.HoldsInCustodyForTest(lease.ID))
			}

			if r.Holding() != shown {
				t.Errorf("holding %v, want %v", r.Holding(), shown)
			}
		})
	}
}

// A SIGN BETWEEN TWO OF CUSTODY'S QUESTIONS BEGINS ITS FIVE MINUTES ANEW, and an absence believed before it, whose
// release failed, is believed no more.
func TestASignBeginsCustodysTimeAnew(t *testing.T) {
	t.Parallel()

	_, ledger, r, lease := leftBehind(t, config.ProviderDocker)
	clock := time.Now()
	r.now = func() time.Time { return clock }
	r.alloc = &releaseFails{reportingLedger: ledger}
	r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)

	tend := func(fails bool) {
		t.Helper()

		if err := r.Tend(t.Context()); (err != nil) != fails {
			t.Fatalf("Tend = %v, want an error %v", err, fails)
		}
	}

	tend(false)
	clock = clock.Add(strayGrace)
	r.seen(lease.ID)
	tend(false)
	clock = clock.Add(strayGrace - time.Second)
	tend(false)

	clock = clock.Add(time.Second)
	tend(true)

	r.mu.Lock()
	c := r.custody[lease.ID]
	r.mu.Unlock()

	if c.unconfirmed.Load() {
		t.Fatal("its absence was not believed, so this proves nothing")
	}

	if c.releasing != nil {
		t.Error("a release that failed is still the one a later sign is judged by")
	}

	r.seen(lease.ID)

	if !c.unconfirmed.Load() {
		t.Error("a destroy would be answered done of a machine shown since its absence was believed")
	}

	tend(false)

	if !r.HoldsInCustodyForTest(lease.ID) {
		t.Error("it was let go of on one answer since the sign")
	}
}

// "NOT THERE" COUNTS ONLY WHERE IT WAS ASKED AFTER THE LAST SIGN: a lookup from before each of these, answered after it,
// says nothing.
func TestALookupASignOvertookSaysNothing(t *testing.T) {
	t.Parallel()

	for name, sign := range map[string]func(r *Runner, id string){
		"shown by a list":          func(r *Runner, id string) { r.seen(id) },
		"it may run":               func(r *Runner, id string) { r.missed(id, errJailGone) },
		"another process holds it": func(r *Runner, id string) { r.leaveToHolder(id) },
		"a renewal says another process holds it": func(r *Runner, id string) {
			r.alloc = &refusing{elsewhere: true}
			r.hold(&alloc.Lease{ID: id}, provider.InstanceName(id), 1)
			r.renewHeld(context.Background()) //nolint:usetesting // the ledger is a fake that heeds none
		},
		"nothing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := leftBehind(t, config.ProviderDocker)

			synctest.Test(t, func(t *testing.T) {
				// WITH NO RECORD, whose number says as much.
				hold := make(chan struct{})
				p.hang(provider.InstanceName(lease.ID), hold)

				said := r.ask(t.Context(), provider.InstanceName(lease.ID))
				synctest.Wait()

				if sign != nil {
					sign(r, lease.ID)
				}

				close(hold)

				if a := said(); a.found || errors.Is(a.err, errMoved) != (sign != nil) {
					t.Errorf("the lookup answered found %v, %v", a.found, a.err)
				}
			})
		})
	}
}

// A STOP ALREADY ASKED IS SEEN THROUGH by the entry that takes its place, with what that one owes.
func TestAnEntryThatTakesAStopsPlaceKeepsWhatItOwes(t *testing.T) {
	t.Parallel()

	const name = "billet-one"

	stopping := func() *custody {
		return &custody{
			name: name, discard: true, outcome: alloc.PhaseFailed, phase: alloc.PhaseTeardown, asked: true,
			failureReason: alloc.LaunchFailedReason, failureRecorded: true, endInstance: "i-1",
			registrationRemoved: true, registrationPending: true, runnerID: 7, runnerName: "runner",
		}
	}

	for title, tc := range map[string]struct {
		held  func() *custody
		phase alloc.Phase
		kept  bool
		want  alloc.Phase
	}{
		"held before":       {held: stopping, phase: alloc.PhaseCustody, kept: true, want: alloc.PhaseTeardown},
		"quarantined since": {held: stopping, phase: "", kept: true, want: ""},
		"nothing before":    {held: func() *custody { return nil }, phase: alloc.PhaseCustody, want: alloc.PhaseCustody},
		"a job nobody asked to end": {
			held:  func() *custody { c := stopping(); c.discard = false; return c },
			phase: alloc.PhaseCustody, want: alloc.PhaseCustody,
		},
		"another machine's": {
			held:  func() *custody { c := stopping(); c.name = "billet-two"; return c },
			phase: alloc.PhaseCustody, want: alloc.PhaseCustody,
		},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()

			c := &custody{name: name, outcome: alloc.PhaseDone, phase: tc.phase}
			c.keepTeardown(tc.held())

			if c.phase != tc.want {
				t.Errorf("its phase is %q, want %q", c.phase, tc.want)
			}

			if !tc.kept {
				if c.discard || c.outcome != alloc.PhaseDone || c.registrationPending || c.endInstance != "" {
					t.Errorf("it took over %+v", c)
				}

				return
			}

			if !c.discard || !c.asked || c.outcome != alloc.PhaseFailed || c.failureReason != alloc.LaunchFailedReason ||
				!c.failureRecorded || c.endInstance != "i-1" {
				t.Errorf("the stop it keeps is %+v", c)
			}

			if c.registrationRemoved || !c.registrationPending || c.runnerID != 7 || c.runnerName != "runner" {
				t.Errorf("the registration it keeps is %+v", c)
			}
		})
	}
}

// A LIST PAST ITS TIME THAT COULD NOT PROVE A JOB ENDED IS A SIGN TOO, and holds the drain that an earlier "not there"
// had let end.
func TestALateListThatSaysAJobMayRunIsASign(t *testing.T) {
	t.Parallel()

	for name, why := range map[string]error{"it may run": errJailGone, "it could not tell": errListBroke} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := leftBehind(t, config.ProviderDocker)

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			synctest.Test(t, func(t *testing.T) {
				hold := make(chan struct{})
				p.listing(func() error { <-hold; return nil })
				p.passed = map[string]error{provider.InstanceName(lease.ID): why}

				if err := r.Sweep(t.Context()); !errors.Is(err, errListNoAnswer) {
					t.Fatalf("Sweep = %v, want its list out of time", err)
				}

				if err := r.Tend(t.Context()); err != nil || r.Holding() {
					t.Fatalf("Tend = %v and holding %v, want the job said gone", err, r.Holding())
				}

				close(hold)
				synctest.Wait()

				if sign := errors.Is(why, provider.ErrMayRun); r.Holding() != sign {
					t.Errorf("holding %v, want %v", r.Holding(), sign)
				}
			})
		})
	}
}

// A JOB THIS PROCESS STARTED, whose lease is over and which only its name finds, is ended too, and asked for again until
// its stop is confirmed.
func TestAJobStartedHereAndFoundOnlyByItsNameIsEnded(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	name := provider.InstanceName(lease.ID)

	r.mu.Lock()
	r.running[lease.RequestID], r.runningLease[lease.RequestID] = stillHere(name), lease
	r.mu.Unlock()

	if err := ledger.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
		t.Fatalf("Release: %v", err)
	}

	p.say(name, nil)
	p.found(name)
	p.destroyErr = errListBroke

	for range 2 {
		tried := len(p.destroyAttempts)

		if err := r.Sweep(t.Context()); err == nil || len(p.destroyAttempts) != tried+1 {
			t.Fatalf("Sweep = %v after %d stops, want one more that fails", err, len(p.destroyAttempts)-tried)
		}

		// A TEND BETWEEN THEM leaves it recorded, though this process holds it as running.
		if err := r.Tend(t.Context()); err != nil {
			t.Fatalf("Tend: %v", err)
		}
	}

	p.destroyErr = nil

	if err := r.Sweep(t.Context()); err != nil || len(p.destroyed) != 1 || r.Holding() {
		t.Errorf("Sweep = %v, %v ended and holding %v; want it ended", err, p.destroyed, r.Holding())
	}
}

// A JOB HELD HERE THAT WAS LOST SIGHT OF is custody's alone once it is found.
func TestAHeldJobThatIsFoundHasNoRecord(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	r.hold(lease, name, lease.RequestID)
	r.lose(lease.ID)
	p.found(name)

	if _, found, err := r.findHeld(t.Context(), name); err != nil || !found {
		t.Fatalf("findHeld = %v, %v", found, err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if rec := r.unlisted.records[lease.ID]; rec != nil {
		t.Errorf("it is recorded as %v beside its custody", rec.state)
	}
}

// A SIGN AFTER A JOB SEEN HERE WAS SAID GONE IS OLDER THAN THAT, for its lease gets no other machine: nothing takes its
// end back.
func TestASignAfterASeenJobIsGoneIsOld(t *testing.T) {
	t.Parallel()

	_, ledger, r, lease := leftBehind(t, config.ProviderDocker)

	r.holdWithEvidence(lease, provider.InstanceName(lease.ID), lease.RequestID, custodyEvidence{observed: true})
	r.alloc = &refusing{reportingLedger: ledger, before: func() { r.seen(lease.ID) }}

	r.mu.Lock()
	c := r.custody[lease.ID]
	r.mu.Unlock()

	end := func() bool {
		_, ended := r.believe(lookFor{c: c}, func() { r.stopConfirmedLocked(lease.ID) })

		return ended
	}

	if !end() {
		t.Fatal("it was not taken for ended with no sign")
	}

	c.unconfirmed.Store(false)
	r.seen(lease.ID)

	if c.unconfirmed.Load() {
		t.Error("a destroy of it is not answered done any more")
	}

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("Tend = %v and holding %v, want it let go", err, r.Holding())
	}

	r.hold(lease, "billet-another", lease.RequestID)

	r.mu.Lock()
	delete(r.unlisted.stopped, lease.ID)
	c = r.custody[lease.ID]
	r.mu.Unlock()

	r.seen(lease.ID)

	if end() || r.stoppedHere(lease.ID) {
		t.Error("it was taken for ended over a sign since it was asked about")
	}
}

// A SIGN BESIDE A FAILED LAUNCH'S CLEANUP makes custody ask twice of its own.
func TestASignBesideAFailedLaunchsCleanupBeginsItsTimeAnew(t *testing.T) {
	t.Parallel()

	for name, signed := range map[string]bool{"a sign": true, "none": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, r, lease := leftBehind(t, config.ProviderDocker)
			instance := provider.InstanceName(lease.ID)

			defer r.holdWhileLaunching(lease, instance, lease.RequestID)()

			if signed {
				r.missed(lease.ID, errJailGone)
			}

			r.holdWithEvidence(lease, instance, lease.RequestID, custodyEvidence{absentSince: time.Now()})

			r.mu.Lock()
			defer r.mu.Unlock()

			if anew := r.custody[lease.ID].absentSince.IsZero(); anew != signed {
				t.Errorf("its time begins anew %v, want %v", anew, signed)
			}
		})
	}
}

// A MACHINE FOUND ONCE ITS CUSTODY IS OVER, by a lookup from before that, is waited for and ended.
func TestAMachineFoundAfterItsCustodyIsOverIsWaitedFor(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	r.hold(lease, name, lease.RequestID)

	synctest.Test(t, func(t *testing.T) {
		r.now = time.Now
		hold := make(chan struct{})
		p.hang(name, hold)
		p.found(name)

		if err := r.Tend(t.Context()); !errors.Is(err, errUnlistedNoAnswer) {
			t.Fatalf("Tend = %v, want its lookup out of time", err)
		}

		p.hang(name, nil)
		p.finds = nil

		for range 2 {
			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("Tend: %v", err)
			}

			time.Sleep(strayGrace)
		}

		// A SWEEP FORGETS WHAT IS LEFT OF IT, its lease being over.
		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		r.mu.Lock()
		left := r.unlisted.records[lease.ID]
		r.mu.Unlock()

		if left != nil || r.Holding() {
			t.Fatal("it is still known of, so this proves nothing")
		}

		close(hold)
		synctest.Wait()

		if !r.Holding() {
			t.Fatal("a drain would end while the machine that was found runs")
		}
	})

	// NO ANSWER SINCE SAYS NOTHING OF IT, however many there are.
	p.say(name, errListBroke)

	for range 3 {
		if err := r.Sweep(t.Context()); err != nil || !r.Holding() {
			t.Fatalf("Sweep = %v and holding %v, want what was found still waited for", err, r.Holding())
		}
	}

	p.say(name, nil)
	p.found(name)

	if err := r.Sweep(t.Context()); err != nil || len(p.destroyed) != 1 || r.Holding() {
		t.Errorf("Sweep = %v, %v ended and holding %v; want it ended", err, p.destroyed, r.Holding())
	}
}

// A GUEST SHOWN WHILE ANOTHER IS ASKED ABOUT IS NOT CLEANED UP AFTER, though it was said gone just before.
func TestAGuestShownWhileAnotherIsAskedAboutIsLeftAlone(t *testing.T) {
	t.Parallel()

	p, _, r, lease := leftBehind(t, config.ProviderDocker)
	name, other := provider.InstanceName(lease.ID), provider.InstanceName("another")
	host := &fakeEgressHost{booked: []string{name, other}}
	r.egress = host

	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		p.hang(other, hold)

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.reconcileEgress(t.Context(), nil)
		}()

		synctest.Wait()
		r.seen(lease.ID)
		close(hold)
		<-done

		if len(host.reconciled) != 1 || !host.reconciled[0][name] || host.reconciled[0][other] {
			t.Errorf("it was cleaned up with %v running, want the one shown alone", host.reconciled)
		}
	})
}

// A SIGN WHILE CUSTODY ASKS STOPS IT THERE, before anything around the machine is cleaned up, and one while it cleans up
// keeps the lease.
func TestASignWhileCustodyAsksOrCleansUpKeepsTheLease(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		asking, cleaning bool
	}{
		"while it asks":      {asking: true},
		"while it cleans up": {cleaning: true},
		"none":               {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := leftBehind(t, config.ProviderDocker)
			instance := provider.InstanceName(lease.ID)

			jit := &durableFakeJIT{fakeJIT: &fakeJIT{setID: 7}}
			r.jit = jit

			synctest.Test(t, func(t *testing.T) {
				r.holdWithEvidence(lease, instance, lease.RequestID,
					custodyEvidence{absentSince: time.Now().Add(-2 * strayGrace)})

				r.mu.Lock()
				r.custody[lease.ID].registrationRemoved = false
				r.mu.Unlock()

				if tc.cleaning {
					jit.onEnsure = func(context.Context) { r.seen(lease.ID) }
				}

				hold := make(chan struct{})
				p.hang(instance, hold)

				tended := make(chan error, 1)
				go func() { tended <- r.Tend(t.Context()) }()

				synctest.Wait()

				if tc.asking {
					r.seen(lease.ID)
				}

				close(hold)

				if err := <-tended; err != nil {
					t.Fatalf("Tend: %v", err)
				}
			})

			if cleaned := len(jit.ensureCalls) > 0; cleaned == tc.asking {
				t.Errorf("its registration was removed %v, want %v", cleaned, !tc.asking)
			}

			if held, want := r.HoldsInCustodyForTest(lease.ID), tc.asking || tc.cleaning; held != want {
				t.Errorf("held %v, want %v", held, want)
			}
		})
	}
}

// THAT ANOTHER PROCESS HOLDS A JOB OUTWEIGHS A "NOT THERE" THAT WAS SETTLED ALREADY, whoever is told so.
func TestAHolderElsewhereOutweighsASettledAbsence(t *testing.T) {
	t.Parallel()

	for name, held := range map[string]bool{"held here still": true, "held here no more": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, ledger, r, lease := leftBehind(t, config.ProviderDocker)

			if err := r.Recover(t.Context()); err != nil || len(r.notGone([]string{lease.ID})) != 0 {
				t.Fatalf("Recover = %v, want the job said gone", err)
			}

			if held {
				r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)
				r.alloc = &refusing{reportingLedger: ledger, elsewhere: true}
				r.renewHeld(t.Context())
			} else {
				r.toldElsewhere(lease.ID)
			}

			if len(r.notGone([]string{lease.ID})) != 1 || !r.Holding() {
				t.Errorf("it is still taken for gone, holding %v", r.Holding())
			}
		})
	}
}

// AN ACCOUNT IS LOOKED AT AGAIN BEFORE IT IS ACTED ON, so what a sign came of since is in it, once.
func TestAnAccountIsLookedAtAgain(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)

	r.newRound()

	acct, err := r.accounted(t.Context(), nil, nil)
	if err != nil || len(acct.instances) != 0 || len(acct.gone) != 1 {
		t.Fatalf("accounted = %+v, %v; want the job said gone", acct, err)
	}

	r.lookAgain(&acct)

	if len(acct.instances) != 0 {
		t.Fatal("it is kept with no sign")
	}

	r.seen(lease.ID)

	for range 2 {
		r.lookAgain(&acct)
	}

	if len(acct.instances) != 1 || acct.instances[0].Name != provider.InstanceName(lease.ID) || len(acct.gone) != 0 {
		t.Errorf("it holds %v and says %v gone, want the job kept once", acct.instances, acct.gone)
	}
}

// "NOT THERE" ENDS NO ENTRY THAT ANOTHER TOOK THE PLACE OF, which alone hears the signs since.
func TestAnEntryThatWasReplacedIsNotBelievedGone(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	r.hold(lease, name, lease.RequestID)

	r.mu.Lock()
	look := lookFor{c: r.custody[lease.ID]}
	r.mu.Unlock()

	r.hold(lease, name, lease.RequestID)
	r.seen(lease.ID)

	if _, gone := r.believe(look, func() { t.Error("it was acted on") }); gone {
		t.Error("the entry that was replaced was believed gone")
	}
}

// A CONTAINER LISTED BEFORE ITS LAUNCH HAD STARTED IT is that launch's, not a stopped one for a recovery to end.
func TestARecoveryLeavesWhatThisProcessWasLaunching(t *testing.T) {
	t.Parallel()

	for when, launching := range map[string]bool{
		"launched beside the list": true, "under way before the list": true, "left by another": false,
	} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := leftBehind(t, config.ProviderDocker)
			instance := provider.InstanceName(lease.ID)
			p.live = map[string]*provider.Instance{instance: {ID: instance, Name: instance}}

			var returned func()
			if when == "under way before the list" {
				returned = r.holdWhileLaunching(lease, instance, lease.RequestID)
			}

			p.listing(func() error {
				if when == "launched beside the list" {
					returned = r.holdWhileLaunching(lease, instance, lease.RequestID)
				}

				// IT RETURNS BEFORE THE RECOVERY ACTS ON THE LIST.
				if returned != nil {
					returned()
				}

				return nil
			})

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			if ended := len(p.destroyed) > 0; ended == launching {
				t.Errorf("it was ended %v, want %v", ended, !launching)
			}
		})
	}
}

// WHAT IS CLEANED UP AFTER A REPORT LOOKS AGAIN: a job that a sign came of as it was sent keeps what it has.
func TestASignDuringTheReportKeepsWhatAJobHas(t *testing.T) {
	t.Parallel()

	for name, look := range map[string]func(*Runner, context.Context) error{
		"a recovery": (*Runner).Recover,
		"a sweep":    (*Runner).Sweep,
	} {
		for of, signed := range map[string]bool{"a sign": true, "none": false} {
			t.Run(name+", "+of, func(t *testing.T) {
				t.Parallel()

				_, ledger, r, lease := leftBehind(t, config.ProviderDocker)
				instance := provider.InstanceName(lease.ID)

				if err := r.Recover(t.Context()); err != nil {
					t.Fatalf("Recover: %v", err)
				}

				rules := &fakeEgressHost{}
				r.egress, r.checkpoints = rules, t.TempDir()

				measured := filepath.Join(r.checkpoints, instance+checkpointSuffix)
				if err := os.WriteFile(measured, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}

				r.alloc = &refusing{reportingLedger: ledger, reported: func() {
					if signed {
						r.seen(lease.ID)
					}
				}}

				if err := look(r, t.Context()); err != nil {
					t.Fatalf("it failed: %v", err)
				}

				if len(rules.reconciled) != 1 || rules.reconciled[0][instance] != signed {
					t.Errorf("it was cleaned up with %v, want the job among what runs %v", rules.reconciled, signed)
				}

				// ONLY A RECOVERY REMOVES WHAT WAS MEASURED.
				_, err := os.Stat(measured)
				if kept, want := err == nil, signed || name == "a sweep"; kept != want {
					t.Errorf("what was measured of it is there %v, want %v", kept, want)
				}
			})
		}
	}
}

// A JOB FOUND BY A LOOKUP THAT OUTLIVED ALL THAT WAS KNOWN OF IT is recorded, and waited for. A workspace is not.
func TestALookupThatOutlivesWhatItAskedAboutRecordsAJob(t *testing.T) {
	t.Parallel()

	for name, workspace := range map[string]bool{"a job": false, "a workspace": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := leftBehind(t, config.ProviderDocker)
			instance := provider.InstanceName(lease.ID)

			if err := r.Recover(t.Context()); err != nil {
				t.Fatalf("Recover: %v", err)
			}

			r.hold(lease, instance, lease.RequestID)

			r.mu.Lock()
			if workspace {
				r.unlisted.charged = map[string]bool{lease.ID: true}
			}
			delete(r.unlisted.records, lease.ID)
			r.mu.Unlock()

			synctest.Test(t, func(t *testing.T) {
				hold := make(chan struct{})
				p.hang(instance, hold)
				p.found(instance)

				if a := r.ask(t.Context(), instance)(); !errors.Is(a.err, errUnlistedNoAnswer) {
					t.Fatalf("the lookup answered %+v, want none in its time", a)
				}

				r.mu.Lock()
				delete(r.custody, lease.ID)
				delete(r.unlisted.records, lease.ID)
				r.unlisted.charged = map[string]bool{}
				r.mu.Unlock()

				if r.Holding() {
					t.Fatal("it is still known of, so this proves nothing")
				}

				close(hold)
				synctest.Wait()

				if r.Holding() == workspace {
					t.Errorf("a drain waits for it: %v", workspace)
				}
			})
		})
	}
}

// startingHost answers a lookup with what it held as it was asked, once hold is closed, and has asks run as it starts a
// machine, before that machine is there.
type startingHost struct {
	*fakeProvider

	asks         func()
	looked, hold chan struct{}
}

func (h *startingHost) Launch(ctx context.Context, spec provider.Spec) (*provider.Instance, error) {
	h.asks()

	return h.fakeProvider.Launch(ctx, spec)
}

func (h *startingHost) Find(ctx context.Context, name string) (*provider.Instance, bool, error) {
	inst, found, err := h.fakeProvider.Find(ctx, name)
	close(h.looked)
	<-h.hold

	return inst, found, err
}

// WHAT A LOOKUP MADE WHILE A MACHINE STARTED SAYS is nothing of it once it has started.
func TestALookupFromBeforeAStartSaysNothingOfIt(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := &startingHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker},
		looked: make(chan struct{}), hold: make(chan struct{})}
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)

	lease := assignedLease(t, a)
	instance := provider.InstanceName(lease.ID)

	var said func() answer

	p.asks = func() {
		said = r.ask(t.Context(), instance)
		<-p.looked
	}

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: lease.RequestID, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	close(p.hold)

	if a := said(); !errors.Is(a.err, errMoved) {
		t.Errorf("the lookup answered %+v, want that it moved since", a)
	}
}

// AN ADOPTION THAT TAKES THE PLACE OF A JOB BEING ENDED sees its stop through, though its lease was read before.
func TestAnAdoptionKeepsAStopAlreadyAsked(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)
	name := provider.InstanceName(lease.ID)

	r.hold(lease, name, lease.RequestID)
	r.adopt(lease, stillHere(name))

	r.mu.Lock()
	defer r.mu.Unlock()

	if c := r.custody[lease.ID]; c == nil || !c.discard || c.phase != alloc.PhaseTeardown {
		t.Errorf("the entry that took its place is %+v, want its stop kept", c)
	}
}

// A MACHINE WHOSE STOP WAS CONFIRMED IS NONE THAT MAY BE HERE AFTER ALL, though it has no record.
func TestAStoppedMachineIsNotLookedForAgain(t *testing.T) {
	t.Parallel()

	_, _, r, lease := leftBehind(t, config.ProviderDocker)

	if got := r.notGone([]string{lease.ID}); len(got) != 1 {
		t.Fatalf("notGone = %v for one nothing is known of", got)
	}

	r.mu.Lock()
	r.stopConfirmedLocked(lease.ID)
	r.mu.Unlock()

	if got := r.notGone([]string{lease.ID}); len(got) != 0 {
		t.Errorf("notGone = %v once its stop is confirmed", got)
	}
}
