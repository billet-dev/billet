package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/state"
)

// socketPlane is the scripted wire as the operator socket's plane: its workspace commands the wire's,
// and a job's log or terminal read from none.
type socketPlane struct{ *scriptedWire }

func (socketPlane) ReadJobLog(context.Context, string, nodeapi.LogReadSpec) (nodeapi.LogReadResult, error) {
	return nodeapi.LogReadResult{}, errors.New("no log here")
}

func (socketPlane) OpenGuestStream(context.Context, string, string) (io.ReadWriteCloser, error) {
	return nil, errors.New("no terminal here")
}

// secondNode is the other node homesSocket's wire answers for.
const secondNode = "ws-node-2"

// socketRun is the run homesSocket's removal is claimed for.
const socketRun = "0123456789abcdef0123456789abcdef"

// homesSocket is an operator server relaying emptyings to nodes the scripted wire answers for: ctlNode
// and secondNode, each at the emptying's wire attaching EFS homes, and each whose current process's
// probe reached the file system as reached says; and owner 9/10's removal through targetA, claimed for
// socketRun for a step's window.
func homesSocket(t *testing.T, reached ...string) (*operatorServer, *scriptedWire, *tokenClock, alloc.HomeRemoval,
	*state.DB,
) {
	t.Helper()

	clock := &tokenClock{t: time.Now().UTC()}
	_, a, wire, db, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)})

	presents(t, a, wire, "inc-1")

	if _, err := a.RegisterNode(t.Context(), alloc.NodeRegistration{
		Name: secondNode, Provider: config.ProviderFirecracker, VCPU: 16, Memory: 64 * config.GiB,
		WireMin: nodeapi.MinVersion, WireMax: alloc.WorkspaceWireVersion, WireVersion: alloc.WorkspaceWireVersion,
		RunsWorkspaces: true, BuildsGoldens: true, GoldenStore: ctlStore, SuspendsWorkspaces: true,
		Incarnation: "inc-1",
	}); err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}

	wire.mu.Lock()
	wire.others = []string{secondNode}
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty, secondNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	for _, node := range reached {
		if err := a.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: node, Incarnation: "inc-1",
			FileSystem: "fs-0123456789abcdef0", Targets: []alloc.EFSHomeProbeTarget{{
				Target: netip.MustParseAddr("10.2.1.10"), Outcome: nodeapi.ProbeReached}}}); err != nil {
			t.Fatalf("RecordEFSHomeProbe: %v", err)
		}
	}

	r, err := a.BeginHomeRemoval(t.Context(), 9, 10, config.HomesEFS, removalPlace, targetA, "operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(t.Context(), r.ID, targetA, socketRun, clock.now().Add(removalStepFence)); err != nil {
		t.Fatal(err)
	}

	discard := slog.New(slog.DiscardHandler)

	return &operatorServer{jobs: unanswering{}, plane: socketPlane{wire}, log: discard,
		book: newAttachSessions(unanswering{}, discard), clock: clock.now,
		homes: &operatorHomes{ledger: a, fileSystem: "fs-0123456789abcdef0", place: removalPlace}}, wire, clock, r, db
}

// emptyingAsk is removal r's emptying through targetA for socketRun, ending a window from now.
func emptyingAsk(t *testing.T, r alloc.HomeRemoval, now time.Time, after string) HomeEmptyAsk {
	t.Helper()

	home, _, err := (&runHomes{held: map[string]bool{targetA: true}}).RemovalHome(t.Context(),
		agentauth.Owner{Org: 9, User: 10}, r.ID, targetA)
	if err != nil || home.EFS == nil {
		t.Fatalf("a home to empty: %v", err)
	}

	return HomeEmptyAsk{Removal: r.ID, Run: socketRun, FileSystem: "fs-0123456789abcdef0", Home: *home.EFS,
		NotAfter: now.Add(homeEmptyWindow), After: after}
}

// emptyingsSent is every emptying wire was asked, by node.
func emptyingsSent(wire *scriptedWire) []string {
	wire.mu.Lock()
	defer wire.mu.Unlock()

	var sent []string

	for i := range wire.asked {
		if wire.asked[i].Kind == nodeapi.CommandHomeEmpty {
			sent = append(sent, wire.to[i])
		}
	}

	return sent
}

