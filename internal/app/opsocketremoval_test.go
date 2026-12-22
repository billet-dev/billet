package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state/ledgertest"
)

// agrees is an active controller that confirms every removal, for a test of what else a run is held to.
type agrees struct{}

func (agrees) Ready(context.Context) error                    { return nil }
func (agrees) Holds(context.Context, alloc.HomeRemoval) error { return nil }

// claimedSocket serves an operator socket for f's ledger, claimed here, and answers the command's side of it.
func claimedSocket(t *testing.T, f *runFixture) (socketController, *operatorServer) {
	t.Helper()

	claim, err := f.db.ClaimController(t.Context(), "host-a (pid 1)", ctlDeployment)
	if err != nil {
		t.Fatal(err)
	}

	discard := slog.New(slog.DiscardHandler)
	server := &operatorServer{jobs: unanswering{}, log: discard, book: newAttachSessions(unanswering{}, discard),
		removals: &operatorRemovals{ledger: f.a, epoch: claim.Epoch, deployment: ctlDeployment}}

	return serveSocketOf(t, server, f), server
}

// serveSocketOf serves server on a socket of its own until the test ends, and answers the command's side of it.
func serveSocketOf(t *testing.T, server *operatorServer, f *runFixture) socketController {
	t.Helper()

	cfg := socketConfig(t)

	ln, err := listenOperator(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	ln.log = server.log

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan struct{})

	go func() {
		defer close(done)

		serveOperatorOn(ctx, cfg, ln, server)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return commandsController(cfg, f)
}

// commandsController is the command's side of cfg's socket, its own ledger f's.
func commandsController(cfg *config.Config, f *runFixture) socketController {
	return socketController{cfg: cfg, deployment: ctlDeployment, holder: func(ctx context.Context) string {
		name, _, err := f.a.ControllerClaim(ctx)
		if err != nil {
			return ""
		}

		return name
	}}
}

// A REMOVAL RUN AGAINST A COPY OF THE LEDGER REMOVES NOTHING (#2295): two ledgers of one deployment, one cluster,
// and the live controller serving the first. The second admits the removal, claims it and moves it to its delete,
// and the controller's own ledger records none of it; the same command against the controller's ledger removes it.
func TestARemovalAgainstACopiedLedgerRemovesNothing(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	live, copied := newRunFixture(t), newRunFixture(t)
	controller, _ := claimedSocket(t, live)
	cluster := &incarnationCluster{home: homeFirst}

	got, err := removeHomeOf(ctx, copied.a, controller, cluster, 9, 10, "operator ana", "", copied.clock.now,
		copied.sleepFor)
	if !errors.Is(err, alloc.ErrRemovalNotTheControllers) || !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "admitted in another ledger") ||
		len(cluster.removed) != 0 || got.Removed || got.Phase != alloc.HomeRemovalDeleting {
		t.Fatalf("a removal against a copy: %+v, %v, removed %v; want it refused at its delete, nothing removed", got,
			err, cluster.removed)
	}

	got, err = removeHomeOf(ctx, live.a, controller, cluster, 9, 10, "operator ana", "", live.clock.now, live.sleepFor)
	if err != nil || !got.Removed || !slices.Equal(cluster.removed, []string{homeFirst}) {
		t.Fatalf("a removal against the controller's ledger: %+v, %v, removed %v; want it done", got, err,
			cluster.removed)
	}
}

// WITHOUT THE ACTIVE CONTROLLER'S WORD NOTHING IS ADMITTED AND NOTHING ASKED OF THE CLUSTER (#2295): nothing
// answering, a control plane older than the question, one whose homes are not cephfs, one replaced by a successor,
// and one of another deployment are each could-not-tell, saying what to do and where the controller is.
func TestARemovalWithoutItsControllersWordAdmitsNothing(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		controller func(t *testing.T, f *runFixture) socketController
		says       string
	}{
		"nothing answering": {func(t *testing.T, f *runFixture) socketController {
			t.Helper()

			if _, err := f.db.ClaimController(t.Context(), "host-a (pid 1)", ctlDeployment); err != nil {
				t.Fatal(err)
			}

			return commandsController(socketConfig(t), f)
		}, "(the ledger names host-a (pid 1))"},
		"an older control plane": {func(t *testing.T, f *runFixture) socketController {
			t.Helper()

			cfg := socketConfig(t)

			ln, err := listenOperator(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}

			older := httptest.NewUnstartedServer(http.NewServeMux())
			older.Listener = ln
			older.Start()
			t.Cleanup(older.Close)

			return commandsController(cfg, f)
		}, "is older than this command"},
		"homes not cephfs": {func(t *testing.T, f *runFixture) socketController {
			t.Helper()

			controller, server := claimedSocket(t, f)
			server.removals = nil

			return controller
		}, "homes are not cephfs"},
		"a controller replaced": {func(t *testing.T, f *runFixture) socketController {
			t.Helper()

			controller, _ := claimedSocket(t, f)
			ledgertest.StageSuccessor(t, f.db, "host-b (pid 2)")

			return controller
		}, "(the ledger names host-b (pid 2))"},
		"another deployment's": {func(t *testing.T, f *runFixture) socketController {
			t.Helper()

			controller, server := claimedSocket(t, f)
			server.removals.deployment = strings.Repeat("e", 32)

			return controller
		}, "for another deployment"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			controller := c.controller(t, f)
			cluster := &incarnationCluster{home: homeFirst}

			_, err := removeHomeOf(t.Context(), f.a, controller, cluster, 9, 10, "operator ana", "", f.clock.now,
				f.sleepFor)
			if !errors.Is(err, ErrHomeRemovalUnavailable) || !strings.Contains(err.Error(), c.says) ||
				!strings.Contains(err.Error(), "start it here, or run this command on") {
				t.Errorf("answered %v; want it to say %q and what to do", err, c.says)
			}

			if _, open, err := f.a.OpenHomeRemoval(t.Context(), 9, 10); err != nil || open {
				t.Errorf("a removal is open (%t, %v); want none admitted", open, err)
			}

			if len(cluster.removed) != 0 || len(cluster.owners) != 0 {
				t.Errorf("the cluster was asked of %v and removed %v; want nothing", cluster.owners, cluster.removed)
			}
		})
	}
}

