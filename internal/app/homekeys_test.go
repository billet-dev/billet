package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/workspacectl"
)

const (
	lostCompute  = "fedcba9876543210fedcba9876543210"
	otherCompute = "00112233445566778899aabbccddeeff"
	// othersHome is a home no owner of this ledger's has.
	othersHome = "home-of-another-deployment"
)

// listedCephHomes is fakeCephHomes over a store that lists its keys: a revocation takes one away.
type listedCephHomes struct {
	*fakeCephHomes

	// keys are the store's keys by their home's name, and foreign the names made outside billet.
	keys    map[string][]alloc.HomeKey
	foreign map[string][]string
	// place is where a listing says it was read, cephPlace when empty; listErr fails HomeKeys, and
	// listing, when set, runs once a home's keys were read and before they are answered.
	place   string
	listErr error
	listing func()
	// unread is a home whose keys never answer.
	unread string
	asked  int
	// marked says the store is marked this deployment's, and another that it is another's.
	marked, another bool
	// homesAt is where the homes themselves are listed, cephPlace when empty.
	homesAt string
	// claiming, when set, runs before a claim asks whether it may be made.
	claiming func()
}

var _ workspacectl.HomeKeyLister = (*listedCephHomes)(nil)

func (l *listedCephHomes) HomesListed(context.Context) (workspacectl.ListedHomes, error) {
	if l.another {
		return workspacectl.ListedHomes{}, workspacectl.ErrAnotherDeployment
	}

	names := make([]string, 0, len(l.keys))
	for name := range l.keys {
		names = append(names, name)
	}

	slices.Sort(names)

	return workspacectl.ListedHomes{Place: cmp.Or(l.homesAt, cephPlace), Ours: l.marked, Names: names}, nil
}

func (l *listedCephHomes) ClaimHomes(ctx context.Context, proved func(string) bool,
	ready func(context.Context) error,
) (workspacectl.ListedHomes, error) {
	listed, err := l.HomesListed(ctx)
	if err != nil || l.marked || slices.ContainsFunc(listed.Names, func(name string) bool { return !proved(name) }) {
		return listed, err
	}

	if l.claiming != nil {
		l.claiming()
	}

	if err := ready(ctx); err != nil {
		return workspacectl.ListedHomes{}, err
	}

	l.marked, listed.Ours = true, true

	return listed, nil
}

func (*listedCephHomes) HomeName(o nodeapi.HomeOwner) string {
	return fmt.Sprintf("home-%d-%d", o.Org, o.User)
}

func (l *listedCephHomes) HomeKeys(_ context.Context, name string) (workspacectl.HomeKeys, error) {
	l.asked++

	if l.listErr != nil {
		return workspacectl.HomeKeys{}, l.listErr
	}

	if name == l.unread {
		return workspacectl.HomeKeys{}, errors.New("this home did not answer")
	}

	place := l.place
	if place == "" {
		place = cephPlace
	}

	out := workspacectl.HomeKeys{Place: place, Keys: slices.Clone(l.keys[name]), Foreign: l.foreign[name]}

	if l.listing != nil {
		l.listing()
	}

	return out, nil
}

func (l *listedCephHomes) Revoke(ctx context.Context, owner nodeapi.HomeOwner, compute, place, entity string) error {
	if err := l.fakeCephHomes.Revoke(ctx, owner, compute, place, entity); err != nil {
		return err
	}

	name := l.HomeName(owner)
	l.keys[name] = slices.DeleteFunc(l.keys[name], func(k alloc.HomeKey) bool { return k.Entity == entity })

	return nil
}

func keyOf(compute string) alloc.HomeKey {
	return alloc.HomeKey{Compute: compute, Entity: fakeEntity(compute)}
}

// listedHomesRun is a controller over listedCephHomes with a workspace running, whose owner's home holds its key.
type listedHomesRun struct {
	ctl   *workspacectl.Controller
	homes *listedCephHomes
	clock *tokenClock
	a     *alloc.Allocator
	// ours is the owner's home's name, and running the workspace's compute.
	ours, running string
	log           *syncBuffer
	db            *state.DB
	dir           string
}

