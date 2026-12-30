package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// slowHost is a backend with nothing on it, that takes its time to say so.
type slowHost struct {
	*fakeProvider

	takes time.Duration
	// hangs are names whose find returns only once until is closed.
	hangs map[string]bool
	until chan struct{}

	mu        sync.Mutex
	out, most int
}

func (h *slowHost) Find(_ context.Context, name string) (*provider.Instance, bool, error) {
	h.mu.Lock()
	h.out++
	h.most = max(h.most, h.out)
	h.mu.Unlock()

	if h.hangs[name] {
		<-h.until
	} else {
		time.Sleep(h.takes)
	}

	h.mu.Lock()
	h.out--
	h.mu.Unlock()

	return nil, false, nil
}

// EVERY JOB THAT ENDED IS SAID GONE IN ONE ROUND (#2655), though asked one after the other they would need more than its
// time, since the next round believes none of it. NEVER MORE THAN maxRoundOut ARE OUT, those of earlier rounds that
// hang among them, but for the one that is always let out, so that these keep nothing else from being asked.
func TestARoundAsksSeveralAtOnce(t *testing.T) {
	t.Parallel()

	for _, hung := range []int{0, 3, maxRoundOut} {
		t.Run(fmt.Sprintf("%d hang", hung), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				p := &slowHost{
					fakeProvider: &fakeProvider{kind: config.ProviderDocker}, takes: time.Second,
					hangs: map[string]bool{}, until: make(chan struct{}),
				}
				r := New(orderWorldOf(&alloc.Lease{}), "host", &fakeJIT{setID: 7}, p, nil)
				r.unlisted.charged = map[string]bool{}

				lose := func(prefix string, n int) (ids []string) {
					for i := range n {
						id := fmt.Sprintf("%s%030d", prefix, i)
						ids = append(ids, id)
						r.missed(id, errJailGone)
					}

					return ids
				}

				for _, id := range lose("aa", hung) {
					p.hangs[provider.InstanceName(id)] = true
				}

				// THEIR TIME PASSES, and they are left out.
				if hung > 0 {
					r.tendUntold(t.Context())
				}

				if out := r.questionsOut(); out < hung {
					t.Fatalf("%d questions are out, want the %d that hang", out, hung)
				}

				p.mu.Lock()
				p.most = p.out
				p.mu.Unlock()

				// ALONE FROM HERE, for how many are out at once to be this round's doing.
				r.mu.Lock()
				clear(r.unlisted.records)
				r.mu.Unlock()

				n := 20
				if hung == 0 {
					p.takes, n = 5*time.Second, 40
				}

				ids := lose("bb", n)
				r.tendUntold(t.Context())

				for _, id := range ids {
					if rec := r.unlisted.records[id]; rec == nil || rec.state != recordGone {
						t.Fatalf("a job that ended is recorded as %+v after a round, want gone", rec)
					}
				}

				if want := max(maxRoundOut, hung+1); p.most != want {
					t.Errorf("%d questions were out at once, want %d", p.most, want)
				}

				close(p.until)
			})
		})
	}
}

