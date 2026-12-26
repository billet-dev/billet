package fleetops

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

func captureEnv() (cli.Env, *bytes.Buffer) {
	var out bytes.Buffer

	return cli.Env{Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}, &out
}

func cordonFixtureAllocator(t *testing.T, db *state.DB, cfg *config.Config) *alloc.Allocator {
	t.Helper()

	a, err := app.NewAllocator(cfg, db)
	if err != nil {
		t.Fatalf("allocator: %v", err)
	}

	return a
}

// A HOST'S DRAIN CORDONS IT WITHOUT SEALING THE DEPLOYMENT, SAYS WHAT IT STILL HOLDS, AND
// WITH --wait IS NOT DRAINED WHILE A LEASE IS THERE (#1673); resume --node clears the cordon.
func TestADrainOfOneHostCordonsItAndSealsNothing(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	outstandingLease(t, db, cfg)

	env, out := captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil {
		t.Fatalf("drain --node: %v", err)
	}
	if adm := admissionNow(t, db); adm.Mode != state.AdmissionOpen {
		t.Fatalf("a host's drain sealed the deployment: %+v", adm)
	}
	if !strings.Contains(out.String(), "Cordoned drain-host") || !strings.Contains(out.String(), "still holds 1 lease(s)") {
		t.Fatalf("the drain said %q", out.String())
	}

	a := cordonFixtureAllocator(t, db, cfg)
	held, err := a.NodeDrainState(t.Context(), "drain-host")
	if err != nil || !held.Cordoned {
		t.Fatalf("the host reads %+v, %v; want cordoned", held, err)
	}

	env, _ = captureEnv()
	err = Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host", "--wait", "--timeout", "1ms"})
	if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 {
		t.Fatalf("a wait that timed out with a lease there answered %v, want exit 2", err)
	}

	env, out = captureEnv()
	if err := Resume(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil {
		t.Fatalf("resume --node: %v", err)
	}
	if !strings.Contains(out.String(), "Resumed drain-host") {
		t.Fatalf("the resume said %q", out.String())
	}
	if held, err := a.NodeDrainState(t.Context(), "drain-host"); err != nil || held.Cordoned {
		t.Fatalf("a resumed host reads %+v, %v", held, err)
	}

	env, out = captureEnv()
	if err := Resume(t.Context(), env, []string{"--config", cfgPath, "--node", "drain-host"}); err != nil ||
		!strings.Contains(out.String(), "was not cordoned") {
		t.Fatalf("resuming a host not cordoned answered %v, said %q", err, out.String())
	}
}

// AN IDLE HOST'S DRAIN WITH --wait IS NOT DRAINED ON THE LEDGER'S WORD (#1673): holding nothing
// and having proved nothing, it times out at 2 saying it could not tell; once the host's own
// answers span the grace, it is drained. A host never registered is refused; the deployment's
// own flags are refused with --node rather than ignored, each saying why.
func TestADrainOfOneHostIsDrainedOnlyOnItsProofAndRefusesTheDeploymentsFlags(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "idle-host", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	env, out := captureEnv()
	err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "idle-host", "--wait", "--timeout", "1ms"})
	if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 ||
		!strings.Contains(coded.Msg, "could not tell whether it is drained") ||
		!strings.Contains(coded.Msg, "has not yet said it runs nothing") {
		t.Fatalf("an idle host that proved nothing answered %v, want exit 2 saying it could not tell", err)
	}
	if strings.Contains(out.String(), "Drained:") {
		t.Fatalf("an idle host that proved nothing was called drained: %q", out.String())
	}

	// ITS OWN PROOF: two empty answers spanning the grace, under its cordon and fence.
	held, err := a.NodeDrainState(t.Context(), "idle-host")
	if err != nil || !held.Cordoned {
		t.Fatalf("the host reads %+v, %v; want cordoned", held, err)
	}
	fence, found, err := a.NodeFenceOf(t.Context(), "idle-host")
	if err != nil || !found {
		t.Fatalf("NodeFenceOf: %v, %v", found, err)
	}
	asked := time.Now()
	for _, at := range []time.Time{asked, asked.Add(alloc.CordonProofSpan + time.Second)} {
		if err := a.RecordCordonClearance(t.Context(), alloc.CordonClearanceObservation{
			Node: "idle-host", CordonedAt: held.CordonedAt, Fence: fence, Empty: true, AskedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}

	env, out = captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "idle-host", "--wait", "--timeout", "30s"}); err != nil {
		t.Fatalf("a host that proved it runs nothing answered %v", err)
	}
	if !strings.Contains(out.String(), "Drained: idle-host holds no lease and no workspace compute, and has said") {
		t.Fatalf("the drain said %q", out.String())
	}

	env, _ = captureEnv()
	if err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "nobody"}); !errors.Is(err, alloc.ErrNodeNotCordonable) {
		t.Fatalf("a host never registered answered %v", err)
	}

	for _, refused := range []struct {
		flags []string
		says  string
	}{
		{[]string{"--reason", "x"}, "--reason is the deployment seal's"},
		{[]string{"--wait", "--without-compute-proof"}, "--without-compute-proof is the deployment drain's"},
		{[]string{"--cut-holds"}, "--cut-holds is the deployment drain's"},
		{[]string{"--timeout", "1m"}, "--timeout only applies to --wait"},
	} {
		env, _ = captureEnv()
		args := append([]string{"--config", cfgPath, "--node", "idle-host"}, refused.flags...)
		if err := Drain(t.Context(), env, args); err == nil || !strings.Contains(err.Error(), refused.says) {
			t.Errorf("drain --node %v answered %v, want %q", refused.flags, err, refused.says)
		}
	}
}