func newListedHomesRun(t *testing.T) listedHomesRun {
	t.Helper()

	clock := &tokenClock{t: time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)}
	homes := &listedCephHomes{fakeCephHomes: &fakeCephHomes{place: cephPlace}, keys: map[string][]alloc.HomeKey{},
		foreign: map[string][]string{}}

	log := &syncBuffer{}

	ctl, a, wire, db, dir := controllerLogging(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}},
		slog.New(slog.NewTextHandler(log, nil)),
		workspacectl.WithClock(clock.now), workspacectl.WithHomes(homes))

	homes.a = a

	wire.mu.Lock()
	wire.homes = []string{config.HomesCephFS}
	wire.mu.Unlock()

	ws := runningWorkspace(t, ctl, a)
	ours := homes.HomeName(nodeapi.HomeOwner{Org: ws.OrganisationID, User: ws.OwnerID})
	homes.keys[ours] = []alloc.HomeKey{keyOf(ws.CurrentCompute)}

	return listedHomesRun{ctl: ctl, homes: homes, clock: clock, a: a, ours: ours, running: ws.CurrentCompute,
		log: log, db: db, dir: dir}
}

// anHourOn runs the passes of the sweep an hour on.
func anHourOn(t *testing.T, ctl *workspacectl.Controller, clock *tokenClock) {
	t.Helper()

	clock.advance(time.Hour + time.Minute)
	passes(t, ctl, 2)
}

// A KEY A RESTORED LEDGER FORGOT IS REVOKED (#1279), and beside it in the same home the key of the
// workspace that runs is kept, as is one made outside billet.
func TestAKeyTheLedgerForgotIsRevoked(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	ctl, homes, clock, a, ours, running := r.ctl, r.homes, r.clock, r.a, r.ours, r.running
	homes.keys[ours] = append(homes.keys[ours], keyOf(lostCompute))
	homes.foreign[ours] = []string{"admin-made"}

	report, err := reportHomeKeys(t.Context(), homes, a)
	if err != nil || !slices.Equal(report.Forgotten, []string{fakeEntity(lostCompute)}) ||
		!slices.Equal(report.Foreign, []string{"admin-made"}) || len(report.Unproved)+len(report.Uncertain) != 0 {
		t.Fatalf("the check reported %+v, %v, want the forgotten key and the foreign one", report, err)
	}

	anHourOn(t, ctl, clock)

	if got := homes.revocations(); !slices.Equal(got, []string{lostCompute + " " + cephPlace}) {
		t.Fatalf("revoked %v, want the forgotten key alone", got)
	}

	if got := homes.keys[ours]; !slices.Equal(got, []alloc.HomeKey{keyOf(running)}) {
		t.Fatalf("the home holds %v, want the running workspace's key", got)
	}

	if owed := keysOwed(t, a, lostCompute); len(owed) != 0 {
		t.Fatalf("the revoked key is still owed at %v", owed)
	}
}

// WHERE ANOTHER DEPLOYMENT KEEPS ITS HOMES NOTHING IS SWEPT (#2436), not even a key the ledger forgot in a home of
// its own, the pass says so, and the check's report is that refusal; and once the other's marker is gone the same
// controller marks the store its own and sweeps it.
func TestNothingIsSweptWhereAnotherDeploymentKeepsItsHomes(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(lostCompute))
	r.homes.another, r.homes.marked = true, false

	r.clock.advance(time.Hour + time.Minute)

	if err := r.ctl.Pass(t.Context()); !errors.Is(err, workspacectl.ErrAnotherDeployment) {
		t.Fatalf("Pass: %v, want it to say another deployment keeps its homes there", err)
	}

	if _, err := reportHomeKeys(t.Context(), r.homes, r.a); !errors.Is(err, workspacectl.ErrAnotherDeployment) {
		t.Errorf("the check's report: %v, want that refusal", err)
	}

	if got := r.homes.revocations(); len(got) != 0 || r.homes.marked {
		t.Fatalf("revoked %v, marked %v, in a store another deployment keeps its homes in", got, r.homes.marked)
	}

	r.homes.another = false

	anHourOn(t, r.ctl, r.clock)

	if got := r.homes.revocations(); !slices.Equal(got, []string{lostCompute + " " + cephPlace}) || !r.homes.marked {
		t.Errorf("revoked %v, marked %v, want the forgotten key alone, and the store marked", got, r.homes.marked)
	}
}