// postEmptying is body posted to server's emptying route: its status and, for 200, its reply.
func postEmptying(t *testing.T, server *operatorServer, body []byte) (int, HomeEmptyReply) {
	t.Helper()

	rec := httptest.NewRecorder()
	server.emptyHome(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, operatorHomeEmptyPath,
		bytes.NewReader(body)))

	var reply HomeEmptyReply

	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
	}

	return rec.Code, reply
}

func postAsk(t *testing.T, server *operatorServer, ask HomeEmptyAsk) (int, HomeEmptyReply) {
	t.Helper()

	body, err := json.Marshal(ask)
	if err != nil {
		t.Fatal(err)
	}

	return postEmptying(t, server, body)
}

// THE OPERATOR SOCKET RELAYS AN EMPTYING ONLY FOR ITS OWN PEERS (#1465): the route is held to the same
// rule every route of the socket is, by what the kernel says of the peer, so a connection the rule
// refuses is closed with no node asked anything; one it admits reaches a node, which empties the home
// it was handed, by the instant it was handed, and the reply names that node and its answer.
func TestTheOperatorSocketRelaysAnEmptyingOnlyForItsOwnPeers(t *testing.T) {
	t.Parallel()

	server, wire, clock, r, _ := homesSocket(t, ctlNode)
	cfg := socketConfig(t)

	ln, err := listenOperator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("listenOperator: %v", err)
	}

	ln.log = slog.New(slog.DiscardHandler)

	var allow atomic.Bool

	ln.allowed = func(int) bool { return allow.Load() }

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		serveOperatorOn(ctx, cfg, ln, server)
	}()
	defer func() {
		cancel()
		<-done
	}()

	ask := emptyingAsk(t, r, clock.now(), "")

	if reply, err := EmptyHomeThrough(t.Context(), cfg, ask); !errors.Is(err, ErrNoController) {
		t.Fatalf("a peer the socket refuses: %+v, %v; want nothing answered", reply, err)
	}

	if sent := emptyingsSent(wire); len(sent) != 0 {
		t.Fatalf("a peer the socket refuses had %v asked to empty a home", sent)
	}

	allow.Store(true)

	reply, err := EmptyHomeThrough(t.Context(), cfg, ask)
	if err != nil || reply.Node != ctlNode || reply.Answer == nil || reply.Answer.Outcome != nodeapi.HomeEmptyDone {
		t.Fatalf("a peer the socket admits: %+v, %v; want %s's emptied answer", reply, err, ctlNode)
	}

	wire.mu.Lock()
	asked := wire.emptyAsked
	wire.mu.Unlock()

	if len(asked) != 1 || asked[0].EFS == nil || asked[0].EFS.AccessPoint != targetA ||
		!asked[0].NotAfter.Equal(ask.NotAfter) {
		t.Errorf("the node was asked %+v; want the home through %s, by %s", asked, targetA, ask.NotAfter)
	}

	// A REFUSAL IS NOTHING ASKED, said so.
	other := ask
	other.Run = strings.Repeat("f", 32)

	if _, err := EmptyHomeThrough(t.Context(), cfg, other); !errors.Is(err, ErrNothingAsked) ||
		len(emptyingsSent(wire)) != 1 {
		t.Errorf("an ask of another run: %v; want nothing asked", err)
	}
}

