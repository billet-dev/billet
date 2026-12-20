package edge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/websocket"
	liveview "github.com/billet-dev/billet/sdk/live-view"
)

// viewerSID is a session id of a session's shape, which the page reads origins for.
const viewerSID = "0123456789abcdef0123456789abcdef"

// page serves GET path on vr's edge and answers the recorder.
func (vr *viewRig) page(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	rec := httptest.NewRecorder()
	vr.h.ServeHTTP(rec, req)

	return rec
}

// viewerPage is viewerSID's page, failing by name rather than hanging when it does not answer
// within ten seconds: a page that waited for its source would otherwise hold the test to the
// suite's timeout (#1348).
func (vr *viewRig) viewerPage(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()

	path := "/browser/sessions/" + viewerSID + "/live"

	answered := make(chan *httptest.ResponseRecorder, 1)

	go func() {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		rec := httptest.NewRecorder()
		vr.h.ServeHTTP(rec, req)
		answered <- rec
	}()

	select {
	case rec := <-answered:
		return rec
	case <-time.After(10 * time.Second):
		t.Fatalf("the page %s did not answer within its bound", path)

		return nil
	}
}

// frameAncestors is a page's policy's frame-ancestors directive's sources.
func frameAncestors(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()

	for d := range strings.SplitSeq(rec.Header().Get("Content-Security-Policy"), ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(d), "frame-ancestors "); ok {
			return v
		}
	}

	t.Fatalf("the page's policy names no frame-ancestors: %q", rec.Header().Get("Content-Security-Policy"))

	return ""
}

// THE PAGE MAY BE FRAMED BY ITS SESSION'S APPLICATION'S EMBED ORIGINS AND NOTHING ELSE
// (#1026, ADR-050): the same bytes for every session, its policy naming the origins
// the ledger keeps, X-Frame-Options dropped only then, and every script and style its
// own.
func TestThePageIsFramedByItsApplicationsOriginsAlone(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example", "https://b.example:8443"}}
	vr.views.mu.Unlock()

	rec := vr.page(t, "/browser/sessions/"+viewerSID+"/live")
	if rec.Code != http.StatusOK || rec.Body.String() != string(liveview.Page) {
		t.Fatalf("the page answered %d, %d bytes; want the embedded page", rec.Code, rec.Body.Len())
	}

	if got := frameAncestors(t, rec); got != "https://app.example https://b.example:8443" {
		t.Errorf("frame-ancestors %q, want the application's origins", got)
	}

	if xfo := rec.Header().Values("X-Frame-Options"); len(xfo) != 0 {
		t.Errorf("a page its application embeds carries X-Frame-Options %q, which refuses every frame", xfo)
	}

	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'",
		"connect-src 'self' wss://billet.example.com", "img-src 'none'", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(csp, want+";") {
			t.Errorf("the page's policy %q lacks %q", csp, want)
		}
	}

	if strings.Contains(csp, "unsafe") {
		t.Errorf("the page's policy allows something unsafe: %q", csp)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("the page is served as %q", ct)
	}

	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("the page is served with Cache-Control %q, want the edge's no-store", cc)
	}

	// A FRAME A CROSS-ORIGIN-ISOLATED PAGE MAY LOAD.
	if corp := rec.Header().Get("Cross-Origin-Resource-Policy"); corp != "cross-origin" {
		t.Errorf("the page is served with Cross-Origin-Resource-Policy %q, want cross-origin", corp)
	}

	if coep := rec.Header().Get("Cross-Origin-Embedder-Policy"); coep != "require-corp" {
		t.Errorf("the page is served with Cross-Origin-Embedder-Policy %q, want require-corp", coep)
	}
}

// THE ONE READ IS HELD BY ITS READ, NOT ITS PAGE: a source that never answers keeps the
// read past its page's answer; a page meanwhile waits for it at most its bound, reading
// nothing, and frames nowhere; a page past the line's places frames nowhere at once; and
// once the source returns the next page reads again.
func TestThePagesReadIsHeldByItsReadAndNeverWaitedFor(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.srv.viewerWait = 50 * time.Millisecond

	gate := make(chan struct{})

	var closeGate sync.Once

	release := func() { closeGate.Do(func() { close(gate) }) }

	// THE HELD READ IS LET GO AND JOINED HOWEVER THE TEST ENDS.
	t.Cleanup(func() {
		release()
		waitFor(t, func() bool {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			return vr.views.originsDone == vr.views.originsAsked
		})
	})

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.originsGate = gate
	vr.views.mu.Unlock()

	if got := frameAncestors(t, vr.viewerPage(t)); got != "'none'" {
		t.Fatalf("a page whose read never answered framed %q", got)
	}

	// THE READ STILL RUNS, holding the slot, after its page answered: every page beside it
	// answers within its bound without reading, while the read is still held (the gate is
	// closed only below, so each answer here came while it was).
	for range 3 {
		if got := frameAncestors(t, vr.viewerPage(t)); got != "'none'" {
			t.Errorf("a page beside a read in flight framed %q", got)
		}
	}

	// THE LINE FULL: a page answers at once, its bound however long.
	vr.srv.viewerWait = time.Hour

	for range viewerWaiters {
		select {
		case vr.srv.viewerWaiting <- struct{}{}:
		default:
			t.Fatal("a place in the line was taken while no page waited")
		}
	}

	if got := frameAncestors(t, vr.viewerPage(t)); got != "'none'" {
		t.Errorf("a page past the line framed %q", got)
	}

	for range viewerWaiters {
		select {
		case <-vr.srv.viewerWaiting:
		default:
			t.Fatal("a place in the line was given back by nobody who took it")
		}
	}

	vr.views.mu.Lock()
	asked, done := vr.views.originsAsked, vr.views.originsDone
	vr.views.mu.Unlock()

	if asked != 1 || done != 0 {
		t.Fatalf("the source was asked %d times and answered %d, want one read still running", asked, done)
	}

	release()

	waitFor(t, func() bool {
		vr.views.mu.Lock()
		defer vr.views.mu.Unlock()

		return vr.views.originsDone == 1 && len(vr.srv.viewerReading) == 0
	})

	vr.views.mu.Lock()
	vr.views.originsGate = nil
	vr.views.mu.Unlock()

	vr.srv.viewerWait = 2 * time.Second

	if got := frameAncestors(t, vr.viewerPage(t)); got != "https://app.example" {
		t.Errorf("once the read returned, a page framed %q, want the application's origin", got)
	}
}