// ANOTHER DEPLOYMENT'S KEYS ARE NEVER TOUCHED, AND ARE REPORTED (#1279): two deployments that share a
// volume and group by mistake each see the other's homes, whose keys no row of theirs names.
func TestAnotherDeploymentsHomeKeysAreReportedAndNeverRevoked(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	ctl, homes, clock, a, ours := r.ctl, r.homes, r.clock, r.a, r.ours
	homes.keys[othersHome] = []alloc.HomeKey{keyOf(otherCompute)}
	// BESIDE ONE THAT IS OURS TO REVOKE, so the sweep is known to have run.
	homes.keys[ours] = append(homes.keys[ours], keyOf(lostCompute))

	// NEITHER SWEEP FAILS ON IT: another's home is counted, never tried and refused.
	for range 2 {
		clock.advance(time.Hour + time.Minute)

		if err := ctl.Pass(t.Context()); err != nil {
			t.Fatalf("Pass: %v", err)
		}
	}

	if got := homes.revocations(); !slices.Equal(got, []string{lostCompute + " " + cephPlace}) {
		t.Fatalf("revoked %v, want our forgotten key alone", got)
	}

	if owed := keysOwed(t, a, otherCompute); len(owed) != 0 {
		t.Fatalf("the other deployment's key was recorded owed at %v", owed)
	}

	report, err := reportHomeKeys(t.Context(), homes, a)
	if err != nil || !slices.Equal(report.Unproved, []UnprovedHome{{Name: othersHome, Keys: 1}}) ||
		len(report.Forgotten) != 0 {
		t.Fatalf("the check reported %+v, %v, want the other's home by name with its one key", report, err)
	}
}

// A CHARGED COMPUTE'S KEY WITH NO RECORD IS NEVER REVOKED: here its record is at another place.
func TestAChargedComputesUnrecordedKeyIsKept(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	ctl, homes, clock, a, running := r.ctl, r.homes, r.clock, r.a, r.running
	homes.place = "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	homes.homesAt = homes.place

	before := homes.asked
	anHourOn(t, ctl, clock)

	if homes.asked == before {
		t.Fatal("no home's keys were listed, so this case proves nothing")
	}

	if got := homes.revocations(); len(got) != 0 {
		t.Fatalf("a charged compute's key was revoked: %v", got)
	}

	if owed := keysOwed(t, a, running); !slices.Equal(owed, []string{cephPlace}) {
		t.Fatalf("the running compute's key is owed at %v, want only where it was recorded", owed)
	}

	if report, err := reportHomeKeys(t.Context(), homes, a); err != nil ||
		!slices.Equal(report.Uncertain, []string{fakeEntity(running)}) {
		t.Fatalf("the check reported %+v, %v, want it could-not-tell", report, err)
	}
}

// THE LEDGER IS READ AFTER THE LISTING: a start's record made while its home was being listed accounts for its key,
// so nothing is said to be left. TestAChargedComputesUnrecordedKeyIsKept is the same key with no such record.
func TestAKeyRecordedWhileItsHomeIsListedIsAccountedFor(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	r.homes.place = "cephfs 0b7e5a40-d93c-4e23-8289-ff75d0d39b85 homes/billet"
	r.homes.homesAt = r.homes.place

	staged := false
	r.homes.listing = func() {
		r.homes.listing = nil
		staged = true

		homes, err := r.a.ComputeHomes(t.Context(), r.running)
		if err != nil || len(homes) != 1 {
			t.Errorf("ComputeHomes = %+v, %v", homes, err)

			return
		}

		if err := r.a.RecordComputeHome(t.Context(), r.running, r.homes.place, fakeEntity(r.running), homes[0].Org,
			homes[0].User); err != nil {
			t.Errorf("the start's record during the listing: %v", err)
		}
	}

	anHourOn(t, r.ctl, r.clock)

	if !staged || strings.Contains(r.log.String(), "nothing here revokes") || len(r.homes.revocations()) != 0 {
		t.Fatalf("a key recorded during its listing (staged %v) was not accounted for: %s", staged, r.log.String())
	}
}

