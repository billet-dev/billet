package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/server"
	"github.com/billet-dev/billet/internal/sshattach"
	"github.com/billet-dev/billet/internal/webauth"
)

// A BROWSER'S TERMINAL IS THE TRIGGERING PERSON'S BY GITHUB'S ID: the attempt's actor by id,
// never anyone else, whose permission is then never read; and each no in the API's closed set,
// with anything else could-not-tell.
func TestABrowsersTerminalIsTheTriggeringPersonsByID(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	if err := c.authority().Triggered(t.Context(), c.lease, 9); err != nil {
		t.Fatalf("the triggering person, by id: %v", err)
	}
	if reads := c.records.readsSoFar(); !slices.Contains(reads, "permission mona") {
		t.Errorf("reads %v; want the triggering person's permission read", reads)
	}

	// ANYONE ELSE, AND NO ID AT ALL: refused, and no permission is read for them.
	for _, id := range []int64{10, 0, -9} {
		c := newGatewayCase(t, 2)

		err := c.authority().Triggered(t.Context(), c.lease, id)
		if !errors.Is(err, sshattach.ErrRefused) {
			t.Errorf("GitHub user %d: %v; want refused", id, err)
		}
		for _, read := range c.records.readsSoFar() {
			if strings.HasPrefix(read, "permission") {
				t.Errorf("GitHub user %d: read %q; want no permission read for anyone but the triggering person",
					id, read)
			}
		}
	}

	for name, tc := range map[string]struct {
		change func(c *gatewayCase)
		lease  string
		want   error
	}{
		"a tier without debug.ssh": {change: func(c *gatewayCase) { c.cfg.Tiers[0].Debug.SSH = false },
			want: api.ErrTerminalNotOffered},
		"a lease that has ended": {lease: "0123456789abcdef0123456789abcdef", want: api.ErrTerminalNotRunning},
		"read access":            {change: func(c *gatewayCase) { c.records.permission = "read" }, want: api.ErrTerminalRefused},
		"a fork's run": {change: func(c *gatewayCase) { c.records.attempt.HeadRepository = "outsider/api" },
			want: api.ErrTerminalRefused},
		"the attempt unread": {change: func(c *gatewayCase) { c.records.attemptErr = errors.New("502") }},
	} {
		c := newGatewayCase(t, 2)
		if tc.change != nil {
			tc.change(c)
		}

		lease := c.lease
		if tc.lease != "" {
			lease = tc.lease
		}

		err := jobTerminals{authority: c.authority()}.Triggered(t.Context(), lease, 9)

		closed := []error{api.ErrTerminalNotOffered, api.ErrTerminalNotRunning, api.ErrTerminalRefused}
		switch {
		case err == nil:
			t.Errorf("%s: allowed", name)
		case tc.want != nil && !errors.Is(err, tc.want):
			t.Errorf("%s: %v; want %v", name, err, tc.want)
		case tc.want == nil && slices.ContainsFunc(closed, func(no error) bool { return errors.Is(err, no) }):
			t.Errorf("%s: %v; want could-not-tell, none of the noes", name, err)
		}
	}
}

// fakeGuests opens a stream to a lease's guest, or fails with err, recording what it opened.
type fakeGuests struct {
	mu     sync.Mutex
	err    error
	opened []string
}

func (f *fakeGuests) OpenGuestStream(_ context.Context, node, lease string) (io.ReadWriteCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.err != nil {
		return nil, f.err
	}

	f.opened = append(f.opened, node+"/"+lease)
	near, far := net.Pipe()
	_ = far.Close()

	return near, nil
}

// jobAttachCase is a job's terminal source over one running lease on an SSH tier, whose
// decision is allowed unless refused says otherwise.
func jobAttachCase(t *testing.T, refused *api.Refusal) (*edgeJobAttach, *attachLedger, *fakeGuests) {
	t.Helper()

	ledger := &attachLedger{lease: &alloc.Lease{ID: "l", Tier: "t", Node: "n1", Phase: alloc.PhaseLaunching}}
	guests := &fakeGuests{}
	cfg := &config.Config{Tiers: []config.Tier{{Label: "t", Debug: &config.TierDebug{Attach: true, SSH: true}}}}

	return &edgeJobAttach{decide: func(context.Context, *webauth.Grant, string) *api.Refusal { return refused },
		cfg: cfg, jobs: ledger, plane: guests, book: newAttachSessions(ledger, slog.New(slog.DiscardHandler)),
		log: slog.New(slog.DiscardHandler), base: t.Context()}, ledger, guests
}

func personsGrant(t *testing.T) *webauth.Grant {
	t.Helper()

	g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
		Subject: "mona", SubjectID: "9", SessionID: "s"}, webauth.NewScope([]string{"acme"}, nil), time.Now().Add(time.Hour))
	t.Cleanup(g.End)

	return g
}

