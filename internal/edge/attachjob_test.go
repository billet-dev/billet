package edge

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/relay"
	"github.com/junioryono/billet/internal/webauth"
	"github.com/junioryono/billet/internal/websocket"
)

// newJobAttachRig is the edge serving a job's terminal over a fake source, and no workspace's.
func newJobAttachRig(t *testing.T) *attachRig {
	t.Helper()

	r := newRig(t, nil)
	ar := &attachRig{rig: r, source: &fakeAttach{}}

	base, stop := context.WithCancel(t.Context())
	ar.stop = stop

	srv, err := New(base, Options{Origin: origin, Secure: true, Lifetime: 12 * time.Hour,
		Recheck: 5 * time.Minute, Served: webauth.NewScope([]string{"acme"}, nil), Store: r.store, GitHub: r.gh,
		API: r.api, Schema: []byte(`{}`), Now: r.clock.Now, Log: slog.New(slog.DiscardHandler),
		JobAttach: ar.source})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	r.srv, r.h = srv, srv.Handler()
	ar.owner = r.signIn()

	ar.server = httptest.NewServer(r.h)
	t.Cleanup(ar.server.Close)

	return ar
}

const aJobLease = "0123456789abcdef0123456789abcdef"

// dialPath attaches as the signed-in person at path.
func (ar *attachRig) dialPath(path string) (*websocket.Stream, *http.Response, error) {
	header := http.Header{}
	header.Set("Cookie", "__Host-billet-session="+ar.owner.session)

	ctx, cancel := context.WithTimeout(ar.t.Context(), 30*time.Second)
	ar.t.Cleanup(cancel)

	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(ar.server.URL, "http")+path, AttachProtocol, header,
		ar.server.Client())
}

// A JOB'S TERMINAL IS ITS OWN SOURCE'S, by the lease: the edge opens it at
// /api/v1/jobs/{lease}/attach, asks JobAttach with the lease, carries its frames, and tells the
// source the shell exited before it lets the terminal go; a workspace's route is not served by
// an edge that serves only jobs'.
func TestAJobsTerminalIsOpenedByItsOwnSource(t *testing.T) {
	t.Parallel()

	ar := newJobAttachRig(t)

	stream, _, err := ar.dialPath("/api/v1/jobs/" + aJobLease + "/attach") //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer func() { _ = stream.Close() }()

	ar.source.mu.Lock()
	ids := slices.Clone(ar.source.ids)
	ar.source.mu.Unlock()

	if len(ids) != 1 || ids[0] != aJobLease {
		t.Fatalf("the source was asked for %v; want the lease once", ids)
	}

	// THE GUEST'S DATA REACHES THE CLIENT, and its exit ends the stream.
	guest := ar.source.theGuest()
	go func() { _, _ = io.Copy(io.Discard, guest) }() //nolint:errcheck // the guest drains until its end closes

	if err := relay.WriteFrame(guest, relay.KindData, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := relay.WriteFrame(guest, relay.KindExit, []byte{0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}

	var kinds []byte

	for {
		f, err := relay.ReadFrame(stream)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("the stream ended with %v; want a clean end after the exit", err)
			}

			break
		}

		kinds = append(kinds, f.Kind)
	}

	if !slices.Equal(kinds, []byte{relay.KindData, relay.KindExit}) {
		t.Errorf("the client read frames %v; want the data and the exit", kinds)
	}

	// TOLD THE SHELL EXITED, THEN LET GO, once each.
	deadline := time.Now().Add(10 * time.Second)

	for {
		ar.source.mu.Lock()
		told := slices.Clone(ar.source.told)
		ar.source.mu.Unlock()

		if slices.Equal(told, []string{"exited", "end"}) {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("the source was told %v; want the exit and then the end", told)
		}

		time.Sleep(10 * time.Millisecond)
	}

	// NO WORKSPACE'S TERMINAL on an edge that serves none.
	if _, resp, err := ar.dialPath("/api/v1/workspaces/" + aWorkspace + "/attach"); err == nil || resp == nil ||
		resp.StatusCode == http.StatusSwitchingProtocols {
		t.Errorf("a workspace's attach on an edge serving only jobs' was not refused (%v)", err)
	} else {
		_ = resp.Body.Close()
	}
}