// A SESSION'S ORIGINS ONCE READ ARE KEPT: a page of a real session is framed as its
// application says while the one read is taken by somebody else, until the keep runs
// out; an id naming no session keeps nothing.
func TestASessionsOriginsAreKeptAWhile(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.mu.Unlock()

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "https://app.example" {
		t.Fatalf("the first page framed %q", got)
	}

	// AN ID NAMING NO SESSION, read with the read free: it frames nowhere and keeps nothing.
	other := strings.Repeat("e", 32)
	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+other+"/live")); got != "'none'" {
		t.Errorf("an id naming no session framed %q", got)
	}

	if kept := vr.srv.viewerKept.get(other, time.Now()); kept != nil {
		t.Errorf("an id naming no session kept %q", kept)
	}

	// THE READ TAKEN BY ANOTHER, and the line full: the kept origins answer, at once.
	vr.srv.viewerReading <- struct{}{}

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+viewerSID+"/live")); got != "https://app.example" {
		t.Errorf("a page while the read was taken framed %q, want the kept origin", got)
	}

	for range viewerWaiters {
		<-vr.srv.viewerWaiting
	}

	<-vr.srv.viewerReading

	vr.views.mu.Lock()
	asked := vr.views.originsAsked
	vr.views.mu.Unlock()

	if asked != 2 {
		t.Errorf("the source was asked %d times, want twice (the session once, the id naming none once)", asked)
	}

	// THE KEEP RUNS OUT: read again.
	if got := vr.srv.viewerKept.get(viewerSID, time.Now().Add(viewerKeep)); got != nil {
		t.Errorf("origins kept past their keep: %q", got)
	}
}

// A MINTED TOKEN'S SESSION IS FRAMED UNDER A FLOOD (#1345): with the page's one read held and
// every place in its line taken, as a flood of ids naming no session holds them, a session
// whose token the API just minted is still framed by its application's origins, read by the
// mint itself; a mint the API refused keeps nothing, and a mint's read never takes the page's
// slot.
func TestAMintedTokensSessionIsFramedUnderAFlood(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeBrowserLiveView}})

	minted, refused := viewerSID, strings.Repeat("c", 32)

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{minted: {"https://app.example"}, refused: {"https://app.example"}}
	vr.views.mu.Unlock()

	// THE FLOOD: the page's one read held and every place in its line taken.
	vr.srv.viewerReading <- struct{}{}

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	t.Cleanup(func() {
		for range viewerWaiters {
			<-vr.srv.viewerWaiting
		}

		<-vr.srv.viewerReading
	})

	mint := func(id string) int {
		t.Helper()

		return vr.do(http.MethodPost, "/api/v1/browser/sessions/"+id+"/live-view", bearer(appKey)).Code
	}

	if code := mint(minted); code != http.StatusCreated {
		t.Fatalf("the mint answered %d", code)
	}

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+minted+"/live")); got != "https://app.example" {
		t.Errorf("under a flood, the page of a session whose token was just minted framed %q", got)
	}

	vr.api.minted.Store(http.StatusConflict)

	if code := mint(refused); code != http.StatusConflict {
		t.Fatalf("the refused mint answered %d", code)
	}

	if kept := vr.srv.viewerKept.get(refused, time.Now()); kept != nil {
		t.Errorf("a refused mint kept %q", kept)
	}

	if got := frameAncestors(t, vr.page(t, "/browser/sessions/"+refused+"/live")); got != "'none'" {
		t.Errorf("under a flood, the page of a session whose mint was refused framed %q", got)
	}

	vr.views.mu.Lock()
	asked := vr.views.originsAsked
	vr.views.mu.Unlock()

	if asked != 1 {
		t.Errorf("the source was asked %d times, want once, by the mint the API answered", asked)
	}
}