// AN EMPTYING IS RELAYED ONLY FOR THE RUN THAT HOLDS ITS REMOVAL, THROUGH ITS OWN ACCESS POINT, INSIDE ITS
// WINDOW (#1465): an ask of another run, of a removal not recorded or not open, through another access
// point, on another file system, ending outside the emptying's window or the run's, or followed by
// anything, is refused with no node asked.
func TestAnEmptyingIsRelayedOnlyForTheRunThatHoldsItsRemoval(t *testing.T) {
	t.Parallel()

	server, wire, clock, r, _ := homesSocket(t, ctlNode)
	now := clock.now()

	refused := map[string]func(a *HomeEmptyAsk){
		"of another run":            func(a *HomeEmptyAsk) { a.Run = strings.Repeat("f", 32) },
		"of no run":                 func(a *HomeEmptyAsk) { a.Run = "" },
		"of a removal not recorded": func(a *HomeEmptyAsk) { a.Removal = strings.Repeat("e", 32) },
		"through another access point": func(a *HomeEmptyAsk) {
			a.Home.AccessPoint = targetB
			a.Home.AccessPointARN = strings.Replace(a.Home.AccessPointARN, targetA, targetB, 1)
		},
		"of a home in another region": func(a *HomeEmptyAsk) {
			a.Home.Region = "us-east-1"
			a.Home.AccessPointARN = strings.Replace(a.Home.AccessPointARN, "us-west-2", "us-east-1", 1)
		},
		"naming another file system": func(a *HomeEmptyAsk) { a.FileSystem = "fs-0123456789abcdef9" },
		"of a home on another":       func(a *HomeEmptyAsk) { a.Home.FileSystem = "fs-0123456789abcdef9" },
		"ended":                      func(a *HomeEmptyAsk) { a.NotAfter = now.Add(-time.Second) },
		"past an emptying's window":  func(a *HomeEmptyAsk) { a.NotAfter = now.Add(homeEmptyWindow + time.Minute) },
		"past an emptying's window but inside its run's": func(a *HomeEmptyAsk) {
			a.NotAfter = now.Add(homeEmptyWindow + homeEmptySkew + time.Second)
		},
		"of a home that does not read": func(a *HomeEmptyAsk) { a.Home.UID = 0 },
	}

	for name, change := range refused {
		ask := emptyingAsk(t, r, now, "")
		change(&ask)

		if code, _ := postAsk(t, server, ask); code == http.StatusOK || len(emptyingsSent(wire)) != 0 {
			t.Errorf("an ask %s: %d, sent %v; want it refused, nothing sent", name, code, emptyingsSent(wire))
		}
	}

	// ANYTHING AFTER THE ONE ASK.
	body, err := json.Marshal(emptyingAsk(t, r, now, ""))
	if err != nil {
		t.Fatal(err)
	}

	if code, _ := postEmptying(t, server, append(body, []byte(`{}`)...)); code != http.StatusBadRequest ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("an ask with something after it: %d; want 400, nothing sent", code)
	}

	// THE EMPTYING INSIDE THE RUN'S WINDOW, BUT NOT ITS ANSWER.
	clock.advance(removalStepFence - homeEmptyWindow - homeEmptyAnswer + 5*time.Second)

	if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusConflict ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("an ask whose answer would outlast its run's window: %d; want 409, nothing sent", code)
	}

	// THE RUN'S WINDOW PASSED, though the emptying's is ahead.
	clock.advance(removalStepFence - homeEmptyWindow/2)

	if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusConflict ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("an ask ending past its run's window: %d; want 409, nothing sent", code)
	}
}