// A CONFIRMED STOP IS FINAL FOR ITS LEASE (#2655), which gets one machine and no other: its destroy is answered done,
// and once more if it is sent again, without a word of the backend's about it, whether or not the node had lost sight of
// it. It says nothing of another lease of the request.
func TestAConfirmedStopIsFinal(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ unknown, other bool }{
		"lost sight of":                {},
		"never lost sight of":          {unknown: true},
		"another lease of the request": {other: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := lost(t)
			compute := provider.InstanceName(lease.ID)

			if tc.unknown {
				r.forgetUntold(lease.ID)
			}

			r.mu.Lock()
			r.running[lease.RequestID] = &provider.Instance{ID: compute, Name: compute, Running: true}
			r.runningLease[lease.RequestID] = lease
			r.mu.Unlock()

			other := strings.Repeat("c", len(lease.ID))
			if tc.other {
				ledger.pair = map[string]*alloc.Lease{other: {ID: other, RequestID: lease.RequestID, Node: r.node}}
				p.say(provider.InstanceName(other), errJailGone)
			}

			asked := p.askedOf(compute)

			for range 2 {
				if tc.other {
					r.missed(other, errJailGone)
				}

				if err := r.Destroy(t.Context(), lease.RequestID); (err == nil) == tc.other {
					t.Errorf("a destroy whose stop was confirmed answered %v, want done %v", err, !tc.other)
				}

				// NOR DOES A SWEEP LOSE SIGHT OF IT while its lease is still charged.
				if err := r.Sweep(t.Context()); err != nil {
					t.Fatalf("Sweep: %v", err)
				}
			}

			if p.askedOf(compute) != asked || r.unlisted.records[lease.ID] != nil {
				t.Errorf("the backend was asked %d times about a machine that is stopped, and its record is %+v",
					p.askedOf(compute)-asked, r.unlisted.records[lease.ID])
			}

			if !slices.Equal(p.destroyAttempts, []string{compute}) {
				t.Errorf("stopped %v, want the one machine once", p.destroyAttempts)
			}

			// KEPT NO LONGER THAN ITS LEASE IS CHARGED HERE.
			if err := ledger.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
				t.Fatalf("Release: %v", err)
			}

			if err := r.Sweep(t.Context()); err != nil || len(r.unlisted.stopped) != 0 {
				t.Errorf("Sweep = %v, and %v is remembered of leases that are over", err, r.unlisted.stopped)
			}
		})
	}
}

// A STOP THAT IS NOT CONFIRMED PROVES NOTHING, and what was known of its lease stays.
func TestAStopThatIsNotConfirmedForgetsNothing(t *testing.T) {
	t.Parallel()

	for name, says := range map[string]error{"asked for": nil, "failed": errListBroke} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := lost(t)
			compute := provider.InstanceName(lease.ID)
			r.provider = &unconfirmingHost{jaillessHost: p, says: says}

			if _, err := r.stop(t.Context(), stillHere(compute)); !errors.Is(err, says) {
				t.Fatalf("the stop answered %v", err)
			}

			if r.unlisted.records[lease.ID] == nil {
				t.Error("a job whose machine may still run was forgotten")
			}
		})
	}
}

// NOR IS A STOP UNDONE BY A RECOVERY that works from a list of before it (#2655), whichever of the two comes first and
// though the host answers nothing any more: the destroy is answered done, and nothing is waited for once the lease is over.
func TestAStaleRecoveryUndoesNoStop(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		before, after func(r *Runner, lease *alloc.Lease)
		// once says that no other destroy comes.
		stopped, once bool
	}{
		"no destroy comes again":   {after: adoptStale, stopped: true, once: true},
		"taken up after the stop":  {after: adoptStale, stopped: true},
		"taken up before the stop": {before: adoptStale, stopped: true},
		"lost sight of after it":   {after: func(r *Runner, lease *alloc.Lease) { r.lose(lease.ID) }, stopped: true},
		"taken up and not stopped": {after: adoptStale},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, _, r, lease := lost(t)
			r.forgetUntold(lease.ID)
			p.say(provider.InstanceName(lease.ID), errListBroke)

			if tc.before != nil {
				tc.before(r, lease)
			}

			if tc.stopped {
				r.stopConfirmed(lease.ID)
			}

			if tc.after != nil {
				tc.after(r, lease)
			}

			// THE DESTROY THAT STOPPED IT, whose last look at what is held comes after the recovery's take.
			if err := r.unlistedRequest(t.Context(), lease.RequestID); (err == nil) != tc.stopped {
				t.Errorf("the destroy that stopped it answered %v, want done %v", err, tc.stopped)
			}

			if !tc.once {
				if err := r.Destroy(t.Context(), lease.RequestID); (err == nil) != tc.stopped {
					t.Errorf("a destroy answered %v, want done %v", err, tc.stopped)
				}
			}

			if !tc.stopped {
				return
			}

			// ITS LISTENER RELEASES THE LEASE on that answer.
			if err := r.alloc.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseDone); err != nil {
				t.Fatalf("release: %v", err)
			}

			// A SWEEP MAY READ THE CHARGES BEFORE ANYTHING IS TENDED.
			if err := r.Sweep(t.Context()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			if err := r.Tend(t.Context()); err != nil {
				t.Errorf("Tend: %v", err)
			}

			if r.Holding() {
				t.Error("a drain waits for a machine whose stop was confirmed")
			}
		})
	}
}