// THE MINT KEEPS ONLY WHAT IT PROVES, BEFORE ITS ANSWER (#1345): the 201 is held until the
// read answers; a read past its bound answers the mint at the bound and keeps nothing, holding
// its place until it returns; a failed read, an application with no origins, an id of no
// session's shape and a mint finding every place taken keep nothing; and an edge without views
// passes the mint through untouched.
func TestAMintKeepsOnlyWhatItProvesBeforeItsAnswer(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.keys.add(appKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeBrowserLiveView}})

	held, late, failed, none := strings.Repeat("1", 32), strings.Repeat("2", 32), strings.Repeat("3", 32),
		strings.Repeat("4", 32)

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{held: {"https://app.example"}, late: {"https://app.example"},
		failed: {"https://app.example"}}
	vr.views.mu.Unlock()

	gate := make(chan struct{})

	var closeGate sync.Once

	release := func() { closeGate.Do(func() { close(gate) }) }

	t.Cleanup(func() {
		release()
		waitFor(t, func() bool {
			vr.views.mu.Lock()
			defer vr.views.mu.Unlock()

			return vr.views.originsDone == vr.views.originsAsked
		})
	})

	mint := func(id string) int {
		return vr.do(http.MethodPost, mintPrefix+id+mintSuffix, bearer(appKey)).Code
	}

	asked := func() int {
		vr.views.mu.Lock()
		defer vr.views.mu.Unlock()

		return vr.views.originsAsked
	}

	// THE ANSWER WAITS FOR THE READ: held at the gate, the mint has not answered.
	vr.srv.viewerWait = time.Hour

	vr.views.mu.Lock()
	vr.views.originsGate = gate
	vr.views.mu.Unlock()

	answered := make(chan int, 1)

	go func() { answered <- mint(held) }()

	waitFor(t, func() bool { return asked() == 1 })

	select {
	case code := <-answered:
		t.Fatalf("the mint answered %d while its read was held", code)
	case <-time.After(200 * time.Millisecond):
	}

	release()

	select {
	case code := <-answered:
		if code != http.StatusCreated {
			t.Fatalf("the mint answered %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the mint never answered once its read did")
	}

	if kept := vr.srv.viewerKept.get(held, time.Now()); len(kept) != 1 {
		t.Errorf("once its read answered, the mint kept %q", kept)
	}

	// A READ PAST ITS BOUND: the mint answers at the bound and keeps nothing, its place held
	// until the read returns.
	stuck := make(chan struct{})

	t.Cleanup(func() {
		select {
		case <-stuck:
		default:
			close(stuck)
		}
	})

	vr.srv.viewerWait = 100 * time.Millisecond

	vr.views.mu.Lock()
	vr.views.originsGate = stuck
	vr.views.mu.Unlock()

	go func() { answered <- mint(late) }()

	select {
	case code := <-answered:
		if code != http.StatusCreated {
			t.Fatalf("the late mint answered %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a mint whose read never answered was held past its bound")
	}

	if len(vr.srv.viewerMinting) != 1 {
		t.Errorf("a read past its bound holds %d places, want its own until it returns", len(vr.srv.viewerMinting))
	}

	close(stuck)

	waitFor(t, func() bool { return len(vr.srv.viewerMinting) == 0 })

	if kept := vr.srv.viewerKept.get(late, time.Now()); kept != nil {
		t.Errorf("a read past its bound kept %q", kept)
	}

	vr.views.mu.Lock()
	vr.views.originsGate = nil
	vr.views.originsErr = errors.New("the ledger is gone")
	vr.views.mu.Unlock()

	vr.srv.viewerWait = 2 * time.Second

	if code := mint(failed); code != http.StatusCreated {
		t.Fatalf("the mint answered %d", code)
	}

	if kept := vr.srv.viewerKept.get(failed, time.Now()); kept != nil {
		t.Errorf("a failed read kept %q", kept)
	}

	vr.views.mu.Lock()
	vr.views.originsErr = nil
	vr.views.mu.Unlock()

	if code := mint(none); code != http.StatusCreated {
		t.Fatalf("the mint answered %d", code)
	}

	if kept := vr.srv.viewerKept.get(none, time.Now()); kept != nil {
		t.Errorf("an application with no origins kept %q", kept)
	}

	// AN ID OF NO SESSION'S SHAPE, and every mint's place taken: neither is read.
	before := asked()

	if code := mint("s1"); code != http.StatusCreated {
		t.Fatalf("the mint answered %d", code)
	}

	for range viewerMints {
		vr.srv.viewerMinting <- struct{}{}
	}

	if code := mint(held); code != http.StatusCreated {
		t.Fatalf("the mint answered %d", code)
	}

	for range viewerMints {
		<-vr.srv.viewerMinting
	}

	if got := asked(); got != before {
		t.Errorf("the source was asked %d more times for an id of no session's shape and a mint with no place",
			got-before)
	}

	// AN EDGE WITHOUT VIEWS passes the mint through, reading nothing.
	plain := newKeyRig(t, nil, false)
	plain.keys.add(otherKey, ApplicationKey{ID: keyID, ApplicationID: appID, ApplicationName: "backend",
		CreatedAt: time.Unix(1, 0), Scopes: []string{webauth.ScopeBrowserLiveView}})

	if rec := plain.do(http.MethodPost, mintPrefix+held+mintSuffix, bearer(otherKey)); rec.Code != http.StatusCreated {
		t.Errorf("an edge without views answered the mint %d", rec.Code)
	}
}

// THE MINT KEPT FOR IS THE API'S MINT: its method, its path around the session's id and its
// 201 are the API's route's own, so a change to either cannot quietly stop the keep (#1345).
func TestTheMintKeptForIsTheAPIsMint(t *testing.T) {
	t.Parallel()

	for _, r := range api.Routes() {
		if r.OperationID != "mintLiveView" {
			continue
		}

		if r.Method != http.MethodPost || r.Pattern != mintPrefix+"{id}"+mintSuffix || r.Status != http.StatusCreated {
			t.Fatalf("the API mints at %s %s answering %d; the edge keeps for POST %s{id}%s answered 201",
				r.Method, r.Pattern, r.Status, mintPrefix, mintSuffix)
		}

		return
	}

	t.Fatal("the API has no mintLiveView")
}

// A LATER READ IS NEVER OVERWRITTEN by an earlier one finishing after it (#1345).
func TestAnEarlierReadNeverOverwritesALaterOne(t *testing.T) {
	t.Parallel()

	var c viewerCache

	now := time.Now()

	c.put(viewerSID, []string{"https://new.example"}, now, now.Add(time.Hour))
	c.put(viewerSID, []string{"https://old.example"}, now.Add(-time.Second), now.Add(time.Hour))

	if got := c.get(viewerSID, now); len(got) != 1 || got[0] != "https://new.example" {
		t.Errorf("after an earlier read finished second, the cache keeps %q", got)
	}
}

// A PAGE'S READ IS KEPT FROM WHEN IT BEGAN, not when it answered (#1348): a source that took
// most of the bound leaves an entry kept viewerKeep from before its wait, so a change committed
// while it read reaches a page within viewerKeep of the change. Judged from the times around
// the page, never from a race: the read began before the source's delay, so its keep ends a
// whole delay before one counted from its answer would.
func TestAPagesReadIsKeptFromWhenItBegan(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.srv.viewerWait = time.Hour

	const delay = 1500 * time.Millisecond

	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.originsLate = delay
	vr.views.mu.Unlock()

	if got := frameAncestors(t, vr.viewerPage(t)); got != "https://app.example" {
		t.Fatalf("the page whose source took most of its bound framed %q", got)
	}

	answered := time.Now()

	vr.srv.viewerKept.mu.Lock()
	k, ok := vr.srv.viewerKept.kept[viewerSID]
	vr.srv.viewerKept.mu.Unlock()

	if !ok {
		t.Fatal("the read kept nothing")
	}

	if latest := answered.Add(viewerKeep - delay); !k.until.Before(latest) {
		t.Errorf("the read is kept until %s, past %s: counted from its answer, not its start", k.until, latest)
	}
}

// THE KEEP COUNTS FROM THE READ'S START, and at its bound one entry goes, the expired
// first, never every one.
func TestTheKeepCountsFromTheReadAndEvictsOneAtItsBound(t *testing.T) {
	t.Parallel()

	var c viewerCache

	// A READ BEGUN 1.9 S AGO, its page still waiting: kept for the keep from its start.
	began := time.Now().Add(-1900 * time.Millisecond)
	c.put("a", []string{"https://a.example"}, began, time.Now().Add(time.Second))

	if got := c.get("a", began.Add(viewerKeep-time.Millisecond)); len(got) != 1 {
		t.Errorf("kept origins read %q just inside the keep from the read's start", got)
	}

	if got := c.get("a", began.Add(viewerKeep)); got != nil {
		t.Errorf("origins read %q at the keep's end from the read's start, after its 1.9 s", got)
	}

	// A READ WHOSE PAGE'S BOUND HAS PASSED keeps nothing.
	c.put("late", []string{"https://late.example"}, began, time.Now().Add(-time.Millisecond))

	if got := c.get("late", time.Now()); got != nil {
		t.Errorf("a read past its page's bound was kept: %q", got)
	}

	// AT THE BOUND: an expired entry goes first, and the warm ones stay.
	var d viewerCache

	now := time.Now()
	later := now.Add(time.Hour)

	d.put("old", []string{"https://old.example"}, now.Add(-time.Hour), later)

	for i := range viewerKeepMost - 1 {
		d.put(fmt.Sprintf("warm-%d", i), []string{"https://w.example"}, now, later)
	}

	d.put("new", []string{"https://new.example"}, now, later)

	if len(d.kept) != viewerKeepMost {
		t.Fatalf("the cache holds %d entries, want its bound of %d", len(d.kept), viewerKeepMost)
	}

	if _, has := d.kept["old"]; has {
		t.Error("the expired entry stayed while a warm one could have gone")
	}

	if d.get("warm-0", now) == nil || d.get("new", now) == nil {
		t.Error("a warm entry, or the new one, went at the bound")
	}

	// AT THE BOUND WITH EVERY ENTRY WARM: one goes, never the bound passed.
	var w viewerCache

	for i := range viewerKeepMost + 3 {
		w.put(fmt.Sprintf("warm-%d", i), []string{"https://w.example"}, now, later)
	}

	if len(w.kept) != viewerKeepMost {
		t.Errorf("an all-warm cache holds %d entries past its bound of %d", len(w.kept), viewerKeepMost)
	}

	if w.get(fmt.Sprintf("warm-%d", viewerKeepMost+2), now) == nil {
		t.Error("the newest entry was not kept at the bound")
	}
}

// WHAT CANNOT BE PROVED FRAMES NOWHERE: a session that does not exist or whose
// application names none, an id of no session's shape (never read), a read that failed
// or took past its bound, a full set of reads, and an origin the ledger holds that the
// parser does not take; each answers the same page with frame-ancestors 'none' and
// X-Frame-Options kept.
func TestAPageWhoseOriginsCannotBeProvedIsFramedNowhere(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		set   func(*viewRig)
		id    string
		reads int
		// took is how long the page takes to answer on the bubble's clock: its bound where its
		// read cannot answer within it, nothing where it is answered or refused at once.
		took time.Duration
	}{
		"no such session":             {set: func(*viewRig) {}, id: viewerSID, reads: 1},
		"an id of no session's shape": {set: func(*viewRig) {}, id: "s1", reads: 0},
		"an upper-case id":            {set: func(*viewRig) {}, id: strings.ToUpper("abcdef") + viewerSID[6:], reads: 0},
		"a read that failed": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.views.originsErr = errors.New("ledger busy")
		}, id: viewerSID, reads: 1},
		// A SOURCE THAT IGNORES ITS CONTEXT, held until the test lets it go and then
		// answering whole: the page answers at its bound regardless, and frames nowhere.
		"a read past its bound": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.views.originsGate = make(chan struct{})
			vr.srv.viewerWait = 50 * time.Millisecond
		}, id: viewerSID, reads: 1, took: 50 * time.Millisecond},
		"every read slot taken": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.srv.viewerWait = 50 * time.Millisecond
			for range viewerReads {
				vr.srv.viewerReading <- struct{}{}
			}
		}, id: viewerSID, reads: 0, took: 50 * time.Millisecond},
		// THE READ HELD AND EVERY PLACE IN THE LINE TAKEN: nothing at once (a page takes a
		// free read without a place, so the read is held here too).
		"every place in the line taken": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
			vr.srv.viewerWait = time.Hour
			for range viewerReads {
				vr.srv.viewerReading <- struct{}{}
			}
			for range viewerWaiters {
				vr.srv.viewerWaiting <- struct{}{}
			}
		}, id: viewerSID, reads: 0},
		"an origin the parser refuses": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://app.example; script-src *"}}
		}, id: viewerSID, reads: 1},
		"a wildcard the ledger holds": {set: func(vr *viewRig) {
			vr.views.origins = map[string][]string{viewerSID: {"https://*.example"}}
		}, id: viewerSID, reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// IN A BUBBLE, so the page's bound passes only once every goroutine waits: the read is
			// certain to have been asked, and held at its gate, before the bound answers the page
			// without it. On the wall clock a loaded runner could schedule the read after its bound,
			// and the read rightly never starts then (#2353).
			synctest.Test(t, func(t *testing.T) {
				framedNowhere(t, tc.set, tc.id, tc.reads, tc.took)
			})
		})
	}
}

