package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

func pushLedger(t *testing.T) (*Allocator, time.Time) {
	t.Helper()

	a := newAllocator(t, Limits{MaxVCPU: 8, MaxMemory: 32 * config.GiB}, []config.Tier{tier("small", 2, 8*config.GiB)})
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }

	exec := func(query string, args ...any) {
		t.Helper()
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), query, args...)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	for _, s := range []struct {
		id, subject string
		expires     time.Time
		endedAt     string
	}{{"live", "7", now.Add(time.Hour), ""}, {"ended", "7", now.Add(time.Hour), ts(now)},
		{"expired", "7", now.Add(-time.Second), ""}, {"live8", "8", now.Add(time.Hour), ""}} {
		exec(`INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, subject_id,
			created_at, expires_at, ended_at) VALUES ($1, $2, 'c', 'github', 'github', 'octocat', $3, $4, $5, $6)`,
			s.id, "token-"+s.id, s.subject, ts(now.Add(-time.Hour)), ts(s.expires), s.endedAt)
	}
	for _, w := range []struct {
		id, state, compute string
		owner              int64
	}{{"w-running", "running", "c1", 7}, {"w-stopped", "suspended", "", 7}, {"w-other", "running", "c2", 8},
		{"w-nocompute", "running", "", 7}} {
		exec(`INSERT INTO workspaces (id, owner, organisation, repository, name, golden_id, volume, state,
			current_compute, owner_id, created_at, updated_at)
			VALUES ($1, 'o', 'acme', 'acme/api', $1, 'g', 'v', $2, $3, $4, $5, $5)`,
			w.id, w.state, w.compute, w.owner, ts(now))
	}

	return a, now
}

func pushSub(id string, owner int64, session, endpoint string) PushSubscription {
	return PushSubscription{ID: id, OwnerID: owner, SessionID: session, EndpointHash: "h-" + endpoint,
		Service: "google", DataKeyID: "dk", Sealed: "sealed-" + id}
}

// everyPushSession counts every standing session, as an edge that reads every issuer's links would.
func everyPushSession(PushSession) bool { return true }

func recordPushSub(t *testing.T, a *Allocator, s PushSubscription) (string, bool, error) {
	t.Helper()

	return a.RecordPushSubscription(t.Context(), s, everyPushSession)
}