// A JOB'S TERMINAL WHOSE CLIENT LEAVES TELLS ITS SOURCE NO EXIT: a connection that merely went
// says nothing of whether anyone has finished looking.
func TestAJobsTerminalLeftByItsClientTellsNoExit(t *testing.T) {
	t.Parallel()

	ar := newJobAttachRig(t)

	stream, _, err := ar.dialPath("/api/v1/jobs/" + aJobLease + "/attach") //nolint:bodyclose // an upgrade's body is the connection, which the stream's Close ends
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	go func() { _, _ = io.Copy(io.Discard, ar.source.theGuest()) }() //nolint:errcheck // the guest drains until its end closes

	_ = stream.Close()

	deadline := time.Now().Add(10 * time.Second)

	for {
		ar.source.mu.Lock()
		told := slices.Clone(ar.source.told)
		ar.source.mu.Unlock()

		if len(told) > 0 {
			if !slices.Equal(told, []string{"end"}) {
				t.Errorf("the source was told %v; want only the end", told)
			}

			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the terminal was never let go")
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A JOB'S TERMINAL IS CLOSED IN A JOB'S WORDS when its VM no longer runs, and asked again at
// least every five minutes whatever the deployment's recheck, as the SSH gateway's are; a
// workspace's keeps its own words and the deployment's recheck.
func TestAJobsTerminalIsHeldToTheGatewaysRules(t *testing.T) {
	t.Parallel()

	ar := newJobAttachRig(t)
	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Subject: "octocat"},
		webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	for _, tc := range []struct {
		kind   attachKind
		reason string
	}{{jobTerminal, reasonJobGone}, {workspaceTerminal, reasonMoved}} {
		code, reason := ar.srv.attachClose(g, &Attachment{Life: context.Background()}, &attachEnd{moved: true}, tc.kind)
		if code != websocket.CloseMoved || reason != tc.reason {
			t.Errorf("%s: closed %d %q; want %d %q", tc.kind.param, code, reason, websocket.CloseMoved, tc.reason)
		}
	}

	for _, tc := range []struct {
		kind    attachKind
		recheck time.Duration
		want    time.Duration
	}{
		{jobTerminal, 12 * time.Hour, 5 * time.Minute},
		{jobTerminal, time.Minute, time.Minute},
		{workspaceTerminal, 12 * time.Hour, 12 * time.Hour},
	} {
		if got := tc.kind.recheckEvery(tc.recheck, false); got != tc.want {
			t.Errorf("%s with a recheck of %s: every %s; want %s", tc.kind.param, tc.recheck, got, tc.want)
		}
	}
}

// THE TICKER A TERMINAL IS ASKED AGAIN ON IS ITS KIND'S: relayAttach's recheck loop is the one
// place a terminal is asked again, and it runs on real sockets no bubble holds, so it is held
// here to calling its kind's recheckEvery and no other interval.
func TestATerminalsRechecksRunOnItsKindsInterval(t *testing.T) {
	t.Parallel()

	file, err := parser.ParseFile(token.NewFileSet(), "attach.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var kinds, plain int

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "relayAttach" {
			continue
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}

			switch f := call.Fun.(type) {
			case *ast.SelectorExpr:
				if recv, ok := f.X.(*ast.Ident); ok && recv.Name == "k" && f.Sel.Name == "recheckEvery" {
					kinds++
				}
			case *ast.Ident:
				if f.Name == "attachRecheckEvery" {
					plain++
				}
			}

			return true
		})
	}

	if kinds != 1 || plain != 0 {
		t.Errorf("relayAttach calls its kind's recheckEvery %d times and attachRecheckEvery %d; want once and never",
			kinds, plain)
	}
}