// framedNowhere serves id's page on an edge set by set, and holds it to frame-ancestors 'none'
// with X-Frame-Options kept, answered after exactly took on the bubble's clock, its ledger asked
// reads times by then, and a read held at its gate still unanswered.
func framedNowhere(t *testing.T, set func(*viewRig), id string, reads int, took time.Duration) {
	t.Helper()

	vr := newOfflineViewRig(t, t.Context(), true)
	vr.views.mu.Lock()
	set(vr)
	gate := vr.views.originsGate
	vr.views.mu.Unlock()

	// THE HELD READ LET GO once the page has answered without it, or at the page's own bound of
	// 30 s, so a page that waited for it fails here by name rather than at the suite's timeout.
	var once sync.Once

	release := func() {
		if gate != nil {
			once.Do(func() { close(gate) })
		}
	}

	guard := time.AfterFunc(30*time.Second, release)
	t.Cleanup(func() {
		guard.Stop()
		release()
	})

	began := time.Now()
	rec := vr.page(t, "/browser/sessions/"+id+"/live")
	elapsed := time.Since(began)

	// WHAT THE LEDGER WAS ASKED BY THE TIME THE PAGE ANSWERED, before its held read is let go.
	vr.views.mu.Lock()
	asked, done := vr.views.originsAsked, vr.views.originsDone
	vr.views.mu.Unlock()

	release()

	if elapsed != took {
		t.Errorf("the page answered after %s on the bubble's clock, want %s", elapsed, took)
	}

	if rec.Code != http.StatusOK || rec.Body.String() != string(liveview.Page) {
		t.Fatalf("answered %d, %d bytes; want the page", rec.Code, rec.Body.Len())
	}

	if got := frameAncestors(t, rec); got != "'none'" {
		t.Errorf("frame-ancestors %q, want 'none'", got)
	}

	if xfo := rec.Header().Get("X-Frame-Options"); xfo != "DENY" {
		t.Errorf("X-Frame-Options %q, want DENY", xfo)
	}

	if asked != reads {
		t.Errorf("the ledger was asked %d times by the page's answer, want %d", asked, reads)
	}

	// A HELD READ IS STILL HELD when the page answers without it; any other has returned.
	switch {
	case gate != nil && done != 0:
		t.Errorf("%d of the ledger's %d reads had returned by the page's answer; want its held read still held",
			done, asked)
	case gate == nil && done != asked:
		t.Errorf("%d of the ledger's %d reads had returned by the page's answer; want all", done, asked)
	}

	// EVERY READ JOINED before the test ends, a late one among them, and none begun since.
	synctest.Wait()

	vr.views.mu.Lock()
	defer vr.views.mu.Unlock()

	if vr.views.originsAsked != reads || vr.views.originsDone != reads {
		t.Errorf("once settled the ledger was asked %d times and answered %d, want %d each", vr.views.originsAsked,
			vr.views.originsDone, reads)
	}
}