// A HOLD THAT SETTLES ON A CONFIRMED STOP RELEASES ITS LEASE AS WHAT IT WAS: a launch that failed is no job done.
func TestAConfirmedStopReleasesALeaseAsItWas(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		hold func(r *Runner, lease *alloc.Lease)
		want alloc.Phase
	}{
		"a launch that failed": {want: alloc.PhaseFailed, hold: func(r *Runner, lease *alloc.Lease) {
			r.hold(lease, provider.InstanceName(lease.ID), lease.RequestID)
		}},
		"a job that was taken up": {want: alloc.PhaseDone, hold: adoptStale},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, lease := lost(t)
			p.say(provider.InstanceName(lease.ID), errListBroke)
			tc.hold(r, lease)
			r.stopConfirmed(lease.ID)

			if err := r.Tend(t.Context()); err != nil {
				t.Fatalf("Tend: %v", err)
			}

			if got := archivedOutcome(t, ledger.Allocator, lease.ID); got != string(tc.want) || r.Holding() {
				t.Errorf("released as %q and holding %v, want %q and nothing held", got, r.Holding(), tc.want)
			}
		})
	}
}

// A WORKSPACE'S COMPUTE HOLDS NO DRAIN ONCE ITS CHARGE IS GONE EITHER, whether a list still names it or not.
func TestAWorkspaceWhoseChargeIsGoneHoldsNoDrain(t *testing.T) {
	t.Parallel()

	p, ledger, r, _ := lost(t)
	r.unlisted.records = nil

	id := strings.Repeat("c", workspace.IDLength)
	name := provider.InstanceName(id)
	ledger.computes = map[string]workspace.Kind{id: workspace.KindWorkspace}
	p.passed = map[string]error{name: errJailGone}

	sweep := func() bool {
		t.Helper()

		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		r.mu.Lock()
		defer r.mu.Unlock()

		return r.unlisted.records[id] != nil && !r.workspaceLocked(id)
	}

	if sweep() {
		t.Error("a workspace is taken for a job")
	}

	ledger.computes = nil

	if sweep() {
		t.Error("a workspace the list names is taken for a job once its charge is gone")
	}

	p.passed = nil

	if sweep() {
		t.Error("a workspace no list names is taken for a job once its charge is gone")
	}

	// ITS CHARGE GOES IN THE SWEEP THAT FIRST LOSES SIGHT OF IT, so no record ever saw the two together.
	r.mu.Lock()
	r.unlisted.records, r.unlisted.charged = nil, map[string]bool{id: true}
	r.mu.Unlock()
	p.passed = map[string]error{name: errJailGone}

	if sweep() {
		t.Error("a workspace is taken for a job where its charge goes as it is lost sight of")
	}
}

// WHAT A DRAIN WAITS FOR IS IN WHAT THIS HOST SAYS IT RUNS, its lease over or not.
func TestAJobThatMayRunIsInTheInventory(t *testing.T) {
	t.Parallel()

	p, _, r, _ := lost(t)
	id := strings.Repeat("f", workspace.IDLength)
	p.say(provider.InstanceName(id), errJailGone)
	r.missed(id, errJailGone)

	for _, held := range []bool{false, true} {
		if held {
			r.mu.Lock()
			r.running[99] = &provider.Instance{ID: id, Name: provider.InstanceName(id)}
			r.runningLease[99] = &alloc.Lease{ID: id, RequestID: 99}
			r.mu.Unlock()
		}

		if ids, err := r.Inventory(t.Context()); err != nil || !slices.Contains(ids, id) || !r.Holding() {
			t.Errorf("held here %v: Inventory = %v, %v, holding %v; want %s among them", held, ids, err, r.Holding(), id)
		}
	}
}