// seedPushSubs writes subscriptions as rows, past the writer's rules: those of sessions that stood once and
// no longer do.
func seedPushSubs(t *testing.T, a *Allocator, subs ...PushSubscription) {
	t.Helper()

	for _, s := range subs {
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `INSERT INTO push_subscriptions (subscription_id, owner_id,
				session_id, endpoint_hash, service, data_key_id, sealed, created_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, s.ID, s.OwnerID, s.SessionID, s.EndpointHash, s.Service,
				s.DataKeyID, s.Sealed, ts(time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)))

			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A PERSON'S DEVICES ARE ONE ROW EACH AND AT MOST TEN: the same endpoint subscribing again keeps its row's id
// and replaces its keys, an eleventh is refused, and another person's count is their own.
func TestAPersonsDevicesAreOneRowEachAndBounded(t *testing.T) {
	a, _ := pushLedger(t)

	id, written, err := recordPushSub(t, a, pushSub("s0", 7, "live", "e0"))
	if err != nil || id != "s0" || !written {
		t.Fatalf("RecordPushSubscription = %q, %t, %v", id, written, err)
	}
	// THE SAME DEVICE UNDER ANOTHER ID IS ANSWERED ITS ROW, NOTHING WRITTEN: what was sealed for the other id
	// would not open as the row's.
	other := pushSub("s0-other", 7, "live", "e0")
	other.Sealed = "sealed for another id"
	if id, written, err := recordPushSub(t, a, other); err != nil || id != "s0" || written {
		t.Errorf("the same device under another id = %q, %t, %v; want its row s0 and nothing written", id, written, err)
	}
	again := pushSub("s0", 7, "live", "e0")
	again.Sealed = "resealed"
	if id, written, err := recordPushSub(t, a, again); err != nil || id != "s0" || !written {
		t.Errorf("the same device sealed for its row = %q, %t, %v", id, written, err)
	}
	for i := 1; i < MaxPushSubscriptions; i++ {
		if _, _, err := recordPushSub(t, a, pushSub(fmt.Sprintf("s%d", i), 7, "live",
			fmt.Sprintf("e%d", i))); err != nil {
			t.Fatalf("device %d: %v", i, err)
		}
	}
	if _, _, err := recordPushSub(t, a, pushSub("s10", 7, "live", "e10")); !errors.Is(err,
		ErrTooManyPushSubscriptions) {
		t.Errorf("an eleventh device: %v", err)
	}
	if _, _, err := recordPushSub(t, a, pushSub("other", 8, "live8", "f0")); err != nil {
		t.Errorf("another person's first device: %v", err)
	}

	devices, err := a.PushDevices(t.Context(), 7)
	if err != nil || len(devices) != MaxPushSubscriptions {
		t.Fatalf("PushDevices = %d, %v", len(devices), err)
	}
	live, err := a.LivePushSubscriptions(t.Context(), 7, time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		if s.ID == "s0" && s.Sealed != "resealed" {
			t.Errorf("the device subscribed again kept %q", s.Sealed)
		}
	}
}

// ONLY A STANDING SESSION'S DEVICES ARE SENT TO, AND THE REST ARE SWEPT: ended and expired sessions' devices
// are neither listed to send to nor kept, and their workspaces are not read.
func TestOnlyAStandingSessionsDevicesAreSentToAndTheRestSwept(t *testing.T) {
	a, now := pushLedger(t)

	if _, _, err := recordPushSub(t, a, pushSub("live", 7, "live", "a")); err != nil {
		t.Fatal(err)
	}
	seedPushSubs(t, a, pushSub("ended", 7, "ended", "b"), pushSub("expired", 7, "expired", "c"),
		pushSub("other-ended", 8, "ended", "d"))

	live, err := a.LivePushSubscriptions(t.Context(), 7, now)
	if err != nil || len(live) != 1 || live[0].ID != "live" {
		t.Errorf("the live subscriptions are %+v (%v), want the standing session's alone", live, err)
	}

	ws, err := a.PushWorkspaces(t.Context(), now, "", 100)
	if err != nil || len(ws) != 1 || ws[0].ID != "w-running" || ws[0].CurrentCompute != "c1" || ws[0].OwnerID != 7 {
		t.Errorf("the workspaces to read are %+v (%v), want the running one of the owner with a standing session", ws, err)
	}

	// AN OBSERVATION IS KEPT ONLY ON THE COMPUTE THE WORKSPACE STILL RUNS ON.
	for _, o := range []PushObservation{{WorkspaceID: "w-stopped", ComputeID: "", Observed: "x"},
		{WorkspaceID: "w-running", ComputeID: "c-old", Observed: "x"}} {
		if kept, err := a.RecordPushObservation(t.Context(), o); err != nil || kept {
			t.Errorf("an observation of %s on %q was kept (%v)", o.WorkspaceID, o.ComputeID, err)
		}
	}
	if kept, err := a.RecordPushObservation(t.Context(), PushObservation{WorkspaceID: "w-running", ComputeID: "c1",
		Run: "r1", Observed: "working@1", Pending: "waiting", PushedAt: now}); err != nil || !kept {
		t.Fatalf("the running workspace's observation: %t, %v", kept, err)
	}

	subs, observed, err := a.SweepPush(t.Context(), now)
	if err != nil || subs != 3 || observed != 0 {
		t.Errorf("SweepPush = %d, %d, %v; want the three of sessions that do not stand and no observation", subs,
			observed, err)
	}
	devices, err := a.PushDevices(t.Context(), 7)
	if err != nil || len(devices) != 1 || devices[0].ID != "live" {
		t.Errorf("after the sweep the devices are %+v (%v)", devices, err)
	}
	got, found, err := a.PushObserved(t.Context(), "w-running")
	if err != nil || !found || got.Observed != "working@1" || got.Pending != "waiting" || !got.PushedAt.Equal(now) ||
		got.Run != "r1" {
		t.Errorf("the running workspace's observation read back %+v, %t, %v", got, found, err)
	}

	// ITS OWNER'S LAST DEVICE GONE, WHAT WAS OBSERVED GOES TOO: a device subscribed again starts afresh.
	if removed, err := a.DeletePushSubscription(t.Context(), 7, "live", "live"); err != nil || !removed {
		t.Fatal(err)
	}
	if _, observed, err := a.SweepPush(t.Context(), now); err != nil || observed != 1 {
		t.Errorf("an owner with no device left kept %d observations (%v)", 1-observed, err)
	}
}

// A SESSION RELINKED TO ANOTHER GITHUB ACCOUNT STOPS BEING SENT THE FIRST ACCOUNT'S NAMES: a subscription stands
// only while its session's GitHub person is its owner.
func TestARelinkedSessionsDevicesNoLongerStand(t *testing.T) {
	a, now := pushLedger(t)

	exec := func(query string, args ...any) {
		t.Helper()
		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), query, args...)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind, issuer, subject, created_at,
		expires_at, linked_id, linked_login) VALUES ('oidc', 'token-oidc', 'c', 'oidc', 'corp', 'someone', $1, $2, 7,
		'octocat')`, ts(now.Add(-time.Hour)), ts(now.Add(time.Hour)))
	if _, _, err := recordPushSub(t, a, pushSub("via-oidc", 7, "oidc", "o")); err != nil {
		t.Fatal(err)
	}
	// WHAT A SEND IS DECIDED FROM IS THE SESSION'S KIND AND ISSUER, which the caller holds to the edge's linking.
	session, stands, err := a.PushSubscriptionStands(t.Context(), "via-oidc", "sealed-via-oidc", now)
	if err != nil || !stands || session != (PushSession{Kind: "oidc", Issuer: "corp"}) {
		t.Fatalf("a linked session's device stands %t as %+v (%v)", stands, session, err)
	}
	if live, err := a.LivePushSubscriptions(t.Context(), 7, now); err != nil || len(live) != 1 ||
		live[0].Session != (PushSession{Kind: "oidc", Issuer: "corp"}) {
		t.Errorf("the linked account's live devices are %+v (%v)", live, err)
	}
	// A SEAL IT DOES NOT HOLD DOES NOT STAND, while the one it holds does.
	if _, stands, err := a.PushSubscriptionStands(t.Context(), "via-oidc", "another seal", now); err != nil || stands {
		t.Errorf("a subscription stood under a seal it does not hold (%v)", err)
	}

	// A LINK WITH NO LOGIN IS NO LINK, as the edge reads one.
	exec(`UPDATE edge_sessions SET linked_login = '' WHERE session_id = 'oidc'`)
	if _, stands, err := a.PushSubscriptionStands(t.Context(), "via-oidc", "sealed-via-oidc", now); err != nil ||
		stands {
		t.Errorf("a link with no login stands for the device (%v)", err)
	}
	exec(`UPDATE edge_sessions SET linked_login = 'octocat', linked_id = 8 WHERE session_id = 'oidc'`)
	if _, stands, err := a.PushSubscriptionStands(t.Context(), "via-oidc", "sealed-via-oidc", now); err != nil ||
		stands {
		t.Errorf("a session relinked to another account still stands for the first's device (%v)", err)
	}
	if live, err := a.LivePushSubscriptions(t.Context(), 7, now); err != nil || len(live) != 0 {
		t.Errorf("the first account's live devices are %+v (%v)", live, err)
	}
}