// A PAGE TAKES A FREE READ WITHOUT A PLACE IN THE LINE: with every place taken and the
// read free, a burst one larger than the line is still framed by its origins.
func TestAPageTakesAFreeReadWithEveryPlaceInTheLineTaken(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.views.mu.Lock()
	vr.views.origins = map[string][]string{viewerSID: {"https://app.example"}}
	vr.views.mu.Unlock()

	for range viewerWaiters {
		vr.srv.viewerWaiting <- struct{}{}
	}

	rec := vr.page(t, "/browser/sessions/"+viewerSID+"/live")

	if got := frameAncestors(t, rec); got != "https://app.example" {
		t.Errorf("frame-ancestors %q with the read free, want the session's origins", got)
	}

	// THE PAGE TOOK NO PLACE AND KEPT NO READ: the line is as the test filled it, and the
	// read is free again once its answer is kept (the rig goes with the test).
	if n := len(vr.srv.viewerWaiting); n != viewerWaiters {
		t.Errorf("%d places in the line are taken after the page, want the %d the test took", n, viewerWaiters)
	}

	waitFor(t, func() bool { return len(vr.srv.viewerReading) == 0 })
}

// THE PAGE'S FILES ARE ITS OWN, BY THEIR NAMES ALONE: each served as what it is, the SDK
// alone readable by another site's page, and any other name refused.
func TestThePagesFilesAreServedByName(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)

	for name, want := range map[string]struct {
		body        []byte
		contentType string
		corp        string
		acao        string
	}{
		"boot.js":  {liveview.Boot, "text/javascript; charset=utf-8", "same-origin", ""},
		"view.js":  {liveview.View, "text/javascript; charset=utf-8", "same-origin", ""},
		"core.js":  {liveview.Core, "text/javascript; charset=utf-8", "same-origin", ""},
		"live.css": {liveview.Style, "text/css; charset=utf-8", "same-origin", ""},
		// THE SDK WITH THIS EDGE'S ORIGIN WRITTEN INTO IT, and nothing else of it changed.
		"sdk.js": {withEdgeLine(liveview.SDK, `  var EDGE = "`+origin+`";`), "text/javascript; charset=utf-8",
			"cross-origin", "*"},
	} {
		rec := vr.page(t, "/browser/live-view/"+name)

		if rec.Code != http.StatusOK || rec.Body.String() != string(want.body) || len(want.body) == 0 {
			t.Errorf("%s answered %d, %d bytes; want its embedded %d", name, rec.Code, rec.Body.Len(), len(want.body))
		}

		h := rec.Header()
		if h.Get("Content-Type") != want.contentType || h.Get("Cross-Origin-Resource-Policy") != want.corp ||
			h.Get("Access-Control-Allow-Origin") != want.acao || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s is served with %v", name, h)
		}
	}

	for _, path := range []string{"/browser/live-view/live.html", "/browser/live-view/embed.go",
		"/browser/live-view/..%2fembed.go", "/browser/live-view/"} {
		if rec := vr.page(t, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", path, rec.Code)
		}
	}
}

// withEdgeLine is sdk with its whole edge line replaced by line, as the test expects the
// edge to serve it; the same words elsewhere (a comment) stay.
func withEdgeLine(sdk []byte, line string) []byte {
	lines := bytes.Split(sdk, []byte("\n"))
	for i, l := range lines {
		if string(l) == sdkEdgeLine {
			lines[i] = []byte(line)
		}
	}

	return bytes.Join(lines, []byte("\n"))
}