// WHAT ITS HOST SAID OF A MACHINE OUTLIVES ITS LEASE, until its host says otherwise: a list that leaves it out and a
// lookup with no answer do not, and one read before a newer answer does not take that back.
func TestWhatAHostSaidOutlivesTheLease(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		learn func(r *Runner, id string)
		// want is its record's state once its lease is over, zero for none. named is that the list says it may run, and meanwhile what is learnt as the charges are read.
		named     bool
		meanwhile func(r *Runner, id string)
		want      recordState
	}{
		"found by name": {want: recordMissing, learn: func(r *Runner, id string) { r.learntLocked(id, recordHere, nil) }},
		"another process holds it, and then no answer": {learn: func(r *Runner, id string) {
			r.leaveToHolderLocked(id)
			r.learntLocked(id, recordMissing, errListBroke)
		}},
		"it may run, found, and then no answer": {want: recordMissing, learn: func(r *Runner, id string) {
			r.learntLocked(id, recordMissing, errJailGone)
			r.learntLocked(id, recordHere, nil)
			r.learntLocked(id, recordMissing, errListBroke)
		}},
		"a list shows it, and then no answer": {want: recordMissing, learn: func(r *Runner, id string) {
			r.learntLocked(id, recordMissing, errJailGone)
			r.seenLocked(id)
			r.learntLocked(id, recordMissing, errListBroke)
		}},
		"gone, and an older list says it may run": {
			named: true, want: recordGone,
			learn:     func(r *Runner, id string) { r.learntLocked(id, recordMissing, errJailGone) },
			meanwhile: func(r *Runner, id string) { r.learntLocked(id, recordGone, nil) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p, ledger, r, _ := lost(t)
			id := strings.Repeat("f", workspace.IDLength)
			locked := func(f func(r *Runner, id string)) {
				r.mu.Lock()
				defer r.mu.Unlock()

				f(r, id)
			}

			locked(tc.learn)

			// BEFORE THE SWEEP, which asks again and says it anew.
			locked(func(r *Runner, id string) {
				if rec := r.unlisted.records[id]; tc.want == recordMissing && rec.state == recordMissing &&
					!errors.Is(rec.why, provider.ErrMayRun) {
					t.Errorf("its record says %v, want that it may still run", rec.why)
				}
			})

			// ITS HOST IS ASKED FOR IT, and gives no answer.
			p.say(provider.InstanceName(id), errListBroke)

			if tc.named {
				p.passed = map[string]error{provider.InstanceName(id): errJailGone}
			}

			if tc.meanwhile != nil {
				ledger.afterRead = func() { locked(tc.meanwhile) }
			}

			if err := r.Sweep(t.Context()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			locked(func(r *Runner, id string) {
				rec := r.unlisted.records[id]
				if rec == nil && tc.want == 0 {
					return
				}

				if rec == nil || rec.state != tc.want {
					t.Errorf("its record is %+v, want state %d", rec, tc.want)
				}
			})
		})
	}
}

// releaseFails is a ledger whose first release does.
type releaseFails struct {
	*reportingLedger

	failed bool
}

func (l *releaseFails) Release(ctx context.Context, id string, epoch int64, outcome alloc.Phase) error {
	if !l.failed {
		l.failed = true

		return errLedgerAway
	}

	return l.reportingLedger.Release(ctx, id, epoch, outcome)
}

var errLedgerAway = errors.New("the ledger is away")