// WHY A HOST IS NOT DRAINED IS SAID, AND EVERY ANSWER BUT A LEASE IS COULD-NOT-TELL.
func TestNotDrainedSaysWhy(t *testing.T) {
	for _, c := range []struct {
		held alloc.NodeDrain
		says string
	}{
		{alloc.NodeDrain{Live: true, Leases: 2}, "still holds 2 lease(s)"},
		{alloc.NodeDrain{Live: false}, "it is not in contact"},
		{alloc.NodeDrain{Live: true, WireVersion: alloc.BarrierWireVersion - 1}, "below the"},
		{alloc.NodeDrain{Live: true, WireVersion: alloc.BarrierWireVersion}, "has not yet said it runs nothing"},
	} {
		got := notDrainedWhy("h", c.held)
		if !strings.Contains(got, c.says) {
			t.Errorf("%+v says %q, want %q", c.held, got, c.says)
		}
		if c.held.Leases == 0 && !strings.Contains(got, "could not tell") {
			t.Errorf("%+v says %q, which is not could-not-tell", c.held, got)
		}
	}
}

// proveIdle records two empty answers from node spanning the grace, under its cordon and fence.
func proveIdle(t *testing.T, a *alloc.Allocator, node string) {
	t.Helper()

	held, err := a.NodeDrainState(t.Context(), node)
	if err != nil || !held.Cordoned {
		t.Fatalf("the host reads %+v, %v; want cordoned", held, err)
	}
	fence, found, err := a.NodeFenceOf(t.Context(), node)
	if err != nil || !found {
		t.Fatalf("NodeFenceOf: %v, %v", found, err)
	}
	asked := time.Now()
	for _, at := range []time.Time{asked, asked.Add(alloc.CordonProofSpan + time.Second)} {
		if err := a.RecordCordonClearance(t.Context(), alloc.CordonClearanceObservation{
			Node: node, CordonedAt: held.CordonedAt, Fence: fence, Empty: true, AskedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// syncBuffer is a bytes.Buffer a command writes from one goroutine while a test reads it
// from another.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// waitingDrain starts `drain --node node --wait` with a two-minute bound, writing to a buffer
// the test reads as it runs.
func waitingDrain(t *testing.T, cfgPath, node string) (*syncBuffer, <-chan error) {
	t.Helper()

	out := &syncBuffer{}
	env := cli.Env{Stdout: out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	done := make(chan error, 1)

	go func() {
		done <- Drain(t.Context(), env, []string{"--config", cfgPath, "--node", node, "--wait", "--timeout", "2m"})
	}()

	return out, done
}

// untilSaid waits until out says want, failing if done answers first or a minute passes.
func untilSaid(t *testing.T, out *syncBuffer, done <-chan error, want string) {
	t.Helper()

	deadline := time.Now().Add(time.Minute)

	for !strings.Contains(out.String(), want) {
		select {
		case err := <-done:
			t.Fatalf("the wait ended (%v) before it said %q; it said %q", err, want, out.String())
		default:
		}

		if time.Now().After(deadline) {
			t.Fatalf("the wait never said %q; it said %q", want, out.String())
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A HOST'S --wait WAITS OUT ITS LEASE AND THEN ITS PROOF, AND EXITS 0 ONLY AFTER BOTH (#1673):
// while the lease is open it does not end; once it closes the wait says it waits on the host's
// own word and is still waiting, and only the host's proof ends it at 0. A repeat drain names
// the first cordon.
func TestADrainOfOneHostWaitsOutItsLeaseAndThenItsProof(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	lease := outstandingLease(t, db, cfg)
	a := cordonFixtureAllocator(t, db, cfg)

	if err := a.CordonNode(t.Context(), "drain-host", "someone-else@there"); err != nil {
		t.Fatal(err)
	}

	out, done := waitingDrain(t, cfgPath, "drain-host")
	untilSaid(t, out, done, "drain-host was already cordoned by someone-else@there")

	if strings.Contains(out.String(), "No lease is left") {
		t.Fatalf("the wait says no lease is left while one is open: %q", out.String())
	}

	if err := a.Release(t.Context(), lease.ID, lease.Epoch, alloc.PhaseFailed); err != nil {
		t.Fatalf("Release: %v", err)
	}

	// ITS LEASE GONE, IT WAITS ON THE HOST, and has not ended on the ledger's word.
	untilSaid(t, out, done, "No lease is left on drain-host")

	select {
	case err := <-done:
		t.Fatalf("the wait ended (%v) on the ledger's word, before the host proved anything", err)
	default:
	}

	proveIdle(t, a, "drain-host")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a host whose lease closed and that proved it runs nothing answered %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the wait did not end once the host was proved drained")
	}

	said := out.String()
	for _, want := range []string{
		"drain-host was already cordoned by someone-else@there",
		"Drained: drain-host holds no lease and no workspace compute",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("the drain said %q, want %q", said, want)
		}
	}
}

// A CORDON CLEARED UNDER A WAIT ENDS IT AT 2, SAYING SO (#1673): nothing will prove a host
// drained that is no longer cordoned, so waiting on would never end.
func TestADrainOfOneHostWhoseCordonIsClearedUnderItExits2(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "idle-host", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	out, done := waitingDrain(t, cfgPath, "idle-host")
	untilSaid(t, out, done, "No lease is left on idle-host")

	if cleared, err := a.UncordonNode(t.Context(), "idle-host"); err != nil || !cleared {
		t.Fatalf("UncordonNode: %v, %v", cleared, err)
	}

	select {
	case err := <-done:
		if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 ||
			!strings.Contains(coded.Msg, "cordon was cleared while this waited") {
			t.Fatalf("a wait whose cordon was cleared answered %v, want exit 2 saying so", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("a wait whose cordon was cleared did not end")
	}
}

// A HOST HOLDING ONLY A WORKSPACE COMPUTE EXITS 3 AND NAMES IT (#1673): only an explicit
// request ends one, so waiting would never end, and no answer of the host's is a proof while
// the ledger holds one there.
func TestADrainOfOneHostHoldingAComputeExits3AndNamesIt(t *testing.T) {
	db, cfgPath := drainFixture(t)
	cfg := loadFixtureConfig(t, cfgPath)
	a := cordonFixtureAllocator(t, db, cfg)
	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "ws-host", Provider: config.ProviderDocker, VCPU: 4, Memory: 8 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_computes
			(id, kind, workspace_id, node, provider, vcpu, memory, phase, created_at)
			VALUES ('c1', 'workspace', 'ws1', 'ws-host', 'docker', 1, 1073741824, 'running', '2026-12-09T08:00:00Z')`)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	env, out := captureEnv()
	err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "ws-host", "--wait", "--timeout", "30s"})
	if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != exitHostHoldsWork {
		t.Fatalf("a host holding a workspace compute answered %v, want exit %d", err, exitHostHoldsWork)
	}
	if !strings.Contains(out.String(), "ws-host still runs workspace c1 (ws1, running)") {
		t.Fatalf("the drain said %q, want the compute named", out.String())
	}
}

// aSessionOn records a persisting browser session running on browser-host, its release asked at requested, or
// not at all when that is empty.
func aSessionOn(t *testing.T, db *state.DB, id, requested string) {
	t.Helper()

	request := ""
	if requested != "" {
		request = "release"
	}

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO workspace_computes
			(id, kind, workspace_id, node, provider, vcpu, memory, phase, created_at)
			VALUES ('c-' || $1, 'browser_session', $1, 'browser-host', 'docker', 1, 1073741824, 'running', '2026-12-24T08:00:00Z')`,
			id); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `INSERT INTO browser_sessions
			(id, application_id, context_id, persist, golden_id, state, compute_id, asked, idle_timeout_s, deadline,
			 start_by, last_activity_at, request, requested_at, created_at, started_at)
			VALUES ($1, 'app', 'ctx-' || $1, 1, 'g', 'running', 'c-' || $1, '{}', 600, '2036-12-24T08:00:00Z',
			 '2036-12-24T08:00:00Z', '2026-12-24T08:00:00Z', $2, $3, '2026-12-24T08:00:00Z', '2026-12-24T08:00:00Z')`,
			id, request, requested)

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// settleSave records what became of the save aSessionOn's session was to make: kept, or lost for a
// reason, which ends its persisting in the same write, as the controller does. Its VMM runs on.
func settleSave(t *testing.T, db *state.DB, id, lost string) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if lost != "" {
			_, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET persist = 0, detail = $1 WHERE id = $2`,
				browser.SaveLostDetail+lost, id)

			return err
		}

		_, err := tx.ExecContext(t.Context(), `INSERT INTO browser_context_versions
			(id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id, save_by,
			 created_at)
			VALUES ('v-' || $1, 'ctx-' || $1, $1, 'ready', 'g', '1', '{}', 'o', 's', 'k', '2026-12-24T09:00:00Z',
			 '2026-12-24T09:00:00Z')`, id)

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// stopSession records the session's VMM proved gone, and it released.
func stopSession(t *testing.T, db *state.DB, id string) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET state = 'released',
			ended_at = '2026-12-24T09:00:00Z' WHERE id = $1`, id); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_computes SET phase = 'gone' WHERE id = 'c-' || $1`, id)

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// browserHost registers browser-host on a throwaway ledger.
func browserHost(t *testing.T) (*state.DB, string, *alloc.Allocator) {
	t.Helper()

	db, cfgPath := drainFixture(t)
	a := cordonFixtureAllocator(t, db, loadFixtureConfig(t, cfgPath))

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "browser-host", Provider: config.ProviderDocker, VCPU: 8, Memory: 16 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	return db, cfgPath, a
}

func ledgerTime(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000000000Z") }

// A HOST'S --wait WAITS FOR THE SAVES ALREADY ASKED FOR, AND RELEASES NOTHING IN USE (#2557): it says
// which it waits for and what became of each as it settles, waits on for a VMM whose save was lost and
// whose stop is not proved, and ends at 3 naming the session in use.
func TestADrainOfOneHostWaitsForItsSaves(t *testing.T) {
	db, cfgPath, a := browserHost(t)

	now := ledgerTime(time.Now())
	aSessionOn(t, db, "kept", now)
	aSessionOn(t, db, "lost", now)
	aSessionOn(t, db, "in-use", "")

	out, done := waitingDrain(t, cfgPath, "browser-host")
	untilSaid(t, out, done, "is saving browser session kept to context ctx-kept")
	untilSaid(t, out, done, "is saving browser session lost to context ctx-lost")

	settleSave(t, db, "kept", "")
	untilSaid(t, out, done, "browser session kept was saved to context ctx-kept")
	stopSession(t, db, "kept")

	settleSave(t, db, "lost", "the store refused it")
	untilSaid(t, out, done, "browser session lost was NOT saved to context ctx-lost")

	select {
	case err := <-done:
		t.Fatalf("the wait ended (%v) with a session it waited for not stopped yet", err)
	case <-time.After(drainPollInterval + time.Second):
	}

	stopSession(t, db, "lost")

	select {
	case err := <-done:
		if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != exitHostHoldsWork {
			t.Fatalf("a host whose saves settled, one session still in use, answered %v, want exit %d", err,
				exitHostHoldsWork)
		}
	case <-time.After(time.Minute):
		t.Fatal("the wait did not end once its saves settled")
	}

	said := out.String()
	for want, times := range map[string]int{
		"browser session kept was saved to context":        1,
		"browser session lost was NOT saved to context":    1,
		"the store refused it":                             1,
		"browser-host still runs browser_session c-in-use": 1,
		"browser session in-use":                           0,
		"is saving browser session kept":                   1,
		"yet, and may not be":                              0,
		"could not tell":                                   0,
	} {
		if n := strings.Count(said, want); n != times {
			t.Errorf("the drain said %q %d times, want %d: %q", want, n, times, said)
		}
	}

	if s, err := a.BrowserSession(t.Context(), "in-use"); err != nil || s.Request != browser.RequestNone {
		t.Errorf("the session in use reads a request %q, %v; want none", s.Request, err)
	}
}

// A SAVE IS WAITED FOR AS LONG AS IT MAY TAKE AND NO LONGER (#2557): its timeout from its release or its
// host's return, its own recorded bound where that is later, and up to an hour while its host is away.
// A wait still on it ends at 2 with --timeout, one past it at 3, and each says the save is not kept.
func TestADrainOfOneHostWaitsForASaveAsLongAsItMayTake(t *testing.T) {
	const (
		waits = 2
		gone  = exitHostHoldsWork
	)

	for name, tc := range map[string]struct {
		released, registered, recorded time.Duration
		away                           bool
		want                           int
	}{
		"within its timeout":                   {released: 8 * time.Minute, registered: time.Hour, want: waits},
		"past its timeout":                     {released: 20 * time.Minute, registered: time.Hour, want: gone},
		"its host back since":                  {released: 20 * time.Minute, registered: 5 * time.Minute, want: waits},
		"its host away":                        {released: 20 * time.Minute, registered: time.Hour, away: true, want: waits},
		"its host away past the hour":          {released: 2 * time.Hour, registered: 3 * time.Hour, away: true, want: gone},
		"the running server's bound is longer": {released: 20 * time.Minute, registered: time.Hour, recorded: time.Minute, want: waits},
	} {
		t.Run(name, func(t *testing.T) {
			db, cfgPath, _ := browserHost(t)
			now := time.Now()

			aSessionOn(t, db, "s1", ledgerTime(now.Add(-tc.released)))

			if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
				live := 1
				if tc.away {
					live = 0
				}

				if _, err := tx.ExecContext(t.Context(), `UPDATE nodes SET live = $1, last_seen_at = $2`, live,
					ledgerTime(now.Add(-tc.registered))); err != nil || tc.recorded == 0 {
					return err
				}

				_, err := tx.ExecContext(t.Context(), `INSERT INTO browser_context_versions
					(id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id,
					 save_by, created_at)
					VALUES ('v1', 'ctx-s1', 's1', 'saving', 'g', '1', '{}', 'o', 's', 'k', $1, '2026-12-24T08:00:00Z')`,
					ledgerTime(now.Add(tc.recorded)))

				return err
			}); err != nil {
				t.Fatal(err)
			}

			env, out := captureEnv()
			err := Drain(t.Context(), env, []string{"--config", cfgPath, "--node", "browser-host", "--wait", "--timeout", "2s"})

			if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != tc.want {
				t.Errorf("the drain answered %v, want exit %d", err, tc.want)
			}

			if said := strings.Contains(out.String(), "is saving browser session s1"); said != (tc.want == waits) {
				t.Errorf("the drain said it waits for the save: %t; it said %q", said, out.String())
			}

			if !strings.Contains(out.String(), "browser session s1 is not saved to context ctx-s1 yet, and may not be") {
				t.Errorf("the drain said %q, want the save named as not kept", out.String())
			}
		})
	}
}

// steppedWait is a drain's wait over a session s1 on a throwaway ledger, on a clock the test moves.
func steppedWait(t *testing.T) (*saveWait, *state.DB, *syncBuffer, *time.Time) {
	t.Helper()

	db, cfgPath, a := browserHost(t)
	now := time.Now()
	aSessionOn(t, db, "s1", ledgerTime(now))

	out := &syncBuffer{}
	w := newSaveWait(a, out, "browser-host", loadFixtureConfig(t, cfgPath))
	w.now = func() time.Time { return now }

	return w, db, out, &now
}

// A SESSION WITH NOTHING TO SAVE IS GIVEN A MINUTE TO STOP, FROM WHEN IT WAS FIRST MET SO (#2557), and no
// minute more at each look: its wait ends.
func TestADrainWaitsAMinuteForASessionWithNothingToSave(t *testing.T) {
	w, _, out, now := steppedWait(t)
	r := []alloc.NodeRelease{{Session: "s1", RequestedAt: *now, Node: browser.NodeContact{Live: true}}}

	for _, step := range []struct {
		after time.Duration
		want  bool
	}{{0, true}, {30 * time.Second, true}, {29 * time.Second, true}, {time.Second, false}} {
		*now = now.Add(step.after)
		if got := w.waits(t.Context(), r); got != step.want {
			t.Fatalf("%s later the drain waits: %t, want %t", step.after, got, step.want)
		}
	}

	if n := strings.Count(out.String(), "session s1 was already asked to release; waiting for its VM to stop"); n != 1 {
		t.Errorf("the drain said %q, want the stop it waits for said once", out.String())
	}

	if strings.Contains(out.String(), "context") {
		t.Errorf("the drain said %q of a session with nothing to save", out.String())
	}
}

// A SAVE IS SAID AGAIN WHEN ITS BOUND MOVES, AND NEVER ONCE IT SETTLED (#2557).
func TestADrainSaysASaveAgainOnlyWhileItIsUnderWay(t *testing.T) {
	w, db, out, now := steppedWait(t)
	r := []alloc.NodeRelease{{Session: "s1", Context: "ctx-s1", RequestedAt: *now, Saves: true,
		Node: browser.NodeContact{Live: true}}}

	look := func(saying, saved int) {
		t.Helper()

		if !w.waits(t.Context(), r) {
			t.Fatalf("the drain does not wait; it said %q", out.String())
		}

		if n := strings.Count(out.String(), "is saving browser session s1"); n != saying {
			t.Fatalf("the drain said a save is under way %d times, want %d: %q", n, saying, out.String())
		}

		if n := strings.Count(out.String(), "session s1 was saved"); n != saved {
			t.Fatalf("the drain said it saved %d times, want %d: %q", n, saved, out.String())
		}
	}

	look(1, 0)
	look(1, 0)

	*now = now.Add(5 * time.Minute)
	r[0].Node.Since = *now
	look(2, 0)

	settleSave(t, db, "s1", "")

	*now = now.Add(time.Minute)
	r[0].Node.Since = *now
	look(2, 1)
	look(2, 1)
}

// A SAVE THERE WAS NONE TO MAKE, AND ONE RECORDED AS FAILED ALONE, ARE EACH SAID (#2557), with their reason.
func TestADrainSaysWhySaveWasNotMade(t *testing.T) {
	for name, tc := range map[string]struct{ settle, arg, want string }{
		"a keep-alive that proved no sign-in": {
			settle: `UPDATE browser_sessions SET persist = 0, detail = $1`,
			arg:    alloc.KeepAliveNoSaveDetail,
			want:   "session s1 had nothing to save to context ctx-s1, which keeps the sign-in it had: " + alloc.KeepAliveNoSaveDetail,
		},
		"a version that failed": {
			settle: `INSERT INTO browser_context_versions
				(id, context_id, session_id, state, golden_id, chrome, identity, object_key, store, data_key_id, save_by,
				 created_at, reason)
				VALUES ('v1', 'ctx-s1', 's1', 'failed', 'g', '1', '{}', 'o', 's', 'k', '2026-12-24T09:00:00Z',
				 '2026-12-24T09:00:00Z', $1)`,
			arg:  "the store refused it",
			want: "session s1 was NOT saved to context ctx-s1, which keeps the sign-in it had: the store refused it",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, db, out, now := steppedWait(t)
			r := []alloc.NodeRelease{{Session: "s1", Context: "ctx-s1", RequestedAt: *now, Saves: true,
				Node: browser.NodeContact{Live: true}}}
			w.waits(t.Context(), r)

			if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
				_, err := tx.ExecContext(t.Context(), tc.settle, tc.arg)

				return err
			}); err != nil {
				t.Fatal(err)
			}

			r[0].Saves = false
			w.waits(t.Context(), r)
			w.tellRest(t.Context())

			if n := strings.Count(out.String(), tc.want); n != 1 || strings.Contains(out.String(), "yet, and may not be") {
				t.Errorf("the drain said %q, want once %q", out.String(), tc.want)
			}
		})
	}
}

// WHAT IS LEFT IS NEVER SAID TO WAIT FOR A REQUEST ALREADY MADE (#2557).
func TestADrainSaysWhatTheComputesLeftWaitFor(t *testing.T) {
	const (
		request = "which only an explicit request ends"
		stop    = "1 browser session(s) already asked to release are not proved stopped"
	)

	releasing := []alloc.NodeRelease{{Session: "s1"}}

	for name, tc := range map[string]struct {
		held          alloc.NodeDrain
		request, stop bool
	}{
		"in use":    {held: alloc.NodeDrain{Computes: make([]alloc.NodeCompute, 1)}, request: true},
		"releasing": {held: alloc.NodeDrain{Computes: make([]alloc.NodeCompute, 1), Releasing: releasing}, stop: true},
		"both": {held: alloc.NodeDrain{Computes: make([]alloc.NodeCompute, 2), Releasing: releasing}, request: true,
			stop: true},
	} {
		why := computesLeftWhy(tc.held)
		if strings.Contains(why, request) != tc.request || strings.Contains(why, stop) != tc.stop {
			t.Errorf("%s: the drain says %q", name, why)
		}
	}
}

// AN INTERRUPT STILL SAYS WHAT BECAME OF THE SAVES (#2557): one kept as kept, never as could-not-tell.
func TestAnInterruptedDrainOfOneHostSaysWhatBecameOfItsSaves(t *testing.T) {
	db, cfgPath, _ := browserHost(t)
	aSessionOn(t, db, "kept", ledgerTime(time.Now()))
	aSessionOn(t, db, "open", ledgerTime(time.Now()))

	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()

	out := &syncBuffer{}
	env := cli.Env{Stdout: out, Stderr: io.Discard, Stdin: strings.NewReader(""), Getenv: os.Getenv}
	done := make(chan error, 1)

	go func() { done <- Drain(ctx, env, []string{"--config", cfgPath, "--node", "browser-host", "--wait"}) }()

	untilSaid(t, out, done, "is saving browser session open")
	settleSave(t, db, "kept", "")
	interrupt()

	select {
	case err := <-done:
		if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != 2 {
			t.Errorf("an interrupted wait answered %v, want exit 2", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the interrupted wait did not end")
	}

	said := out.String()
	if !strings.Contains(said, "browser session kept was saved to context ctx-kept") ||
		!strings.Contains(said, "browser session open is not saved to context ctx-open yet") ||
		strings.Contains(said, "could not tell") {
		t.Errorf("the interrupted drain said %q, want one save kept and one not yet", said)
	}
}