// THE SDK'S LINE FOR ITS EDGE IS THERE ONCE, so every edge writes its origin into it; and
// what is written is a JSON string, which no origin's characters end early.
func TestTheSDKNamesTheEdgeThatServesIt(t *testing.T) {
	t.Parallel()

	if n := sdkEdgeLines(liveview.SDK); n != 1 {
		t.Fatalf("the SDK holds its edge's line %d times, want once", n)
	}

	// A LINE THAT IS ONLY MENTIONED (in a comment) IS NOT THE LINE.
	if n := sdkEdgeLines([]byte("// " + sdkEdgeLine + "\n")); n != 0 {
		t.Errorf("a comment naming the line counted %d times", n)
	}

	got, err := sdkFor("https://edge.example:8443")
	if err != nil || !bytes.Contains(got, []byte(`  var EDGE = "https://edge.example:8443";`)) || sdkEdgeLines(got) != 0 {
		t.Errorf("an edge's origin was not written into the SDK: %v", err)
	}

	// WHAT IS NOT EXACTLY AN ORIGIN NAMES NO EDGE, and the edge serves no views.
	for _, bad := range []string{"", "https://edge.example/", "https://edge.example/path", "edge.example",
		`https://edge.example"</script>`, "ftp://edge.example", "https://user@edge.example", "https://edge.example:",
		"https://Edge.example", "https://bücher.example", "https://127.1", "https://a;b.example",
		`https://a"b.example`, "https://edge.0x10"} {
		if _, err := sdkFor(bad); err == nil {
			t.Errorf("the SDK was written to name %q", bad)
		}
	}

	// A LAST LABEL THAT ONLY BEGINS LIKE A NUMBER IS A NAME, as the configuration takes it.
	for _, good := range []string{"https://billet.0xgo", "https://edge.example", "https://127.0.0.1:7718"} {
		if _, err := sdkFor(good); err != nil {
			t.Errorf("the SDK refused %q: %v", good, err)
		}
	}

	for _, bad := range []string{"https://edge."} {
		if _, err := sdkFor(bad); err == nil {
			t.Errorf("the SDK was written to name %q", bad)
		}
	}
}

// AN EDGE THAT SERVES NO VIEWS SERVES NO PAGE.
func TestAnEdgeWithoutViewsServesNoPage(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	for _, path := range []string{"/browser/sessions/" + viewerSID + "/live", "/browser/live-view/sdk.js"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s answered %d on an edge serving no views", path, rec.Code)
		}
	}

	if _, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: time.Hour, Recheck: time.Minute,
		Store: r.store, GitHub: r.gh, API: r.api, Now: time.Now, Log: slog.New(slog.DiscardHandler),
		Views: newFakeViews(t.Context(), false)}); err == nil {
		t.Error("an edge serving views with no bandwidth was built")
	}
}

// A VIEW'S BUDGET IS HELD BETWEEN FRAMES (#1026): within a second's burst nothing waits;
// past it each frame waits what it is past by, never longer than the cap, and nothing is
// owed past the cap, so a large frame holds back none of the small ones after it; a long
// quiet spell earns no more than the burst.
func TestAViewsBudgetIsHeldBetweenFrames(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	p := pace{rate: 1000, cap: 300 * time.Millisecond}

	for i, want := range []time.Duration{0, 0, 300 * time.Millisecond} {
		if got := p.after(500, start); got != want {
			t.Errorf("frame %d of 500 bytes at 1000 a second waits %s, want %s", i+1, got, want)
		}
	}

	// A FRAME AFTER A CUT WAIT is owed its own half second, cut to the cap again.
	if got := p.after(500, start.Add(300*time.Millisecond)); got != 300*time.Millisecond {
		t.Errorf("a frame after a cut wait waits %s, want the cap", got)
	}

	// A FRAME A MINUTE'S WORTH OF THE BUDGET waits the cap and leaves nothing owed past it:
	// a small frame after it waits its own share.
	big := start.Add(10 * time.Second)
	if got := p.after(60_000, big); got != 300*time.Millisecond {
		t.Errorf("a minute's worth waits %s, want the cap", got)
	}

	if got := p.after(10, big.Add(300*time.Millisecond)); got != 10*time.Millisecond {
		t.Errorf("10 bytes after a minute's worth wait %s, want their own 10ms", got)
	}

	// A QUIET MINUTE EARNS A SECOND'S BURST, no more.
	later := start.Add(time.Minute)
	if got := p.after(1000, later); got != 0 {
		t.Errorf("a second's worth after a quiet minute waits %s", got)
	}

	if got := p.after(100, later); got != 100*time.Millisecond {
		t.Errorf("past the burst, 100 bytes wait %s, want 100ms", got)
	}

	if got := (&pace{}).after(1<<30, start); got != 0 {
		t.Errorf("no budget waits %s", got)
	}
}

// THE BUDGET HOLDS THE ENGINE'S FRAMES BACK, EVERY WAIT WITHIN ITS CAP: frames past the
// budget reach the viewer whole and each about the cap after the last, never seconds later
// however small the budget.
func TestTheBudgetHoldsFramesBackWithinItsCap(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget, vr.srv.views.pauseCap = 1, 200*time.Millisecond

	// EACH WAIT AS IT BEGINS, and each read of the engine's stream as it begins: the read
	// after a wait must begin no sooner than the wait's end.
	var waits struct {
		mu    sync.Mutex
		d     []time.Duration
		began []time.Time
		reads []time.Time
	}

	vr.srv.views.waiting = func(d time.Duration) {
		waits.mu.Lock()
		defer waits.mu.Unlock()

		waits.d = append(waits.d, d)
		waits.began = append(waits.began, time.Now())
	}

	vr.views.mu.Lock()
	vr.views.readEntered = func(int) {
		waits.mu.Lock()
		defer waits.mu.Unlock()

		waits.reads = append(waits.reads, time.Now())
	}
	vr.views.mu.Unlock()

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	toldOfSession(t, s, false)

	engine := vr.engineEnd(t)
	sent := frame('f', strings.Repeat("j", 100))

	go func() {
		for range 4 {
			if _, err := engine.Write(sent); err != nil {
				return
			}
		}
	}()

	for i := range 4 {
		got, err := readWithin(s, len(sent), 5*time.Second)
		if err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("frame %d: the viewer read %q (%v)", i+1, got, err)
		}
	}

	// ONE BYTE A SECOND: the relay waited the cap after each frame, exactly, every wait
	// within it, the edge's own record of each wait and not the reader's clock.
	waits.mu.Lock()
	defer waits.mu.Unlock()

	if len(waits.d) < 3 {
		t.Fatalf("the relay waited %d times for four frames past the budget, want at least 3", len(waits.d))
	}

	for i, d := range waits.d {
		if d != 200*time.Millisecond {
			t.Errorf("wait %d was %s, want the cap of 200ms", i+1, d)
		}

		// THE NEXT READ OF THE ENGINE BEGAN ONLY ONCE THE WAIT HAD RUN ITS COURSE.
		next := -1
		for j, at := range waits.reads {
			if at.After(waits.began[i]) {
				next = j

				break
			}
		}

		// THE LAST WAIT MAY HAVE NO READ AFTER IT (no fifth frame); every other must.
		switch {
		case next < 0 && i < len(waits.d)-1:
			t.Errorf("after wait %d the engine was never read again", i+1)
		case next >= 0 && waits.reads[next].Sub(waits.began[i]) < d-10*time.Millisecond:
			t.Errorf("after wait %d the engine was read %s later, before the wait's %s ran out", i+1,
				waits.reads[next].Sub(waits.began[i]), d)
		}
	}
}