// losesClaimAfterReady is a controller replaced once it said it was ready.
type losesClaimAfterReady struct {
	socketController

	lose func()
}

func (c losesClaimAfterReady) Ready(ctx context.Context) error {
	err := c.socketController.Ready(ctx)
	c.lose()

	return err
}

// THE WORD IS ASKED AT THE DELETE, NOT ONLY AT THE START (#2295): a controller that stopped answering for its claim
// once the removal began confirms nothing, so nothing is removed and the removal stays open for its next run.
func TestAControllerLostWhileARemovalRunsRemovesNothing(t *testing.T) {
	t.Parallel()

	f := newRunFixture(t)
	controller, server := claimedSocket(t, f)
	cluster := &incarnationCluster{home: homeFirst}

	// ITS EPOCH, as a controller of an earlier claim asks.
	got, err := removeHomeOf(t.Context(), f.a, losesClaimAfterReady{controller, func() { server.removals.epoch-- }},
		cluster, 9, 10, "operator ana", "", f.clock.now, f.sleepFor)
	if !errors.Is(err, ErrHomeRemovalUnavailable) || len(cluster.removed) != 0 || !got.Open {
		t.Fatalf("a removal whose controller lost its claim: %+v, %v, removed %v; want it open, nothing removed", got,
			err, cluster.removed)
	}
}

// countingController counts the confirmations it is asked for, and answers the second with lost.
type countingController struct {
	agrees

	asked int
	lost  error
}

func (c *countingController) Holds(context.Context, alloc.HomeRemoval) error {
	c.asked++
	if c.asked == 2 {
		return c.lost
	}

	return nil
}

// EACH STEP THE CLUSTER CANNOT UNDO ASKS THE CONTROLLER AFRESH (#2295): one that confirmed before the mark and not
// before `rm`, the command's own ledger unchanged, removes nothing, and the removal stays open.
func TestTheControllerIsAskedAgainJustBeforeTheDelete(t *testing.T) {
	t.Parallel()

	for name, lost := range map[string]error{"lost": ErrHomeRemovalUnavailable, "confirming": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newRunFixture(t)
			controller := &countingController{lost: lost}
			homes := &twiceReadyRemover{heldRemover: &heldRemover{}, between: func() {}}

			got, err := removeHomeOf(t.Context(), f.a, controller, homes, 9, 10, "operator ana", "", f.clock.now,
				f.sleepFor)
			if controller.asked != 2 || !errors.Is(homes.second, lost) {
				t.Fatalf("the controller was asked %d times, the second ready %v; want 2, %v", controller.asked,
					homes.second, lost)
			}

			if lost != nil && (!errors.Is(err, lost) || homes.removed != 0 || !got.Open) {
				t.Errorf("answered %+v, %v, %d removed; want it open, nothing removed", got, err, homes.removed)
			}

			if lost == nil && (err != nil || homes.removed != 1 || !got.Removed) {
				t.Errorf("answered %+v, %v, %d removed; want it removed", got, err, homes.removed)
			}
		})
	}
}