// A DEVICE IS SUBSCRIBED ONLY FROM A SESSION THAT STANDS FOR ITS OWNER, read in the write: an ended or
// expired session's, or another person's, is refused.
func TestADeviceIsSubscribedOnlyFromAStandingSessionOfItsOwner(t *testing.T) {
	a, _ := pushLedger(t)

	for _, s := range []PushSubscription{pushSub("e", 7, "ended", "e"), pushSub("x", 7, "expired", "x"),
		pushSub("o", 8, "live", "o"), pushSub("n", 7, "nobody", "n")} {
		if _, _, err := recordPushSub(t, a, s); !errors.Is(err, ErrPushSessionEnded) {
			t.Errorf("%s from session %s: %v", s.ID, s.SessionID, err)
		}
	}
	if devices, err := a.PushDevices(t.Context(), 7); err != nil || len(devices) != 0 {
		t.Errorf("refused subscriptions were kept: %+v (%v)", devices, err)
	}
}

// ONE DEVICE IS ONE PERSON'S AT A TIME: a browser that switched accounts and subscribed again is no longer
// sent the first person's names.
func TestOneDeviceIsOnePersonsAtATime(t *testing.T) {
	a, _ := pushLedger(t)

	if _, _, err := recordPushSub(t, a, pushSub("first", 7, "live", "shared")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordPushSub(t, a, pushSub("kept", 7, "live", "own")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordPushSub(t, a, pushSub("second", 8, "live8", "shared")); err != nil {
		t.Fatal(err)
	}
	if devices, err := a.PushDevices(t.Context(), 7); err != nil || len(devices) != 1 || devices[0].ID != "kept" {
		t.Errorf("the first person holds %+v (%v), want their other device alone", devices, err)
	}
	if devices, err := a.PushDevices(t.Context(), 8); err != nil || len(devices) != 1 {
		t.Errorf("the second person holds %+v (%v)", devices, err)
	}
}

// A PERSON'S FIRST STANDING DEVICE STARTS FROM A FRESH LOOK, and the last push's time stays: what was owed
// while they held none is not sent to it, and a later device leaves what is owed alone.
func TestAFirstDeviceStartsFromAFreshLook(t *testing.T) {
	a, now := pushLedger(t)

	observe := func(run string) {
		t.Helper()
		if kept, err := a.RecordPushObservation(t.Context(), PushObservation{WorkspaceID: "w-running",
			ComputeID: "c1", Run: run, Observed: "finished@1", Pending: "finished", PushedAt: now}); err != nil || !kept {
			t.Fatalf("observe: %t, %v", kept, err)
		}
	}

	// A DEVICE WHOSE SESSION ENDED IS NO STANDING DEVICE.
	seedPushSubs(t, a, pushSub("old", 7, "ended", "old"))
	observe("r1")
	if _, _, err := recordPushSub(t, a, pushSub("first", 7, "live", "a")); err != nil {
		t.Fatal(err)
	}
	got, found, err := a.PushObserved(t.Context(), "w-running")
	if err != nil || !found || got.Run != "" || got.Pending != "" || !got.PushedAt.Equal(now) {
		t.Errorf("after the first standing device, what was observed is %+v (%t, %v)", got, found, err)
	}

	// A STANDING DEVICE WHOSE SESSION'S LINK THE EDGE DOES NOT READ DOES NOT COUNT: the next device is the
	// first that does, and starts from a fresh look.
	observe("r-uncounted")
	if _, _, err := a.RecordPushSubscription(t.Context(), pushSub("counted", 7, "live", "c"),
		func(s PushSession) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if got, _, err := a.PushObserved(t.Context(), "w-running"); err != nil || got.Run != "" || got.Pending != "" {
		t.Errorf("devices that do not count kept what was owed: %+v (%v)", got, err)
	}

	observe("r2")
	if _, _, err := recordPushSub(t, a, pushSub("second", 7, "live", "b")); err != nil {
		t.Fatal(err)
	}
	if got, _, err := a.PushObserved(t.Context(), "w-running"); err != nil || got.Run != "r2" ||
		got.Pending != "finished" {
		t.Errorf("a second device reset what was owed: %+v (%v)", got, err)
	}
}

// A SERVICE'S "GONE" FORGETS ONLY THE SUBSCRIPTION IT WAS SENT AS: one its device replaced since is kept.
func TestAGoneForgetsOnlyTheRevisionSentTo(t *testing.T) {
	a, _ := pushLedger(t)

	if _, _, err := recordPushSub(t, a, pushSub("d", 7, "live", "e")); err != nil {
		t.Fatal(err)
	}
	replaced := pushSub("d", 7, "live", "e")
	replaced.Sealed = "replaced"
	if _, _, err := recordPushSub(t, a, replaced); err != nil {
		t.Fatal(err)
	}
	if err := a.ForgetPushSubscription(t.Context(), "d", "sealed-d"); err != nil {
		t.Fatal(err)
	}
	if devices, err := a.PushDevices(t.Context(), 7); err != nil || len(devices) != 1 {
		t.Errorf("a replaced subscription was forgotten for its old revision: %+v (%v)", devices, err)
	}
	if err := a.ForgetPushSubscription(t.Context(), "d", "replaced"); err != nil {
		t.Fatal(err)
	}
	if devices, err := a.PushDevices(t.Context(), 7); err != nil || len(devices) != 0 {
		t.Errorf("the revision sent to stayed: %+v (%v)", devices, err)
	}
}

// A PERSON REMOVES ONLY THEIR OWN DEVICE, A SERVICE'S GONE FORGETS ONE, AND A SESSION'S SIGN-OUT DROPS ITS
// OWN.
func TestADeviceIsRemovedOnlyByItsOwnerItsServiceOrItsSession(t *testing.T) {
	a, _ := pushLedger(t)

	for _, s := range []PushSubscription{pushSub("mine", 7, "live", "a"), pushSub("theirs", 8, "live8", "b"),
		pushSub("gone", 7, "live", "c")} {
		if _, _, err := recordPushSub(t, a, s); err != nil {
			t.Fatal(err)
		}
	}
	// A SESSION OF ITS OWN, BY THE EDGE'S GRAMMAR FOR ONE, whose end drops its device in the end's write.
	const signedOut = "0123456789abcdef0123456789abcdef"
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash, kind,
			issuer, subject, subject_id, created_at, expires_at) VALUES ($1, 'token-so', 'c', 'github', 'github',
			'octocat', '7', $2, $3)`, signedOut, ts(time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)),
			ts(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)))

		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordPushSub(t, a, pushSub("other-session", 7, signedOut, "d")); err != nil {
		t.Fatal(err)
	}

	if removed, err := a.DeletePushSubscription(t.Context(), 7, "live", "theirs"); err != nil || removed {
		t.Errorf("removing another's device = %t, %v", removed, err)
	}
	if removed, err := a.DeletePushSubscription(t.Context(), 7, "live", "mine"); err != nil || !removed {
		t.Errorf("removing one's own = %t, %v", removed, err)
	}
	if err := a.ForgetPushSubscription(t.Context(), "gone", "sealed-gone"); err != nil {
		t.Fatal(err)
	}
	if ended, err := a.EndEdgeSession(t.Context(), signedOut, EdgeSignedOut, "octocat"); err != nil || !ended {
		t.Fatalf("EndEdgeSession = %t, %v", ended, err)
	}
	devices, err := a.PushDevices(t.Context(), 7)
	if err != nil || len(devices) != 0 {
		t.Errorf("owner 7 still holds %+v (%v)", devices, err)
	}
	if devices, err := a.PushDevices(t.Context(), 8); err != nil || len(devices) != 1 {
		t.Errorf("owner 8 holds %+v (%v), want theirs kept", devices, err)
	}
}

// THE DEPLOYMENT KEEPS ONE VAPID KEY, THE FIRST WRITER'S.
func TestTheFirstVAPIDKeyKeptIsEveryones(t *testing.T) {
	a, _ := pushLedger(t)

	if _, err := a.PushVAPIDKey(t.Context()); !errors.Is(err, ErrNoPushKey) {
		t.Fatalf("a ledger with no key answered %v", err)
	}
	first, err := a.RecordPushVAPIDKey(t.Context(), PushKey{DataKeyID: "dk1", SealedPrivate: "s1", Public: "p1"})
	if err != nil || first.Public != "p1" {
		t.Fatalf("the first key = %+v, %v", first, err)
	}
	second, err := a.RecordPushVAPIDKey(t.Context(), PushKey{DataKeyID: "dk2", SealedPrivate: "s2", Public: "p2"})
	if err != nil || second.Public != "p1" || second.SealedPrivate != "s1" {
		t.Errorf("a second writer = %+v, %v; want the first's", second, err)
	}
	if _, err := a.RecordPushVAPIDKey(t.Context(), PushKey{Public: "p"}); err == nil {
		t.Error("a key with nothing sealed was kept")
	}
}

// EVERY WRITE THAT ENDS SESSIONS DROPS THEIR DEVICES, a person's every session or the deployment's: none is
// left listed or counted against a person until a sweep.
func TestEveryEndOfSessionsDropsTheirDevices(t *testing.T) {
	for name, end := range map[string]func(*Allocator) error{
		"a person's": func(a *Allocator) error {
			_, err := a.EndEdgeSessionsOf(t.Context(), "github", "octocat", EdgeSignedOut, "test")

			return err
		},
		"every one": func(a *Allocator) error {
			_, _, err := a.RevokeAllEdgeSessions(t.Context(), "test")

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := pushLedger(t)
			if _, _, err := recordPushSub(t, a, pushSub("a", 7, "live", "a")); err != nil {
				t.Fatal(err)
			}
			if _, _, err := recordPushSub(t, a, pushSub("b", 8, "live8", "b")); err != nil {
				t.Fatal(err)
			}
			// ANOTHER PERSON'S SESSION, which only the deployment-wide end ends.
			if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), `INSERT INTO edge_sessions (session_id, token_hash, csrf_hash,
					kind, issuer, subject, subject_id, created_at, expires_at) VALUES ('hubot', 'token-hubot', 'c',
					'github', 'github', 'hubot', '9', $1, $2)`, ts(time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)),
					ts(time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)))

				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := recordPushSub(t, a, pushSub("c", 9, "hubot", "c")); err != nil {
				t.Fatal(err)
			}
			if err := end(a); err != nil {
				t.Fatal(err)
			}
			for _, owner := range []int64{7, 8} {
				if devices, err := a.PushDevices(t.Context(), owner); err != nil || len(devices) != 0 {
					t.Errorf("owner %d still holds %+v (%v)", owner, devices, err)
				}
			}
			kept := 1
			if name == "every one" {
				kept = 0
			}
			if devices, err := a.PushDevices(t.Context(), 9); err != nil || len(devices) != kept {
				t.Errorf("another person holds %+v (%v), want %d", devices, err, kept)
			}
		})
	}
}

// A DEVICE IS REMOVED ONLY FROM A SESSION THAT STILL STANDS FOR ITS OWNER, read in the write: a request held up
// while its session was revoked removes nothing.
func TestARemovalFromASessionNoLongerStandingRemovesNothing(t *testing.T) {
	a, _ := pushLedger(t)
	if _, _, err := recordPushSub(t, a, pushSub("mine", 7, "live", "a")); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"ended", "expired", "live8"} {
		if removed, err := a.DeletePushSubscription(t.Context(), 7, session, "mine"); !errors.Is(err, ErrPushSessionEnded) ||
			removed {
			t.Errorf("a removal from %s = %t, %v", session, removed, err)
		}
	}
	if devices, err := a.PushDevices(t.Context(), 7); err != nil || len(devices) != 1 {
		t.Errorf("the device was removed: %+v (%v)", devices, err)
	}
}