// readWithin reads n bytes from r, or fails once d has passed.
func readWithin(r io.Reader, n int, d time.Duration) ([]byte, error) {
	type read struct {
		b   []byte
		err error
	}

	done := make(chan read, 1)

	go func() {
		b := make([]byte, n)
		_, err := io.ReadFull(r, b)
		done <- read{b, err}
	}()

	select {
	case got := <-done:
		return got.b, got.err
	case <-time.After(d):
		return nil, errors.New("nothing read in time")
	}
}

// A FRAME'S HEAD IS WEIGHED WITH IT (#1348): each frame is charged its five bytes of kind and
// length beside its payload, by its view's budget and by every view's, so at a byte a second one
// frame of a two-byte payload waits exactly six seconds past the second's burst, from the one
// moment it is judged at: its payload alone would wait one, and a head of four bytes five.
func TestAFramesHeadIsWeighedWithIt(t *testing.T) {
	t.Parallel()

	t.Run("its view's budget", func(t *testing.T) {
		t.Parallel()

		vr := newViewRig(t, false)
		vr.srv.views.budget = 1
		vr.srv.views.pauseCap = time.Hour

		weighsHeads(t, vr, 'i')
	})

	t.Run("every view's budget", func(t *testing.T) {
		t.Parallel()

		vr := newViewRig(t, false)
		vr.srv.views.budget = 1 << 30
		vr.srv.views.edge = &sharedPace{p: pace{rate: 1, cap: time.Hour}}

		weighsHeads(t, vr, 'c')
	})
}