// A HOME OF MANY KEYS IS JUDGED WHOLE, past one transaction's worth, and a home that cannot be read does not keep
// the sweep from the next.
func TestASweepPassesAnUnreadHomeAndJudgesEveryKey(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)

	const forgotten = 70
	for i := range forgotten {
		r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(fmt.Sprintf("%032x", i+1)))
	}

	r.homes.keys["a-home-listed-first"] = nil
	r.homes.unread = "a-home-listed-first"

	anHourOn(t, r.ctl, r.clock)

	if got := r.homes.revocations(); len(got) != forgotten {
		t.Fatalf("revoked %d keys, want the %d forgotten", len(got), forgotten)
	}

	if got := r.homes.keys[r.ours]; !slices.Equal(got, []alloc.HomeKey{keyOf(r.running)}) {
		t.Fatalf("the home holds %v, want the running workspace's key", got)
	}
}

// A HOME IS ASKED ONLY WITH ITS WHOLE ALLOWANCE LEFT: homes slow to answer leave the last one to the next pass,
// where it has its own, rather than to a moment it would fail in on every sweep.
func TestASlowHomeLeavesTheNextItsWholeAllowance(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	r.homes.keys["a-home-1"], r.homes.keys["a-home-2"] = nil, nil
	r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(lostCompute))
	r.homes.listing = func() { r.clock.advance(6 * time.Second) }

	r.clock.advance(time.Hour + time.Minute)

	before := r.homes.asked
	passes(t, r.ctl, 1)

	if got := r.homes.asked - before; got != 2 || len(r.homes.revocations()) != 0 {
		t.Fatalf("the first pass asked %d homes at 6 s each, want 2 of its 20 s", got)
	}

	passes(t, r.ctl, 1)

	if got := r.homes.revocations(); !slices.Equal(got, []string{lostCompute + " " + cephPlace}) {
		t.Fatalf("the next pass revoked %v, want the last home's forgotten key", got)
	}
}

// A SWEEP LEFT TO THE NEXT PASS IS DROPPED WHERE THE STORE IS NO LONGER THIS DEPLOYMENT'S ALONE (#2436), or is another
// store: what was proved as it began says nothing of either.
func TestTheRestOfASweepIsDroppedOnceTheStoreIsNotOurs(t *testing.T) {
	t.Parallel()

	for name, change := range map[string]func(*listedCephHomes){
		"another deployment's marker": func(l *listedCephHomes) { l.another = true },
		"another place":               func(l *listedCephHomes) { l.homesAt = "cephfs elsewhere" },
	} {
		r := newListedHomesRun(t)
		r.homes.keys["a-home-1"], r.homes.keys["a-home-2"] = nil, nil
		r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(lostCompute))
		r.homes.listing = func() { r.clock.advance(6 * time.Second) }

		r.clock.advance(time.Hour + time.Minute)
		passes(t, r.ctl, 1)

		asked := r.homes.asked
		change(r.homes)

		if err := r.ctl.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "no more homes' keys were swept") {
			t.Errorf("%s: Pass: %v, want the rest of the sweep dropped", name, err)
		}

		if r.homes.asked != asked || len(r.homes.revocations()) != 0 {
			t.Errorf("%s: the sweep went on: %d more homes asked, %v revoked", name, r.homes.asked-asked,
				r.homes.revocations())
		}
	}
}