// AN EMPTYING GOES ONLY TO A NODE WHOSE CURRENT PROCESS LATELY REACHED THE FILE SYSTEM, AFTER THE ONE LAST
// ASKED (#1465): none that did, a process other than the one whose probe the ledger lists, or a control
// plane whose homes are not EFS, each refused with no node asked; a node the plane delivered nothing to
// is said as taking nothing; one not answering is said with the node, never as an answer; and each ask
// goes to the node after the last one asked, round them all.
func TestAnEmptyingGoesOnlyToANodeThatReachedTheFileSystemAfterTheLastAsked(t *testing.T) {
	t.Parallel()

	// NONE REACHED: one answered, its every target unreachable.
	server, wire, clock, r, _ := homesSocket(t)

	ledger, ok := server.homes.ledger.(*alloc.Allocator)
	if !ok {
		t.Fatalf("the socket's ledger is a %T", server.homes.ledger)
	}

	if err := ledger.RecordEFSHomeProbe(t.Context(), alloc.EFSHomeProbe{Node: ctlNode, Incarnation: "inc-1",
		FileSystem: "fs-0123456789abcdef0", Targets: []alloc.EFSHomeProbeTarget{{
			Target: netip.MustParseAddr("10.2.1.10"), Outcome: nodeapi.ProbeUnreachable}}}); err != nil {
		t.Fatal(err)
	}

	if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusServiceUnavailable ||
		len(emptyingsSent(wire)) != 0 {
		t.Fatalf("with no node that reached the file system: %d, sent %v; want 503, nothing", code,
			emptyingsSent(wire))
	}

	// ANOTHER PROCESS THAN THE ONE THAT ANSWERED.
	server, wire, clock, r, _ = homesSocket(t, ctlNode)

	wire.mu.Lock()
	wire.incarnation = "inc-2"
	wire.mu.Unlock()

	if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusServiceUnavailable ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("a node whose process is not the one that answered: %d, sent %v; want 503, nothing", code,
			emptyingsSent(wire))
	}

	server, wire, clock, r, _ = homesSocket(t, ctlNode, secondNode)

	notEFS := *server
	notEFS.homes = nil

	if code, _ := postAsk(t, &notEFS, emptyingAsk(t, r, clock.now(), "")); code != http.StatusServiceUnavailable ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("a control plane whose homes are not EFS: %d; want 503, nothing sent", code)
	}

	// ROUND THEM ALL, after the one last asked.
	for _, after := range []string{"", ctlNode, secondNode} {
		if code, reply := postAsk(t, server, emptyingAsk(t, r, clock.now(), after)); code != http.StatusOK ||
			reply.Answer == nil {
			t.Fatalf("an emptying after %q: %d %+v", after, code, reply)
		}
	}

	if sent := emptyingsSent(wire); strings.Join(sent, " ") != ctlNode+" "+secondNode+" "+ctlNode {
		t.Errorf("asked %v; want %s, %s, then %s again", sent, ctlNode, secondNode, ctlNode)
	}

	// A NODE NOT ANSWERING IS SAID WITH ITS NAME, NEVER AS AN ANSWER.
	wire.mu.Lock()
	wire.emptyFailsOn = map[string]bool{ctlNode: true}
	wire.mu.Unlock()

	if code, reply := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusOK ||
		reply.Node != ctlNode || reply.Answer != nil || reply.Unanswered == "" || reply.NotTaken {
		t.Errorf("a node not answering: %d %+v; want it named, unanswered", code, reply)
	}

	// A NODE THE PLANE DELIVERED NOTHING TO TOOK NOTHING.
	wire.mu.Lock()
	wire.emptyFailsOn = nil
	wire.wires[ctlNode] = nodeapi.VersionHomeEmpty - 1
	wire.wireReads = []int{nodeapi.VersionHomeEmpty}
	wire.mu.Unlock()

	if code, reply := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusOK ||
		reply.Node != ctlNode || !reply.NotTaken || reply.Answer != nil || reply.Unanswered != "" {
		t.Errorf("a node delivered nothing: %d %+v; want it named, having taken nothing", code, reply)
	}
}

// A REPLY IS READ ONLY AS EXACTLY ONE THING OF THE NODE IT NAMES (#1465): none said, two said, an answer
// that fails its check, or no node, is could-not-tell.
func TestAnEmptyingsReplySaysExactlyOneThing(t *testing.T) {
	t.Parallel()

	done := &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyDone}

	for name, reply := range map[string]HomeEmptyReply{
		"nothing":            {Node: "n"},
		"an answer and none": {Node: "n", Answer: done, Unanswered: "x"},
		"taken and not":      {Node: "n", Answer: done, NotTaken: true},
		"no node":            {Answer: done},
		"an undefined one":   {Node: "n", Answer: &nodeapi.HomeEmptiedAnswer{Outcome: "removed"}},
	} {
		if err := reply.check(); err == nil {
			t.Errorf("a reply saying %s was read", name)
		}
	}

	for name, reply := range map[string]HomeEmptyReply{
		"an answer":  {Node: "n", Answer: done},
		"none taken": {Node: "n", NotTaken: true},
		"unanswered": {Node: "n", Unanswered: "x"},
	} {
		if err := reply.check(); err != nil {
			t.Errorf("a reply saying %s: %v", name, err)
		}
	}
}

// contradictoryPlane answers every emptying both that nothing was delivered and that the home was read
// back empty, by a process that took it.
type contradictoryPlane struct{ socketPlane }

func (contradictoryPlane) WorkspaceCommand(context.Context, string, nodeapi.CommandKind, nodeapi.WorkspaceCommand,
	nodeplane.WorkspaceDispatch,
) (nodeapi.CommandResult, string, error) {
	return nodeapi.CommandResult{OK: true, Workspace: &nodeapi.WorkspaceResult{NotAttempted: true,
		HomeEmptied: &nodeapi.HomeEmptiedAnswer{Outcome: nodeapi.HomeEmptyDone}}}, "inc-1", nil
}