// weighsHeads sends one frame of kind with a two-byte payload through vr's view, whose budget is
// a byte a second, and holds its wait to its head's weight.
func weighsHeads(t *testing.T, vr *viewRig, kind byte) {
	t.Helper()

	waited := make(chan time.Duration, 4)
	vr.srv.views.waiting = func(d time.Duration) {
		select {
		case waited <- d:
		default:
		}
	}

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	toldOfSession(t, s, false)
	engine := vr.engineEnd(t)

	held := frame(kind, "{}")

	go func() { _, _ = engine.Write(held) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(s, len(held), 5*time.Second); err != nil || !bytes.Equal(got, held) {
		t.Fatalf("read %q (%v), want the frame", got, err)
	}

	select {
	case d := <-waited:
		if d != 6*time.Second {
			t.Errorf("a seven-byte frame at a byte a second waited %s, want six seconds past the burst", d)
		}
	case <-time.After(5 * time.Second):
		t.Error("a frame past the burst waited for nothing")
	}
}

// A VIEW'S END ENDS ITS BUDGET'S WAIT: a revocation while the edge holds the engine's
// next frame back closes the view at once with its code.
func TestAViewsEndEndsItsBudgetsWait(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget, vr.srv.views.pauseCap = 1, time.Minute

	waiting := make(chan time.Duration, 1)
	vr.srv.views.waiting = func(d time.Duration) {
		select {
		case waiting <- d:
		default:
		}
	}

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	toldOfSession(t, s, false)

	engine := vr.engineEnd(t)
	sent := frame('f', strings.Repeat("j", 100))

	go func() {
		for range 2 {
			if _, err := engine.Write(sent); err != nil {
				return
			}
		}
	}()

	if _, err := readWithin(s, len(sent), 10*time.Second); err != nil {
		t.Fatal(err)
	}

	// THE EDGE NOW WAITS, a minute's cap, before it reads the second frame: revoked once
	// the wait has begun.
	select {
	case d := <-waiting:
		if d < 30*time.Second {
			t.Fatalf("the budget's wait is %s, want about the minute's cap", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the budget's wait never began")
	}

	ended := time.Now()

	vr.srv.views.held.end("v1")

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(s)
		done <- err
	}()

	select {
	case err := <-done:
		if code := websocket.CloseCode(err); code != websocket.CloseAuthorisationEnded {
			t.Errorf("the view closed with %d (%v), want %d", code, err, websocket.CloseAuthorisationEnded)
		}

		if took := time.Since(ended); took > 5*time.Second {
			t.Errorf("the view took %s to end after its revocation", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a view revoked during its budget's wait never ended")
	}

	// AND THE VIEW LETS EVERYTHING GO, its wait among it: its stream ended and its place
	// given back well within the minute its wait could have taken.
	waitFor(t, func() bool {
		_, ended, _, _ := vr.views.counts()

		vr.srv.views.mu.Lock()
		defer vr.srv.views.mu.Unlock()

		return ended == 1 && vr.srv.views.byApp[appID] == 0
	})
}

// EVERY VIEW DRAWS ON ONE BUDGET TOGETHER (#1346): two views each within their own budget wait for
// the edge's once their frames together pass it, and a busy edge's wait is a view's, at most its
// cap, the debt past it given up rather than holding any view longer.
func TestEveryViewDrawsOnOneBudgetTogether(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	edge := &sharedPace{p: pace{rate: 1000, cap: time.Second}}
	one, two := pace{rate: 1000, cap: time.Second}, pace{rate: 1000, cap: time.Second}

	wait := func(own *pace, n int64, at time.Time) time.Duration {
		return max(own.after(n, at), edge.after(n, at))
	}

	// A SECOND'S BURST FOR THE EDGE, the first view's frame taking it all.
	if got := wait(&one, 1000, start); got != 0 {
		t.Errorf("the first view's frame within the edge's burst waits %s", got)
	}

	// THE SECOND VIEW IS WITHIN ITS OWN BURST, and still waits for the edge's.
	if got := wait(&two, 500, start); got != 500*time.Millisecond {
		t.Errorf("the second view's frame past the edge's budget waits %s, want 500ms", got)
	}

	// A BUSY EDGE'S WAIT IS A VIEW'S CAP, no longer.
	if got := wait(&one, 60_000, start); got != time.Second {
		t.Errorf("a frame far past the edge's budget waits %s, want its one-second cap", got)
	}
}

// AN EDGE SERVING VIEWS NEEDS EVERY VIEW'S BUDGET TOGETHER, NO LESS THAN ONE'S (#1346): none, or
// less than one view's, is refused; one view's exactly is taken.
func TestAnEdgeServingViewsNeedsEveryViewsBudgetTogether(t *testing.T) {
	t.Parallel()

	r := newRig(t, nil)

	for name, tc := range map[string]struct {
		budget int64
		ok     bool
	}{"none": {0, false}, "less than one view's": {1 << 20, false}, "one view's": {2 << 20, true}} {
		_, err := New(t.Context(), Options{Origin: origin, Secure: true, Lifetime: time.Hour, Recheck: time.Minute,
			Store: r.store, GitHub: r.gh, API: r.api, Now: time.Now, Log: slog.New(slog.DiscardHandler),
			Views: newFakeViews(t.Context(), false), ViewBandwidth: 2 << 20, EdgeViewBandwidth: tc.budget})

		switch {
		case tc.ok && err != nil:
			t.Errorf("an edge serving views with %s for every view's budget was refused: %v", name, err)
		case !tc.ok && (err == nil || !strings.Contains(err.Error(), "every view's together")):
			t.Errorf("an edge serving views with %s for every view's budget answered %v", name, err)
		}
	}
}

// TWO VIEWS SHARE ONE BUDGET THROUGH THE RELAY, AND NOTHING THE ENGINE KEEPS IS LOST (#1346): one
// view's pages message spends every view's budget; the other view's screencast frame, within its
// own budget's burst and the shared one's alone, is carried whole and only then waits, which a
// budget of its own would not have made it; a control kind waits for nothing shared; a kind no
// viewer reads is carried nowhere; and a known kind past what a viewer reads of it ends the view.
func TestTwoViewsShareOneBudgetThroughTheRelay(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.srv.views.budget = 1 << 30
	vr.srv.views.edge = &sharedPace{p: pace{rate: 10, cap: time.Hour}}

	waited := make(chan time.Duration, 16)
	vr.srv.views.waiting = func(d time.Duration) {
		select {
		case waited <- d:
		default:
		}
	}

	first, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	toldOfSession(t, first, false)
	firstEngine := vr.engineEnd(t)

	// A PAGES MESSAGE, not a frame, spends the shared budget's burst and more: ten bytes a second, so
	// its debt of minutes outlasts the test.
	pages := frame('t', `[`+strings.Repeat(`{"id":"x","title":"t"},`, 200)+`{"id":"y"}]`)

	go func() { _, _ = firstEngine.Write(pages) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(first, len(pages), 5*time.Second); err != nil || !bytes.Equal(got, pages) {
		t.Fatalf("the first view's pages: %q (%v)", got, err)
	}

	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the first view's pages message never waited for every view's spent budget")
	}

	vr.views.mu.Lock()
	vr.views.engine = nil
	vr.views.mu.Unlock()

	second, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open the second view: %v", err)
	}

	toldOfSession(t, second, false)
	secondEngine := vr.engineEnd(t)

	// A FRAME WITHIN A SECOND'S BURST OF A BUDGET OF ITS OWN waits only for the first view's spending.
	only := frame('f', "")

	go func() { _, _ = secondEngine.Write(only) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(second, len(only), 5*time.Second); err != nil || !bytes.Equal(got, only) {
		t.Fatalf("a view opened under a spent budget read %q (%v), want its one frame", got, err)
	}

	select {
	case d := <-waited:
		if d < time.Minute {
			t.Errorf("the second view waited %s after its frame", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second view's frame waited for nothing, though another view had spent every view's budget")
	}

	vr.views.mu.Lock()
	vr.views.engine = nil
	vr.views.mu.Unlock()

	third, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open the third view: %v", err)
	}

	toldOfSession(t, third, false)
	thirdEngine := vr.engineEnd(t)

	// A CONTROL KIND, a kind no viewer reads, and a control kind again, none waiting for the spent
	// shared budget, the unknown carried nowhere; then a focus, sent only once that is checked, which
	// waits for it. A wait after a frame is reported before the next frame is read, so once the last
	// control kind is read every wait before it has been.
	held, unknown, released := frame('i', `{"held":true}`), frame('z', "ignored"), frame('i', `{"held":false}`)
	focus := frame('c', `{"focused":true}`)

	go func() {
		for _, b := range [][]byte{held, unknown, released} {
			if _, err := thirdEngine.Write(b); err != nil {
				return
			}
		}
	}()

	for _, want := range [][]byte{held, released} {
		if got, err := readWithin(third, len(want), 5*time.Second); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("the third view read %q (%v), want %q", got, err, want)
		}
	}

	select {
	case d := <-waited:
		t.Errorf("a control kind waited %s for every view's budget", d)
	default:
	}

	go func() { _, _ = thirdEngine.Write(focus) }() //nolint:errcheck // what the viewer reads is the test's

	if got, err := readWithin(third, len(focus), 5*time.Second); err != nil || !bytes.Equal(got, focus) {
		t.Fatalf("the third view read %q (%v), want its focus", got, err)
	}

	select {
	case d := <-waited:
		if d < time.Minute {
			t.Errorf("the focus waited %s", d)
		}
	case <-time.After(5 * time.Second):
		t.Error("a focus waited for nothing, though every view's budget was spent")
	}

	vr.views.mu.Lock()
	vr.views.engine = nil
	vr.views.mu.Unlock()

	fourth, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open the fourth view: %v", err)
	}

	toldOfSession(t, fourth, false)
	fourthEngine := vr.engineEnd(t)

	// A FOCUS PAST WHAT A VIEWER READS OF ONE ends the view as a relay lost.
	oversized := frame('c', strings.Repeat("x", 4097))

	go func() { _, _ = fourthEngine.Write(oversized) }() //nolint:errcheck // what the viewer reads is the test's

	if _, err := readWithin(fourth, 1, 5*time.Second); websocket.CloseCode(err) != websocket.CloseRelayLost {
		t.Errorf("a focus past a viewer's bound ended the view with %v, want relay lost", err)
	}
}