// A CONTROLLER REPLACED AS IT LISTED THE HOMES MARKS NOTHING (#2436): its successor may keep its homes elsewhere, and
// a marker left here would refuse whoever is given this store next.
func TestAReplacedControllerMarksNoStore(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)

	if _, err := r.db.ClaimController(t.Context(), "incumbent", ctlDeployment); err != nil {
		t.Fatalf("ClaimController: %v", err)
	}

	staged := false
	r.homes.marked = false
	r.homes.claiming = func() {
		staged = true

		other, err := state.OpenAdmin(t.Context(), r.dir)
		if err != nil {
			t.Errorf("open a second handle on the ledger: %v", err)

			return
		}

		defer func() { _ = other.Close() }()

		ledgertest.StageSuccessor(t, other, "successor")
	}

	r.clock.advance(time.Hour + time.Minute)

	if err := r.ctl.Pass(t.Context()); err == nil || !staged || r.homes.marked {
		t.Errorf("Pass: %v, staged %v, marked %v; want it refused and the store unmarked", err, staged, r.homes.marked)
	}
}

// A HOME'S KEYS LISTED AT ANOTHER STORE THAN THE HOMES WERE ARE LEFT: that store was not told they are ours.
func TestKeysListedAtAnotherStoreAreNeverOwed(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(lostCompute))
	r.homes.place = "cephfs elsewhere"
	r.clock.advance(time.Hour + time.Minute)

	if err := r.ctl.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "cephfs elsewhere") {
		t.Errorf("Pass: %v, want it to say where the keys were listed", err)
	}

	if owed := keysOwed(t, r.a, lostCompute); len(owed) != 0 {
		t.Errorf("a key at another store is owed at %v", owed)
	}
}

// THE CHECK'S REPORT JUDGES NO KEY LISTED AT ANOTHER STORE THAN THE HOMES, as the sweep does not.
func TestTheReportJudgesNoKeyListedAtAnotherStore(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	r.homes.keys[r.ours] = append(r.homes.keys[r.ours], keyOf(lostCompute))
	r.homes.place = "cephfs elsewhere"

	report, err := reportHomeKeys(t.Context(), r.homes, r.a)
	if err != nil || len(report.Unread) != 1 || len(report.Forgotten) != 0 {
		t.Errorf("the report is %+v, %v, want the home unread and no key judged", report, err)
	}
}

// `billet check` IS TOLD WHOSE THE HOMES' VOLUME IS WITHOUT A LEDGER (#2436): a control plane that never started, with
// an identity or none yet, is refused by another deployment's marker, and a listing that could not be read is neither.
func TestTheHomesVolumeIsJudgedBeforeAControlPlaneStarts(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)

	conf := filepath.Join(t.TempDir(), "ceph.conf")
	if err := os.WriteFile(conf, []byte("[global]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	minted := t.TempDir()

	mine, err := state.DeploymentID(minted)
	if err != nil {
		t.Fatal(err)
	}

	const monmap = `{"fsid":"3ca15a40-d93c-4e23-8289-ff75d0d39b85","mons":[{"name":"a","public_addrs":` +
		`{"addrvec":[{"type":"v2","addr":"10.20.0.5:3300"}]}}]}`

	other := "billet-deployment-" + otherCompute

	for name, tc := range map[string]struct {
		dir, listing string
		marked       bool
		want         string
		// named is server.deployment_id.
		named string
	}{
		"a standby not started, named ours": {dir: t.TempDir(), marked: true, named: mine,
			listing: `[{"name":"billet-deployment-` + mine + `"}]`},
		"marked ours":              {dir: minted, listing: `[{"name":"billet-deployment-` + mine + `"}]`, marked: true, want: ""},
		"unmarked":                 {dir: minted, listing: `[]`, marked: false, want: ""},
		"another's":                {dir: minted, listing: `[{"name":"` + other + `"}]`, marked: false, want: "this deployment is " + mine},
		"another's, no identity":   {dir: t.TempDir(), listing: `[{"name":"` + other + `"}]`, marked: false, want: "holds no deployment's identity yet"},
		"a listing that was not":   {dir: minted, listing: `null`, marked: false, want: "not what"},
		"a marker naming no one's": {dir: minted, listing: `[{"name":"billet-deployment-x"}]`, marked: false, want: "could not be told"},
	} {
		stub := "#!/bin/sh\ncase \"$*\" in *\"mon dump\"*) echo '" + monmap + "' ;; *) echo '" + tc.listing + "' ;; esac\n"
		if err := forkSafeWriteFile(filepath.Join(bin, "ceph"), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}

		cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: tc.dir, DeploymentID: tc.named, Workspaces: &config.WorkspacesConfig{
			Homes: &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &config.CephFSHomesConfig{ConfPath: conf,
				FS: "homes", Group: "billet", User: "billet-homes", Size: config.GiB}}}}}

		marked, err := HomesVolumeMarked(t.Context(), cfg)
		if marked != tc.marked || (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) ||
			errors.Is(err, workspacectl.ErrAnotherDeployment) != strings.HasPrefix(name, "another's") {
			t.Errorf("%s: HomesVolumeMarked = %v, %v, want %v and %q", name, marked, err, tc.marked, tc.want)
		}
	}
}

