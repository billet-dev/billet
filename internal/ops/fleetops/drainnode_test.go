package fleetops

import (
	"bytes"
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

// endSession settles what aSessionOn recorded, with detail.
func endSession(t *testing.T, db *state.DB, id, detail string) {
	t.Helper()

	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE browser_sessions SET state = 'released', detail = $1,
			ended_at = '2026-12-24T09:00:00Z' WHERE id = $2`, detail, id); err != nil {
			return err
		}

		_, err := tx.ExecContext(t.Context(), `UPDATE workspace_computes SET phase = 'gone' WHERE id = 'c-' || $1`, id)

		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A HOST'S --wait WAITS FOR THE SAVES ALREADY ASKED FOR, AND RELEASES NOTHING IN USE (#2557): it says
// which it waits for, ends at 3 once they settled with the session in use named, and names each that
// was not saved and no other.
func TestADrainOfOneHostWaitsForItsSaves(t *testing.T) {
	db, cfgPath := drainFixture(t)
	a := cordonFixtureAllocator(t, db, loadFixtureConfig(t, cfgPath))

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "browser-host", Provider: config.ProviderDocker, VCPU: 8, Memory: 16 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
	aSessionOn(t, db, "saved", now)
	aSessionOn(t, db, "lost", now)
	aSessionOn(t, db, "in-use", "")

	out, done := waitingDrain(t, cfgPath, "browser-host")
	untilSaid(t, out, done, "is saving browser session saved to context ctx-saved")
	untilSaid(t, out, done, "is saving browser session lost to context ctx-lost")

	endSession(t, db, "saved", "")

	select {
	case err := <-done:
		t.Fatalf("the wait ended (%v) with a save still under way", err)
	case <-time.After(drainPollInterval + time.Second):
	}

	endSession(t, db, "lost", browser.SaveLostDetail+"the store refused it")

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
	for want, is := range map[string]bool{
		"browser session lost was NOT saved to context ctx-lost": true,
		"the store refused it":                             true,
		"browser-host still runs browser_session c-in-use": true,
		"is saving browser session in-use":                 false,
		"browser session saved was NOT saved":              false,
		"browser session saved has not ended":              false,
	} {
		if strings.Contains(said, want) != is {
			t.Errorf("the drain said %q; want it to say %q: %t", said, want, is)
		}
	}

	if s, err := a.BrowserSession(t.Context(), "in-use"); err != nil || s.Request != browser.RequestNone {
		t.Errorf("the session in use reads a request %q, %v; want none", s.Request, err)
	}
}

// A SAVE PAST ITS BOUND IS NOT WAITED FOR (#2557): the wait ends at 3 and names it as one whose save
// may not be kept, never as saved.
func TestADrainOfOneHostStopsWaitingForASavePastItsBound(t *testing.T) {
	db, cfgPath := drainFixture(t)
	a := cordonFixtureAllocator(t, db, loadFixtureConfig(t, cfgPath))

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: "browser-host", Provider: config.ProviderDocker, VCPU: 8, Memory: 16 * config.GiB,
		WireMin: 12, WireMax: alloc.BarrierWireVersion, WireVersion: alloc.BarrierWireVersion,
	}); err != nil {
		t.Fatal(err)
	}

	aSessionOn(t, db, "stuck", time.Now().Add(-2*time.Hour).UTC().Format("2006-01-02T15:04:05.000000000Z"))

	out, done := waitingDrain(t, cfgPath, "browser-host")

	select {
	case err := <-done:
		if coded, ok := errors.AsType[*cli.ExitError](err); !ok || coded.Code != exitHostHoldsWork {
			t.Fatalf("a host whose save is past its bound answered %v, want exit %d", err, exitHostHoldsWork)
		}
	case <-time.After(time.Minute):
		t.Fatal("the wait did not end with its one save past its bound")
	}

	if !strings.Contains(out.String(), "browser session stuck has not ended, so its save to context ctx-stuck may not be kept") {
		t.Errorf("the drain said %q, want the save named as not kept", out.String())
	}
}