// A RESULT THAT CONTRADICTS ITSELF IS NEVER NOTHING TAKEN (#1465): one saying both that nothing was
// delivered and that the home was emptied is could-not-tell, so the run waits out its window before it
// asks another node.
func TestAContradictoryResultIsNeverNothingTaken(t *testing.T) {
	t.Parallel()

	server, wire, clock, r, _ := homesSocket(t, ctlNode)
	server.plane = contradictoryPlane{socketPlane{wire}}

	if code, reply := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusOK ||
		reply.NotTaken || reply.Unanswered == "" || reply.Answer != nil {
		t.Errorf("a contradictory result: %d %+v; want it unanswered, no answer, never nothing taken", code, reply)
	}
}

// A REPLY THE CLIENT CANNOT READ AS EXACTLY ONE THING IS NEVER AN ANSWER (#1465): through the socket, a
// reply saying two things, an emptied answer of a negative count, one with something after it, and one
// of a status no refusal has, are each could-not-tell, never an answer and never nothing asked.
func TestAReplyTheClientCannotReadIsNeverAnAnswer(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"two things":       {http.StatusOK, `{"node":"n","answer":{"outcome":"emptied","removed":1},"not_taken":true}`},
		"a negative count": {http.StatusOK, `{"node":"n","answer":{"outcome":"emptied","removed":-1}}`},
		"something after":  {http.StatusOK, `{"node":"n","not_taken":true}{}`},
		"another status":   {http.StatusInternalServerError, `{"node":"n","not_taken":true}`},
	} {
		cfg := socketConfig(t)

		ln, err := listenOperator(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}

		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(answer.status)
			if _, err := io.WriteString(w, answer.body); err != nil {
				t.Errorf("write the reply: %v", err)
			}
		}), ReadHeaderTimeout: 10 * time.Second}

		served := make(chan error, 1)

		go func() { served <- srv.Serve(ln) }()

		reply, err := EmptyHomeThrough(t.Context(), cfg, HomeEmptyAsk{Removal: "r", Run: "x"})

		if closeErr := srv.Close(); closeErr != nil {
			t.Errorf("close the server: %v", closeErr)
		}

		if serveErr := <-served; !errors.Is(serveErr, http.ErrServerClosed) {
			t.Errorf("serve: %v", serveErr)
		}

		if err == nil || errors.Is(err, ErrNothingAsked) || errors.Is(err, ErrNoController) || reply.Answer != nil {
			t.Errorf("a reply of %s: %+v, %v; want could-not-tell", name, reply, err)
		}
	}
}

// AN EMPTYING OF A REMOVAL WHOSE RECORD THIS LEDGER NEVER WROTE IS NEVER RELAYED (#1465): a window that is
// not one of its own timestamps, though it sorts ahead of now, or a phase none of the three, is refused
// with no node asked.
func TestAnEmptyingOfADamagedRemovalIsNeverRelayed(t *testing.T) {
	t.Parallel()

	for name, set := range map[string]string{
		"a window in another zone":  `UPDATE home_removals SET attempted_until = '2999-01-01T00:00:00.000000000+01:00' WHERE id = $1`,
		"a phase none of the three": `UPDATE home_removals SET phase = 'wiped' WHERE id = $1`,
	} {
		server, wire, clock, r, db := homesSocket(t, ctlNode)

		if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), set, r.ID)

			return err
		}); err != nil {
			t.Fatal(err)
		}

		if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusConflict ||
			len(emptyingsSent(wire)) != 0 {
			t.Errorf("an emptying of a removal with %s: %d, sent %v; want 409, nothing sent", name, code,
				emptyingsSent(wire))
		}
	}
}

