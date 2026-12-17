package app

import (
	"bytes"
	"context"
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

// homesSocket is an operator server relaying emptyings to nodes the scripted wire answers for: ctlNode
// and secondNode, each at the emptying's wire attaching EFS homes, and each whose probe reached the
// file system as reached says.
func homesSocket(t *testing.T, reached ...string) (*operatorServer, *scriptedWire, *tokenClock) {
	t.Helper()

	clock := &tokenClock{t: time.Now().UTC()}
	_, a, wire, _, _ := controllerWithAllocator(t, &config.WorkspacesConfig{GoldenImages: []string{"img@g1"},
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

	discard := slog.New(slog.DiscardHandler)

	return &operatorServer{jobs: unanswering{}, plane: socketPlane{wire}, log: discard,
		book: newAttachSessions(unanswering{}, discard), homes: a, clock: clock.now}, wire, clock
}

// secondNode is the other node homesSocket's wire answers for.
const secondNode = "ws-node-2"

// emptyingAsk is an emptying of owner 9/10's home through targetA, ending a minute from now.
func emptyingAsk(t *testing.T, now time.Time, after string) HomeEmptyAsk {
	t.Helper()

	home, _, err := (&runHomes{held: map[string]bool{targetA: true}}).RemovalHome(t.Context(),
		agentauth.Owner{Org: 9, User: 10}, "removal", targetA)
	if err != nil || home.EFS == nil {
		t.Fatalf("a home to empty: %v", err)
	}

	return HomeEmptyAsk{Removal: strings.Repeat("a", 32), FileSystem: "fs-0123456789abcdef0", Home: *home.EFS,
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

// THE OPERATOR SOCKET RELAYS AN EMPTYING ONLY FOR ITS OWN PEERS (#1465): the route is held to the same
// rule every route of the socket is, by what the kernel says of the peer, so a connection the rule
// refuses is closed with no node asked anything; one it admits reaches a node, which empties the home
// it was handed, by the instant it was handed, and the reply names that node and its answer.
func TestTheOperatorSocketRelaysAnEmptyingOnlyForItsOwnPeers(t *testing.T) {
	t.Parallel()

	server, wire, clock := homesSocket(t, ctlNode)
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

	ask := emptyingAsk(t, clock.now(), "")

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
}

// AN EMPTYING GOES ONLY TO A NODE THAT LATELY REACHED THE FILE SYSTEM, AFTER THE ONE LAST ASKED (#1465):
// none that did, a control plane whose homes are not EFS, or an emptying not ending within its ask,
// each refused with no node asked; a node not answering is said with the node, never as an answer;
// and each ask goes to the node after the last one asked, round them all.
func TestAnEmptyingGoesOnlyToANodeThatReachedTheFileSystemAfterTheLastAsked(t *testing.T) {
	t.Parallel()

	post := func(server *operatorServer, ask HomeEmptyAsk) (int, HomeEmptyReply) {
		body, err := json.Marshal(ask)
		if err != nil {
			t.Fatal(err)
		}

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

	// NONE REACHED.
	server, wire, clock := homesSocket(t)

	if code, _ := post(server, emptyingAsk(t, clock.now(), "")); code != http.StatusServiceUnavailable ||
		len(emptyingsSent(wire)) != 0 {
		t.Fatalf("with no node that reached the file system: %d, sent %v; want 503, nothing", code,
			emptyingsSent(wire))
	}

	server, wire, clock = homesSocket(t, ctlNode, secondNode)

	for name, ask := range map[string]HomeEmptyAsk{
		"ended":          emptyingAsk(t, clock.now().Add(-2*homeEmptyWindow), ""),
		"past its ask":   emptyingAsk(t, clock.now().Add(homeEmptyAsk), ""),
		"no file system": func() HomeEmptyAsk { a := emptyingAsk(t, clock.now(), ""); a.FileSystem = ""; return a }(),
		"another's":      func() HomeEmptyAsk { a := emptyingAsk(t, clock.now(), ""); a.FileSystem = "fs-9"; return a }(),
	} {
		if code, _ := post(server, ask); code == http.StatusOK || len(emptyingsSent(wire)) != 0 {
			t.Errorf("an emptying %s: %d, sent %v; want it refused, nothing sent", name, code, emptyingsSent(wire))
		}
	}

	notEFS := *server
	notEFS.homes = nil

	if code, _ := post(&notEFS, emptyingAsk(t, clock.now(), "")); code != http.StatusServiceUnavailable ||
		len(emptyingsSent(wire)) != 0 {
		t.Errorf("a control plane whose homes are not EFS: %d; want 503, nothing sent", code)
	}

	// ROUND THEM ALL, after the one last asked.
	for _, after := range []string{"", ctlNode, secondNode} {
		if code, reply := post(server, emptyingAsk(t, clock.now(), after)); code != http.StatusOK ||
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

	if code, reply := post(server, emptyingAsk(t, clock.now(), "")); code != http.StatusOK ||
		reply.Node != ctlNode || reply.Answer != nil || reply.Unanswered == "" {
		t.Errorf("a node not answering: %d %+v; want it named, unanswered", code, reply)
	}
}