// A MACHINE SEEN HERE AND THEN GONE IS OVER FOR GOOD, as one whose stop was confirmed is: a release that fails is tried
// again without asking a host that answers no more.
func TestAMachineProvedGoneIsNotAskedAboutAgain(t *testing.T) {
	t.Parallel()

	p, ledger, r, lease := lost(t)
	away := &releaseFails{reportingLedger: ledger}
	r.alloc = away

	adoptStale(r, lease)
	p.say(provider.InstanceName(lease.ID), nil)

	if err := r.Tend(t.Context()); !errors.Is(err, errLedgerAway) || !r.Holding() {
		t.Fatalf("a tend whose release failed answered %v, holding %v", err, r.Holding())
	}

	p.say(provider.InstanceName(lease.ID), errListBroke)

	if err := r.Tend(t.Context()); err != nil || r.Holding() {
		t.Errorf("the next answered %v, holding %v, want its lease released", err, r.Holding())
	}
}

func adoptStale(r *Runner, lease *alloc.Lease) {
	r.adopt(lease, stillHere(provider.InstanceName(lease.ID)))
}

// A CLOUD'S STOP IS NOT KEPT, for nothing there is recorded or ever forgotten.
func TestACloudsStopIsNotKept(t *testing.T) {
	t.Parallel()

	r := New(orderWorldOf(&alloc.Lease{}), "host", &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderEC2}, nil)

	if _, err := r.stop(t.Context(), stillHere(provider.InstanceName(strings.Repeat("a", 32)))); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if len(r.unlisted.stopped) != 0 {
		t.Errorf("kept %v", r.unlisted.stopped)
	}
}

// unconfirmingHost confirms no stop.
type unconfirmingHost struct {
	*jaillessHost

	says error
}

func (h *unconfirmingHost) Destroy(context.Context, string) (provider.Teardown, error) {
	return provider.TeardownRequested, h.says
}

// A STOPPED MACHINE THAT ANOTHER PROCESS OF THIS NODE HOLDS IS NOT NOTHING EITHER (#2655): a recovery leaves it, and it
// may run again.
func TestARecoveryRecordsAStoppedMachineItLeaves(t *testing.T) {
	t.Parallel()

	h := newHandoverHost(t)
	first, _ := h.process(t)
	h.launch(t, first)
	h.p.live[h.name].Running = false
	h.rec.heldElsewhere.Store(true)

	r := New(&claimingLedger{recordingLedger: h.rec}, h.host, &fakeJIT{setID: 7}, h.p, nil)
	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if err := r.Destroy(t.Context(), h.lease.RequestID); err == nil || !r.Holding() || len(h.p.destroyAttempts) != 0 {
		t.Errorf("a destroy answered %v, holding %v, ended %v; want could-not-tell and nothing ended", err, r.Holding(),
			h.p.destroyAttempts)
	}
}

// A PLACE THAT ANOTHER'S QUESTION LEAVES IS TAKEN AT ONCE (#2655), one an earlier round left to hang or one somebody
// else asks beside it, and not only once one of the round's own is answered. TART IS ASKED ONE AT A TIME.
func TestARoundTakesAPlaceAsItIsLeft(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		kind config.ProviderKind
		// late says the others' questions were past their time as the round began.
		late bool
		want time.Duration
	}{
		"left by an earlier round": {kind: config.ProviderDocker, late: true, want: 10 * time.Second},
		"asked beside it":          {kind: config.ProviderDocker, want: 10 * time.Second},
		"on Tart":                  {kind: config.ProviderTart, want: 27 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				p := &slowHost{
					fakeProvider: &fakeProvider{kind: tc.kind}, takes: 9 * time.Second,
					hangs: map[string]bool{}, until: make(chan struct{}),
				}
				r := New(orderWorldOf(&alloc.Lease{}), "host", &fakeJIT{setID: 7}, p, nil)

				var old, ids []string
				for i := range maxRoundOut {
					old = append(old, fmt.Sprintf("aa%030d", i))
					p.hangs[provider.InstanceName(old[i])] = true
					ids = append(ids, fmt.Sprintf("bb%030d", i))
				}

				switch {
				case tc.late:
					r.askRound(t.Context(), old)
				case tc.kind == config.ProviderDocker:
					for _, id := range old {
						go func() {
							if found, err := r.askUnlisted(t.Context(), provider.InstanceName(id)); err != nil || found {
								t.Errorf("who asked beside the round was answered %v, %v", found, err)
							}
						}()
					}

					synctest.Wait()
				}

				p.mu.Lock()
				p.most = 0
				p.mu.Unlock()

				time.AfterFunc(time.Second, func() { close(p.until) })

				began := time.Now()
				answers := r.askRound(t.Context(), ids[:3])

				for _, id := range ids[:3] {
					if a, answered := answers[id]; !answered || a.err != nil || a.found {
						t.Errorf("%s was answered %v, %+v", id, answered, a)
					}
				}

				if took := time.Since(began); took != tc.want || tc.kind == config.ProviderTart && p.most != 1 {
					t.Errorf("three questions of nine seconds took %s with %d at once, want %s", took, p.most, tc.want)
				}
			})
		})
	}
}