// A CONTROLLER CONFIRMS ONLY THE REMOVAL ITS LEDGER HOLDS, AS IT HOLDS IT (#2295), at its own epoch and inside the
// run's window; and nothing but one whole question is read.
func TestAControllerConfirmsOnlyTheRemovalItsLedgerHolds(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	f := newRunFixture(t)
	controller, server := claimedSocket(t, f)
	epoch := server.removals.epoch

	r, err := f.a.BeginHomeRemoval(ctx, 9, 10, config.HomesCephFS, "cephfs fsid homes/billet", homeFirst, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	run := strings.Repeat("a", 32)
	until := f.clock.now().Add(removalStepFence)

	if err := f.a.ClaimHomeRemovalRun(ctx, r.ID, homeFirst, run, until); err != nil {
		t.Fatal(err)
	}

	read := func() alloc.HomeRemoval {
		t.Helper()

		got, found, err := f.a.HomeRemoval(ctx, r.ID)
		if err != nil || !found {
			t.Fatal(found, err)
		}

		return got
	}

	if err := controller.Holds(ctx, read()); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "not open at its delete") {
		t.Errorf("before its delete is claimed: %v; want it refused", err)
	}

	if err := f.a.ClaimCephFSHomeRemovalDeleting(ctx, r.ID, homeFirst, run, until); err != nil {
		t.Fatal(err)
	}

	held := read()
	if err := controller.Holds(ctx, held); err != nil {
		t.Fatalf("the removal as the ledger holds it: %v; want it confirmed", err)
	}

	noted := held
	noted.Detail = "other words"

	if err := controller.Holds(ctx, noted); err != nil {
		t.Errorf("under another detail: %v; want it confirmed", err)
	}

	for name, change := range map[string]func(*alloc.HomeRemoval){
		"another run":         func(r *alloc.HomeRemoval) { r.Run = strings.Repeat("b", 32) },
		"another removal":     func(r *alloc.HomeRemoval) { r.ID = strings.Repeat("c", 32) },
		"another owner":       func(r *alloc.HomeRemoval) { r.User = 11 },
		"another place":       func(r *alloc.HomeRemoval) { r.Place = "cephfs other homes/billet" },
		"another incarnation": func(r *alloc.HomeRemoval) { r.Target = homeSince },
		"another guard":       func(r *alloc.HomeRemoval) { r.Guard.Guarded = !r.Guard.Guarded },
		"another window":      func(r *alloc.HomeRemoval) { r.AttemptedUntil = r.RequestedAt },
		"an EFS home's":       func(r *alloc.HomeRemoval) { r.Backend = config.HomesEFS },
	} {
		asked := held
		change(&asked)

		// ANOTHER BACKEND'S IS NO QUESTION OF THIS ROUTE'S, so a plain refusal; the rest are another ledger's.
		want := alloc.ErrRemovalNotTheControllers
		if asked.Backend != config.HomesCephFS {
			want = alloc.ErrHomeRemovalRefused
		}

		if err := controller.Holds(ctx, asked); !errors.Is(err, want) {
			t.Errorf("%s: %v; want it refused", name, err)
		}
	}

	if err := f.a.ConfirmHomeRemovalRun(ctx, epoch+1, held); !errors.Is(err, alloc.ErrNotTheController) {
		t.Errorf("at another epoch: %v; want it no controller's word", err)
	}

	if err := errors.Join(f.a.HoldsControllerClaim(ctx, epoch), controller.Ready(ctx)); err != nil {
		t.Errorf("a controller at its own epoch: %v; want it to hold its claim", err)
	}

	if err := f.a.HoldsControllerClaim(ctx, epoch+1); !errors.Is(err, alloc.ErrNotTheController) {
		t.Errorf("a claim at another epoch: %v; want it not held", err)
	}

	for _, body := range []string{"", "{}{}", `{"ID":"x","other":1}`} {
		w := httptest.NewRecorder()
		server.confirmRemoval(w, httptest.NewRequestWithContext(ctx, http.MethodPost, operatorRemovalPath,
			strings.NewReader(body)))

		if w.Code != http.StatusBadRequest {
			said, _ := io.ReadAll(w.Body) //nolint:errcheck // a recorder's body
			t.Errorf("asked %q: %d %s; want 400", body, w.Code, said)
		}
	}

	f.clock.advance(removalStepFence + time.Second)

	if err := controller.Holds(ctx, held); !errors.Is(err, alloc.ErrHomeRemovalRefused) ||
		!strings.Contains(err.Error(), "window passed") {
		t.Errorf("past its window: %v; want it refused", err)
	}
}

// THE COMMAND ASKS THE SOCKET, AND ONLY A CONTROLLER OF CEPHFS HOMES SERVES IT, at its claim's epoch (#2295).
func TestTheRemovalsControllerIsWired(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ file, fn, says string }{
		{"homeremoval.go", "func RemoveHomeRemoval(", "removeHomeOf(ctx, a, controller, remover,"},
		{"homeremoval.go", "func RemoveHomeRemoval(", "controller := socketController{cfg: cfg, deployment: deployment,"},
		{"controlplane.go", "func (c *Controller) ServeWire(",
			"opServer.removals = &operatorRemovals{ledger: cp.allocator, epoch: c.claim.Epoch,"},
	} {
		if !strings.Contains(bodyOfFunc(t, c.file, c.fn), c.says) {
			t.Errorf("%s in %s does not say %q", c.fn, c.file, c.says)
		}
	}
}