// THE DEBT OUTLIVES THE LISTING: a revocation that stopped after the key left the store's list, its
// sessions not proved evicted, is asked again.
func TestAForgottenKeysRevocationIsRetriedOnceTheStoreListsItNoMore(t *testing.T) {
	t.Parallel()

	r := newListedHomesRun(t)
	ctl, homes, clock, a, ours, running := r.ctl, r.homes, r.clock, r.a, r.ours, r.running
	homes.keys[ours] = append(homes.keys[ours], keyOf(lostCompute))
	homes.set(func(f *fakeCephHomes) { f.revokeErr = errors.New("the eviction went unanswered") })
	clock.advance(time.Hour + time.Minute)

	if err := ctl.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "went unanswered") {
		t.Fatalf("Pass: %v, want the failed revocation", err)
	}

	if owed := keysOwed(t, a, lostCompute); len(owed) != 1 {
		t.Fatalf("the failed revocation left the key owed at %v, want one place", owed)
	}

	homes.keys[ours] = []alloc.HomeKey{keyOf(running)}
	homes.set(func(f *fakeCephHomes) { f.revokeErr = nil })
	clock.advance(10 * time.Minute)
	passes(t, ctl, 1)

	if got := homes.revocations(); !slices.Equal(got, []string{lostCompute + " " + cephPlace}) {
		t.Fatalf("revoked %v, want the key the store no longer lists", got)
	}
}

// AN IDENTITY THAT CANNOT LIST KEYS IS SAID, AND NOT ASKED EVERY PASS; a home that could not be read is
// asked again sooner than the hour.
func TestAnUnreadListingRevokesNothingAndIsAskedAgain(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		err   error
		again time.Duration
	}{
		{"no caps", workspacectl.ErrHomeKeysUnlistable, time.Hour},
		{"unanswered", errors.New("the manager did not answer"), 5 * time.Minute},
	} {
		r := newListedHomesRun(t)
		ctl, homes, clock, ours := r.ctl, r.homes, r.clock, r.ours
		homes.keys[ours] = append(homes.keys[ours], keyOf(lostCompute))
		homes.listErr = tc.err
		clock.advance(time.Hour + time.Minute)

		if err := ctl.Pass(t.Context()); !errors.Is(err, tc.err) {
			t.Fatalf("%s: Pass answered %v", tc.name, err)
		}

		asked := homes.asked
		homes.listErr = nil
		clock.advance(tc.again - time.Second)
		passes(t, ctl, 1)

		if homes.asked != asked || len(homes.revocations()) != 0 {
			t.Fatalf("%s: asked again before %v", tc.name, tc.again)
		}

		clock.advance(2 * time.Second)
		passes(t, ctl, 1)

		if got := homes.revocations(); len(got) != 1 {
			t.Fatalf("%s: after %v, revoked %v, want the forgotten key", tc.name, tc.again, got)
		}
	}
}