// A RUN EMPTIES A HOME THROUGH THE REAL SOCKET (#1465): the command's run, its asks built as it builds
// them, sent by EmptyHomeThrough to a control plane serving the operator socket over the same ledger and
// clock, is admitted by the relay, reaches the node with the credential the homes minted, and ends in
// the access point deleted and the removal done.
func TestARunEmptiesAHomeThroughTheRealSocket(t *testing.T) {
	t.Parallel()

	clock := &tokenClock{t: time.Now().UTC()}
	_, a, wire, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
		Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}}}}, nil,
		[]alloc.Option{alloc.WithClock(clock.now)})

	// ITS NODE THE ONE THE WIRE ANSWERS FOR, at the emptying's wire, its current process's probe reached.
	probedAt(t, a, ctlNode, nodeapi.VersionHomeEmpty)

	wire.mu.Lock()
	wire.incarnation = "inc-" + ctlNode
	wire.wires = map[string]int{ctlNode: nodeapi.VersionHomeEmpty}
	wire.homes = []string{config.HomesEFS}
	wire.mu.Unlock()

	cfg := socketConfig(t)
	discard := slog.New(slog.DiscardHandler)
	server := &operatorServer{jobs: unanswering{}, plane: socketPlane{wire}, log: discard,
		book: newAttachSessions(unanswering{}, discard), clock: clock.now,
		homes: &operatorHomes{ledger: a, fileSystem: "fs-0123456789abcdef0", place: removalPlace}}

	ln, err := listenOperator(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}

	ln.log = discard

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		serveOperatorOn(ctx, cfg, ln, server)
	}()
	defer func() {
		cancel()
		<-done
	}()

	homes := &runHomes{a: a, now: clock.now, target: targetA, held: map[string]bool{targetA: true}}
	run := efsRemoval{ledger: a, homes: homes, now: clock.now,
		empty: func(ctx context.Context, ask HomeEmptyAsk) (HomeEmptyReply, error) {
			return EmptyHomeThrough(ctx, cfg, ask)
		},
		sleep: func(ctx context.Context, d time.Duration) error {
			if d > 0 {
				clock.advance(d)
			}

			return ctx.Err()
		}}

	got, err := run.remove(t.Context(), 9, 10, "operator ana")
	if err != nil || got.Open || got.Abandoned {
		t.Fatalf("remove through the socket: %+v, %v; want it done", got, err)
	}

	wire.mu.Lock()
	asked := wire.emptyAsked
	wire.mu.Unlock()

	if len(asked) != 1 || asked[0].EFS == nil || asked[0].EFS.AccessPoint != targetA ||
		asked[0].EFS.SecretAccessKey.Reveal() != "removal-secret-padding" ||
		asked[0].EFS.SessionToken.Reveal() != "removal-token-padding" || !asked[0].EFS.ExpiresAt.After(asked[0].NotAfter) {
		t.Errorf("the node was asked %+v; want the home through %s with the credential the homes minted", asked,
			targetA)
	}

	if len(homes.deleted) != 1 || homes.deleted[0] != targetA || len(homes.outside) != 0 {
		t.Errorf("deleted %v, sent outside a window %v; want %s deleted once, every send inside its window",
			homes.deleted, homes.outside, targetA)
	}
}

// AN EMPTYING OF A REMOVAL ADMITTED ELSEWHERE IS NEVER RELAYED (#1465): one bound to the same access point,
// held by the ask's run, named on this control plane's file system, but recorded at another place, is
// refused with no node asked.
func TestAnEmptyingOfARemovalAdmittedElsewhereIsNeverRelayed(t *testing.T) {
	t.Parallel()

	server, wire, clock, _, _ := homesSocket(t, ctlNode)
	a, ok := server.homes.ledger.(*alloc.Allocator)
	if !ok {
		t.Fatalf("the socket's ledger is a %T", server.homes.ledger)
	}

	r, err := a.BeginHomeRemoval(t.Context(), 9, 11, config.HomesEFS, "efs us-east-1 fs-0123456789abcdef0", targetA,
		"operator ana")
	if err != nil {
		t.Fatal(err)
	}

	if err := a.ClaimHomeRemovalRun(t.Context(), r.ID, targetA, socketRun, clock.now().Add(removalStepFence)); err != nil {
		t.Fatal(err)
	}

	if code, _ := postAsk(t, server, emptyingAsk(t, r, clock.now(), "")); code != http.StatusConflict ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("an emptying of a removal admitted elsewhere: %d, sent %v; want 409, nothing sent", code,
			emptyingsSent(wire))
	}
}