// A JOB ANOTHER PROCESS OF THIS NODE HOLDS IS NOT NOTHING (#2655): once this one let it go, its destroy is not answered
// done and a drain waits, whatever sweeps and tends come between. One takes it up once that process has ended.
func TestAJobAnotherProcessHoldsIsNotNothing(t *testing.T) {
	t.Parallel()

	h, ledger, r := exitHost(t, false)

	if err := r.Tend(t.Context()); err != nil {
		t.Fatalf("Tend: %v", err)
	}

	lease, err := ledger.Lease(t.Context(), h.lease.ID)
	if err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := errors.Join(r.Sweep(t.Context()), r.Tend(t.Context())); err != nil {
			t.Fatalf("Sweep and Tend: %v", err)
		}

		if held := r.CustodyLeases(); len(held) != 0 {
			t.Errorf("the node holds %v, want it left to its holder", held)
		}

		if err := r.Destroy(t.Context(), lease.RequestID); err == nil {
			t.Error("a destroy was answered done while another process runs the job")
		}

		if !r.Holding() {
			t.Error("a drain ends while another process runs the job")
		}
	}

	if len(h.p.destroyAttempts) != 0 {
		t.Errorf("destroyed %v, want nothing", h.p.destroyAttempts)
	}

	ledger.mu.Lock()
	ledger.moves = true
	ledger.mu.Unlock()

	if err := r.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if held := r.CustodyLeases(); !slices.Equal(held, []string{h.lease.ID}) {
		t.Errorf("the node holds %v once that process ended, want the job", held)
	}
}

// A LIST THAT KEEPS FAILING IS NAMED WITH HOW MANY JOBS ARE MISSING (#2655), and no more once it answers; what its caller
// gave up on says nothing of the host.
func TestADrainNamesAListThatKeepsFailing(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	p, _, r, _ := lost(t, clockOf(func() time.Time { return now }))

	named := func() string {
		for _, said := range r.Awaited() {
			if strings.HasPrefix(said, "this host's list has failed") {
				return said
			}
		}

		return ""
	}

	over, stop := context.WithCancel(t.Context())
	stop()
	p.listing(func() error { return over.Err() })

	for range 2 {
		if err := r.Sweep(over); err == nil {
			t.Fatal("a sweep given up on answered nothing")
		}
	}

	if got := named(); got != "" {
		t.Errorf("sweeps that were given up on are named %q", got)
	}

	p.listing(func() error { return errListBroke })

	for i := range 3 {
		if err := r.Sweep(t.Context()); !errors.Is(err, errListBroke) {
			t.Fatalf("Sweep = %v", err)
		}

		if got := named(); (got != "") != (i > 0) {
			t.Errorf("after %d failed lists it names %q", i+1, got)
		}

		now = now.Add(5 * time.Minute)
	}

	want := "this host's list has failed 3 times in a row since 2026-12-28T09:00:00Z, with 1 job(s) missing: " +
		errListBroke.Error()
	if got := named(); got != want {
		t.Errorf("it names %q, want %q", got, want)
	}

	p.listing(nil)

	if err := r.Sweep(t.Context()); err != nil || named() != "" {
		t.Errorf("once it answered (%v) it names %q", err, named())
	}
}