// A BROWSER'S TERMINAL COUNTS IN THE ONE BOOK: the API's no opens nothing; a VM holds at most
// four of every kind; a terminal whose guest is not reached is counted out again; and a hold
// ends only once the last terminal closed after a shell exited, never for a terminal that
// merely went, and once however often the edge lets it go.
func TestABrowsersTerminalCountsInTheOneBook(t *testing.T) {
	t.Parallel()

	g := personsGrant(t)

	// THE API'S NO, AND NO NODE WIRE: nothing opened, nothing counted.
	no := &api.Refusal{Status: http.StatusForbidden, Code: api.CodeForbidden, Message: "no"}
	e, _, guests := jobAttachCase(t, no)
	if _, refused := e.Open(t.Context(), g, "l"); refused != no || len(guests.opened) != 0 {
		t.Errorf("the API's no: %v, opened %v; want it, and nothing opened", refused, guests.opened)
	}

	e, _, _ = jobAttachCase(t, nil)
	e.plane = nil
	if _, refused := e.Open(t.Context(), g, "l"); refused != refuseJobAttachNoWire {
		t.Errorf("no node wire: %v; want not offered", refused)
	}

	// FOUR, AND NO FIFTH, of every kind: an operator's counted in the same book.
	e, ledger, guests := jobAttachCase(t, nil)
	e.book.Began("l")

	var held []func()

	for range 3 {
		att, refused := e.Open(t.Context(), g, "l")
		if refused != nil {
			t.Fatalf("a terminal within the bound: %v", refused)
		}
		held = append(held, att.End)
	}
	if _, refused := e.Open(t.Context(), g, "l"); refused != refuseJobAttachFull {
		t.Errorf("a fifth terminal in one VM: %v; want refused as full", refused)
	}
	if len(guests.opened) != 3 || guests.opened[0] != "n1/l" {
		t.Errorf("opened %v; want three, on the lease's node", guests.opened)
	}

	// A TERMINAL WHOSE GUEST IS NOT REACHED IS COUNTED OUT AGAIN.
	held[0]()
	guests.err = nodeplane.ErrStreamNotFound
	if _, refused := e.Open(t.Context(), g, "l"); refused != refuseJobAttachNotRunning {
		t.Errorf("a guest that is gone: %v; want not running", refused)
	}
	guests.err = nil

	again, refused := e.Open(t.Context(), g, "l")
	if refused != nil {
		t.Fatalf("a terminal after one that failed to open: %v; want the place it gave back", refused)
	}

	// NO HOLD ENDS while a terminal stays, nor for terminals that merely went, however often
	// the edge lets one go: the operator's, two of the browser's (one let go twice).
	e.book.Ended(t.Context(), "l", false)
	held[1]()
	held[1]()
	again.End()
	if len(ledger.ended) != 0 {
		t.Errorf("holds ended %v while a terminal stays, or for terminals that went; want none", ledger.ended)
	}
	e.book.mu.Lock()
	open := e.book.sessions["l"]
	e.book.mu.Unlock()
	if open != 1 {
		t.Errorf("%d terminals counted; want the one still open, each let go counted out once", open)
	}

	// THE LAST ONE CLOSING AFTER ITS SHELL EXITED ENDS IT, once.
	last, refused := e.Open(t.Context(), g, "l")
	if refused != nil {
		t.Fatal(refused)
	}
	held[2]()
	last.Exited()
	last.End()
	last.End()
	if !slices.Equal(ledger.ended, []string{"l by " + alloc.HoldEndedBySession}) {
		t.Errorf("holds ended %v; want the lease's, once, by its session", ledger.ended)
	}
	if !e.book.BeganWithin("l", 1) {
		t.Error("a terminal stayed counted after every one was let go")
	}
}

// A BROWSER'S TERMINAL READS ITS LEASE AGAIN AS IT OPENS: one that ended, or a tier that no
// longer offers one, opens nothing and counts nothing.
func TestABrowsersTerminalReadsItsLeaseAgainAsItOpens(t *testing.T) {
	t.Parallel()

	g := personsGrant(t)

	for name, tc := range map[string]struct {
		change func(l *attachLedger, e *edgeJobAttach)
		want   *api.Refusal
	}{
		"a lease that has ended": {func(l *attachLedger, _ *edgeJobAttach) { l.err = alloc.ErrLeaseNotFound },
			refuseJobAttachNotRunning},
		"a VM that is gone": {func(l *attachLedger, _ *edgeJobAttach) { l.lease.Phase = alloc.PhaseTeardown },
			refuseJobAttachNotRunning},
		"a tier without debug.ssh": {func(_ *attachLedger, e *edgeJobAttach) { e.cfg.Tiers[0].Debug.SSH = false },
			refuseJobAttachTierNone},
		"a ledger that cannot tell": {func(l *attachLedger, _ *edgeJobAttach) { l.err = errors.New("away") },
			refuseJobAttachUnreached},
	} {
		e, ledger, guests := jobAttachCase(t, nil)
		tc.change(ledger, e)

		if _, refused := e.Open(t.Context(), g, "l"); refused != tc.want || len(guests.opened) != 0 {
			t.Errorf("%s: %v, opened %v; want %v and nothing opened", name, refused, guests.opened, tc.want)
		}
		if !e.book.BeganWithin("l", 1) {
			t.Errorf("%s: a terminal stayed counted", name)
		}
	}
}

// THE SERVED API DECIDES A JOB'S TERMINAL BY THE GATEWAY'S AUTHORITY, over the ledger and
// GitHub's record of the run, as edgeOptions assembles it: the triggering person's session may
// open one, anyone else is refused, another repository's job is one that does not exist; and a
// deployment whose tiers offer none builds no authority.
func TestTheServedAPIDecidesAJobsTerminalByTheGatewaysAuthority(t *testing.T) {
	t.Parallel()

	c := newGatewayCase(t, 2)
	cfg := c.cfg
	cfg.Server = &config.ServerConfig{Edge: &config.EdgeConfig{Listen: "127.0.0.1:0",
		PublicURL: "http://127.0.0.1:7718"}}

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })

	authority := newJobTerminals(stop, cfg, c.a, []server.Target{{Config: config.GitHubTarget{Name: "main"},
		Provisioner: c.records}})
	if authority == nil {
		t.Fatal("a tier with debug.ssh built no authority")
	}

	_, served, _, err := edgeOptions(cfg, c.a, nil, Steering{}, func(string) string { return "" },
		slog.New(slog.DiscardHandler), jobTerminals{authority: authority})
	if err != nil {
		t.Fatalf("edgeOptions: %v", err)
	}

	// GITHUB'S IDS FOR EACH REPOSITORY, acme/api's those its job was proved by.
	ids := map[string]int64{"acme/api": 501, "acme/web": 502}
	session := func(id string, repos ...string) *webauth.Grant {
		scoped := make([]webauth.Repository, 0, len(repos))
		for _, r := range repos {
			scoped = append(scoped, webauth.Repository{Name: r, ID: ids[r], OwnerID: 10})
		}
		g := webauth.NewGrant(t.Context(), webauth.Principal{Kind: webauth.KindGitHub, Issuer: "github",
			Subject: "someone", SubjectID: id, SessionID: "s"}, webauth.NewScopeOf(nil, scoped),
			time.Now().Add(time.Hour))
		t.Cleanup(g.End)

		return g
	}

	if refused := served.JobTerminal(t.Context(), session("9", "acme/api"), c.lease); refused != nil {
		t.Errorf("the triggering person: %v; want a terminal", refused)
	}
	if refused := served.JobTerminal(t.Context(), session("10", "acme/api"), c.lease); refused == nil ||
		refused.Status != http.StatusForbidden {
		t.Errorf("another person who may see the job: %v; want 403", refused)
	}
	if refused := served.JobTerminal(t.Context(), session("9", "acme/web"), c.lease); refused == nil ||
		refused.Status != http.StatusNotFound {
		t.Errorf("the triggering person through a grant that does not see the repository: %v; want 404", refused)
	}

	cfg.Tiers[0].Debug.SSH = false
	if newJobTerminals(stop, cfg, c.a, nil) != nil {
		t.Error("a deployment whose tiers offer no terminal built an authority")
	}
}

// THE EDGE MOUNTS A JOB'S TERMINAL ON THE API'S DECISION, and the API is given the authority, where
// a unit test cannot reach the calls.
func TestTheEdgesJobTerminalIsWired(t *testing.T) {
	t.Parallel()

	body := bodyOfFunc(t, "edge.go", "func serveEdge(")
	for _, want := range []string{
		"authority := newJobTerminals(authorityStop, cfg, a, terminals.targets)",
		"decides = jobTerminals{authority: authority}",
		"edgeOptions(cfg, a, plane, steering, getenv, log, decides)",
		"jobAttach = &edgeJobAttach{decide: served.JobTerminal, cfg: cfg, jobs: a, book: terminals.book, log: log,",
		"opts.JobAttach = jobAttach",
		"jobAttach.base = life",
		"close(authorityStop)",
		"authority.wait()",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("serveEdge does not say %q", want)
		}
	}

	if body := bodyOfFunc(t, "edge.go", "func edgeOptions("); !strings.Contains(body,
		"apiOpts = append(apiOpts, api.WithJobTerminals(terminals))") {
		t.Error("edgeOptions does not give the API the terminals' decision")
	}

	if body := bodyOfFunc(t, "edge.go", "func (c *Controller) ServeEdge("); !strings.Contains(body,
		"edgeTerminals{targets: cp.targets, book: book}") || !strings.Contains(body, "book = wire.book") {
		t.Error("ServeEdge does not hand the edge the targets and the wire's book")
	}
}