// THE WAY OUT OF A WAIT FOR A JOB WHOSE HOST SAYS NOTHING MORE (#2655), its lease released by force: this process goes on
// waiting and names it, and the next one, which was told nothing of it, does not.
func TestOnlyTheNextProcessLetsASilentHostsJobGo(t *testing.T) {
	t.Parallel()

	a, host := newAllocatorWithHost(t)
	p := &jaillessHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
	r := New(a, host, &fakeJIT{setID: 7}, p, nil)
	lease := assignedLease(t, a)
	name := provider.InstanceName(lease.ID)

	if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
		t.Fatalf("Launch: %v", err)
	}

	p.live = nil
	p.say(name, errListBroke)

	// ONLINE, IT IS REFUSED. Once its completion is dealt with nobody renews it, so it is quarantined, and is then released on
	// the spot.
	if _, err := a.ForceRelease(t.Context(), lease.ID); !errors.Is(err, alloc.ErrBadTransition) {
		t.Fatalf("ForceRelease of a lease that is online = %v, want it refused", err)
	}

	if err := a.ExpireForTest(t.Context(), lease.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}

	if _, err := a.Reap(t.Context()); err != nil {
		t.Fatalf("Reap: %v", err)
	}

	if said, err := a.ForceRelease(t.Context(), lease.ID); err != nil || said.Pending {
		t.Fatalf("ForceRelease = %+v, %v; want it released", said, err)
	}

	if err := errors.Join(r.Sweep(t.Context()), r.Tend(t.Context())); err != nil {
		t.Fatalf("Sweep and Tend: %v", err)
	}

	if got := r.Awaited(); !r.Holding() || len(got) != 1 || !strings.HasPrefix(got[0], lease.ID+" (request 11) held here") {
		t.Errorf("holding %v and waiting for %q, want the job named", r.Holding(), got)
	}

	next := New(a, host, &fakeJIT{setID: 7}, p, nil)
	if err := next.Recover(t.Context()); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	if got := next.Awaited(); next.Holding() || len(got) != 0 {
		t.Errorf("the next process holds %v and waits for %q, want nothing", next.Holding(), got)
	}
}

// A RUNNING JOB IS NAMED WHILE ITS HOST DOES NOT ANSWER for its machine (#2655), and not once it says that it is gone. Its
// lease is this process's to renew either way.
func TestARunningJobIsNamedAsItsHostAnswers(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		says error
		want string
	}{
		"not there": {},
		"no answer": {
			says: errListBroke, want: ", and its host has not said whether its machine is gone, first lost sight of at 2026-12-28T09:00:00Z",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
			a, host := newAllocatorWithHost(t)
			p := &jaillessHost{fakeProvider: &fakeProvider{kind: config.ProviderDocker}}
			r := New(a, host, &fakeJIT{setID: 7}, p, nil, clockOf(func() time.Time { return now }))
			lease := assignedLease(t, a)

			if err := r.Launch(t.Context(), lease, dockerSpec(), Job{RequestID: 11, Event: "push"}); err != nil {
				t.Fatalf("Launch: %v", err)
			}

			if got := r.RunningLeases(); !slices.Equal(got, []string{lease.ID}) {
				t.Fatalf("running %v, want the job", got)
			}

			p.live = nil
			p.say(provider.InstanceName(lease.ID), tc.says)

			if err := r.Sweep(t.Context()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}

			if got := r.RunningLeases(); !slices.Equal(got, []string{lease.ID}) {
				t.Errorf("running %v, want the job", got)
			}

			var want []string
			if tc.want != "" {
				want = []string{lease.ID + " (request 11) held here" + tc.want}
			}

			if got := r.Awaited(); !slices.Equal(got, want) || r.Holding() != (tc.want != "") {
				t.Errorf("holding %v and waiting for %q, want %q", r.Holding(), got, want)
			}
		})
	}
}
