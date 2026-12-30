package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/edge"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/nodeplane"
	"github.com/billet-dev/billet/internal/relay/mux"
	"github.com/billet-dev/billet/internal/webauth"
	"github.com/billet-dev/billet/internal/workspace"
)

// A SESSION'S IDENTITY IS SPLIT INTO WHAT WAS CHOSEN AND WHAT THE GUEST REPORTED: a
// guest field is the guest's word only once its engine read it, never from what the
// start asked, and one it left empty is no word at all.
func TestASessionsIdentityIsSplitIntoChosenAndTheGuestsReport(t *testing.T) {
	t.Parallel()

	starting := browser.Session{Asked: `{"locale":"en-US","timezone":"UTC","chrome":"","cpus":0}`}

	v := sessionView(starting)
	if v.Identity["locale"] != "en-US" || v.GuestReport != nil {
		t.Errorf("a starting session's view is %+v, want its chosen fields and no guest report", v)
	}

	running := browser.Session{Asked: starting.Asked,
		Identity: `{"locale":"en-US","timezone":"UTC","chrome":"158.0.8127.88","cpus":2,"fonts":""}`}

	v = sessionView(running)
	if _, ok := v.Identity["chrome"]; ok || v.Identity["timezone"] != "UTC" {
		t.Errorf("the chosen identity is %v, want no guest field in it", v.Identity)
	}

	if v.GuestReport["chrome"] != "158.0.8127.88" || v.GuestReport["cpus"] != float64(2) {
		t.Errorf("the guest's report is %v, want its chrome and cpus", v.GuestReport)
	}

	if _, ok := v.GuestReport["fonts"]; ok {
		t.Errorf("the guest's report carries an empty field: %v", v.GuestReport)
	}
}

// A REFUSAL'S OWN WORDS ARE KEPT, its sentinels dropped.
func TestARefusalKeepsItsOwnWords(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("%w: the identity's cpus is not one a browser can be given", alloc.ErrBrowserRefused)

	if got := refusalWords(err); got != "the identity's cpus is not one a browser can be given" {
		t.Errorf("refusalWords = %q", got)
	}

	if got := refusalWords(errors.New("something else")); got == "something else" {
		t.Errorf("an error that is no refusal was quoted: %q", got)
	}
}

// AN APPLICATION REMOVED WHILE ITS START WAS ADMITTED IS ONE THAT DOES NOT STAND, and a
// refusal of what a start asked carries its own words alone.
func TestAStartsRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	removed := fmt.Errorf("browserctl: %w", fmt.Errorf("%w: application a1", alloc.ErrApplicationRemoved))
	if err := startRefusal(removed); !errors.Is(err, api.ErrNoApplication) {
		t.Errorf("a start of a removed application = %v, want ErrNoApplication", err)
	}

	refused := fmt.Errorf("%w: a lifetime of 1s is outside 30s to 1h0m0s", alloc.ErrBrowserRefused)

	var r *api.BrowserRefusal
	if err := startRefusal(refused); !errors.As(err, &r) || r.Reason != "a lifetime of 1s is outside 30s to 1h0m0s" {
		t.Errorf("a refused start = %v, want its own words", err)
	}

	// A LIST OF ALLOWED HOSTS THE START MAY NOT NAME IS ITS OWN WORDS TOO (#1031), for a session
	// and a context alike.
	hosts := fmt.Errorf("browserctl: %w", fmt.Errorf("%w: %w: a session's list stays within its application's",
		alloc.ErrAllowedHosts, application.ErrHostsWiden))
	wantHosts := strings.TrimPrefix(application.ErrHostsWiden.Error(), "application: ") +
		": a session's list stays within its application's"

	if err := startRefusal(hosts); !errors.As(err, &r) || r.Reason != wantHosts {
		t.Errorf("a start naming a wider list = %v, want its own words", err)
	}

	if err := contextRefusal(hosts); !errors.As(err, &r) || r.Reason != wantHosts {
		t.Errorf("a context naming a wider list = %v, want its own words", err)
	}

	// A LIST NO NODE ENFORCES YET IS NOT OFFERED, never no room to try again; and a list the
	// ledger holds that billet did not write is its could-not-tell, never the request's fault.
	// A LIST'S ANSWER WINS OVER ROOM'S, a start that tried a golden for room first included.
	joined := errors.Join(fmt.Errorf("golden g1: %w", alloc.ErrNoCapacity), alloc.ErrAllowedHostsNotEnforced)
	if err := startRefusal(joined); !errors.Is(err, api.ErrAllowedHostsNotEnforced) {
		t.Errorf("a start that met no room and then a list = %v, want ErrAllowedHostsNotEnforced", err)
	}

	widened := errors.Join(fmt.Errorf("golden g1: %w", alloc.ErrNoCapacity),
		fmt.Errorf("%w: %w", alloc.ErrAllowedHosts, application.ErrHostsWiden))
	if err := startRefusal(widened); !errors.As(err, &r) {
		t.Errorf("a start that met no room and then a wider list = %v, want the list's own words", err)
	}

	required := fmt.Errorf("%w: neither names one", alloc.ErrAllowedHostsRequired)
	if err := startRefusal(required); !errors.Is(err, api.ErrBrowserRefused) ||
		!strings.Contains(err.Error(), "name one in allowed_hosts") {
		t.Errorf("a start under the requirement = %v, want a refusal of the request saying to name a list", err)
	}

	// GOLDENS REFUSING FOR MIXED REASONS NO RETRY CHANGES ARE THE REQUEST'S TO HEAR (#1726): each
	// reason in words, never the stale golden's answer its wrapped reason would match, nor no room.
	fits := fmt.Errorf("%w: %w: golden g1 stale, golden g2 past its life", browserctl.ErrNoGoldenFits,
		errors.Join(alloc.ErrGoldenStale, alloc.ErrPastBackendLife))
	if err := startRefusal(fits); !errors.As(err, &r) || errors.Is(err, api.ErrBrowserGoldenStale) ||
		errors.Is(err, api.ErrNoBrowserRoom) || !strings.Contains(r.Reason, "an operator rebuilds") ||
		!strings.Contains(r.Reason, "a shorter lifetime mends") || strings.Contains(r.Reason, "allowed hosts") {
		t.Errorf("a start every golden of which refused for mixed reasons = %v, want a refusal naming each", err)
	}

	// GOLDENS NO HOST CAN RESTORE ANY MORE ARE A REBUILD'S, never no room (#1678); one still beside no
	// room is no room.
	if err := startRefusal(fmt.Errorf("%w: golden g1", alloc.ErrGoldenStale)); !errors.Is(err,
		api.ErrBrowserGoldenStale) || errors.Is(err, api.ErrNoBrowserRoom) || errors.As(err, &r) {
		t.Errorf("a start every golden of which is stale = %v, want ErrBrowserGoldenStale", err)
	}

	if err := startRefusal(fmt.Errorf("%w (%w)", alloc.ErrNoCapacity, alloc.ErrGoldenStale)); !errors.Is(err,
		api.ErrNoBrowserRoom) {
		t.Errorf("a start one golden of which is stale beside no room = %v, want no room", err)
	}

	// NO GOLDEN IS NOT NO ROOM: an operator's to mend, never a wait.
	if err := startRefusal(browserctl.ErrNoGolden); !errors.Is(err, api.ErrNoBrowserGolden) ||
		errors.Is(err, api.ErrNoBrowserRoom) {
		t.Errorf("a start with no golden = %v, want ErrNoBrowserGolden", err)
	}

	// A HOST THAT WILL ENFORCE IT IS STARTING (#2279): its own wait, never the not offered a retry
	// would not change, nor the generic no room it wraps; across goldens as for one.
	starting := fmt.Errorf("%w: %w", alloc.ErrNoCapacity, alloc.ErrBrowserHostStarting)
	for what, err := range map[string]error{
		"one":     starting,
		"goldens": errors.Join(fmt.Errorf("golden g1: %w", starting), fmt.Errorf("golden g2: %w", starting)),
	} {
		if err := startRefusal(err); !errors.Is(err, api.ErrBrowserHostStarting) || errors.Is(err, api.ErrNoBrowserRoom) ||
			errors.Is(err, api.ErrAllowedHostsNotEnforced) {
			t.Errorf("a start (%s) while its host is starting = %v, want ErrBrowserHostStarting", what, err)
		}
	}

	// A DEPLOYMENT ADMITTING NOTHING FOR NOW (#2317), as while it is stopped or started again, is a wait,
	// never the could-not-read its caller would take as an outcome unknown.
	if err := startRefusal(fmt.Errorf("browserctl: %w", alloc.ErrAdmissionSealed)); !errors.Is(err, api.ErrBrowsersSealed) {
		t.Errorf("a start while the deployment is sealed = %v, want ErrBrowsersSealed", err)
	}

	// A QUOTA A LATER GOLDEN MET is still the 429 it is: the wait keeps it beneath.
	exceeded := &application.Exceeded{Which: application.QuotaConcurrentSessions, Limit: 1}
	if err := startRefusal(errors.Join(fmt.Errorf("golden g1: %w", starting), exceeded)); !errors.Is(err,
		api.ErrBrowserHostStarting) {
		t.Errorf("a wait beside a quota = %v, want ErrBrowserHostStarting", err)
	} else if got, ok := errors.AsType[*application.Exceeded](err); !ok || got != exceeded {
		t.Errorf("a wait beside a quota lost the quota's refusal: %v", err)
	}

	notEnforced := fmt.Errorf("browserctl: %w", alloc.ErrAllowedHostsNotEnforced)
	if err := startRefusal(notEnforced); !errors.Is(err, api.ErrAllowedHostsNotEnforced) ||
		errors.Is(err, api.ErrNoBrowserRoom) {
		t.Errorf("a start under a list no node enforces = %v, want ErrAllowedHostsNotEnforced", err)
	}

	// A LIFETIME NO HOST THAT COULD RUN THE SESSION LETS IT LIVE (ADR-057) IS THE REQUEST'S TO MEND,
	// never no room to try again.
	var tooLong *api.BrowserRefusal
	if err := startRefusal(fmt.Errorf("browserctl: %w", alloc.ErrSessionTooLong)); !errors.As(err, &tooLong) ||
		!strings.Contains(tooLong.Reason, "ask for a shorter lifetime") || errors.Is(err, api.ErrNoBrowserRoom) {
		t.Errorf("a start whose lifetime no host lets a session live = %v, want a refusal asking a shorter one", err)
	}

	if err := startRefusal(fmt.Errorf("browserctl: %w", alloc.ErrAllowedHostsConflict)); !errors.Is(err,
		api.ErrAllowedHostsConflict) || errors.As(err, &r) {
		t.Errorf("a start under two lists naming nothing in common = %v, want ErrAllowedHostsConflict", err)
	}

	unreadable := fmt.Errorf("%w: application a1's list", alloc.ErrAllowedHostsUnreadable)
	for name, err := range map[string]error{"a start": startRefusal(unreadable), "a context": contextRefusal(unreadable)} {
		if errors.As(err, &r) || !errors.Is(err, api.ErrAllowedHostsUnreadable) {
			t.Errorf("%s under an unreadable list = %v, want ErrAllowedHostsUnreadable, never the request's fault",
				name, err)
		}
	}
}

// A LIVE VIEW MINT'S REFUSALS ARE THE API'S WORDS: each of the ledger's, and anything
// else as it is, could-not-tell.
func TestALiveViewMintsRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]error{
		alloc.ErrBrowserSessionNotFound:                                                api.ErrNoBrowserSession,
		fmt.Errorf("x: %w", alloc.ErrBrowserSessionEnding):                             api.ErrBrowserSessionEnding,
		fmt.Errorf("x: %w", alloc.ErrTooManyBrowserLiveViews):                          api.ErrTooManyLiveViews,
		fmt.Errorf("x: %w", alloc.ErrBrowserLiveViewsHeld):                             api.ErrLiveViewsHeld,
		fmt.Errorf("x: %w", alloc.ErrBrowserLiveViewOfContext):                         api.ErrLiveViewOfContext,
		alloc.ErrApplicationNotFound:                                                   api.ErrNoApplication,
		fmt.Errorf("%w: application a1", alloc.ErrApplicationRemoved):                  api.ErrNoApplication,
		fmt.Errorf("%w: a live view opens for 30s to 1h0m0s", alloc.ErrBrowserRefused): api.ErrBrowserRefused,
	} {
		if got := mintRefusal(err); !errors.Is(got, want) {
			t.Errorf("mintRefusal(%v) = %v, want %v", err, got, want)
		}
	}

	odd := errors.New("the ledger could not be read")
	if got := mintRefusal(odd); !errors.Is(got, odd) || got.Error() != odd.Error() {
		t.Errorf("mintRefusal of could-not-tell = %v, want it as it is", got)
	}
}

// viewLedgerFake records the live view a mint asked the ledger to keep.
type viewLedgerFake struct {
	asked     alloc.NewBrowserLiveView
	revoked   []string // each as view/application/key
	revokeErr error
}

func (v *viewLedgerFake) MintBrowserLiveView(_ context.Context, n alloc.NewBrowserLiveView) (browser.LiveView, error) {
	v.asked = n

	return browser.LiveView{ID: "v1", SessionID: n.SessionID, Mode: n.Mode}, nil
}

func (v *viewLedgerFake) RevokeBrowserLiveView(_ context.Context, id, applicationID, keyID, _ string,
) (browser.LiveView, error) {
	v.revoked = append(v.revoked, id+"/"+applicationID+"/"+keyID)

	return browser.LiveView{}, v.revokeErr
}

// A REVOKE'S REFUSALS ARE THE API'S WORDS: another application's token is none, and a
// key that no longer stands is no application.
func TestALiveViewRevokesRefusalIsTheAPIsWord(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]error{
		alloc.ErrBrowserLiveViewNotFound: api.ErrNoLiveView,
		alloc.ErrApplicationNotFound:     api.ErrNoApplication,
	} {
		ledger := &viewLedgerFake{revokeErr: err}
		e := &edgeBrowsers{views: ledger}

		if _, got := e.RevokeLiveView(t.Context(), "a1", "k1", "v1", "application"); !errors.Is(got, want) {
			t.Errorf("a revoke the ledger refused with %v = %v, want %v", err, got, want)
		}

		if len(ledger.revoked) != 1 || ledger.revoked[0] != "v1/a1/k1" {
			t.Errorf("the revoke asked the ledger %v, want the view, its application and the caller's key",
				ledger.revoked)
		}
	}
}

// THE TOKEN A MINT ANSWERS IS THE ONE WHOSE HASH IT KEEPS: blv_ and 256 bits, whole.
func TestALiveViewsTokenIsWhatItsHashIsOf(t *testing.T) {
	t.Parallel()

	ledger := &viewLedgerFake{}
	e := &edgeBrowsers{views: ledger}

	minted, err := e.MintLiveView(t.Context(), api.LiveViewMint{ApplicationID: "a1", KeyID: "k1", SessionID: "s1",
		Mode: browser.ViewInput, TTL: browser.DefaultViewTTL})
	if err != nil {
		t.Fatal(err)
	}

	token := minted.Token.Reveal()
	if !strings.HasPrefix(token, webauth.LiveViewTokenPrefix) || len(token) != len(webauth.LiveViewTokenPrefix)+43 ||
		ledger.asked.Hash != webauth.HashOf(token) {
		t.Errorf("the token answered (%d bytes) is not the one whose hash was kept", len(token))
	}
}

// cdpLedgerFake is a ledger of one session, s1 of application app1 on compute c1, whose
// reads a test can turn, and which counts the uses recorded.
type cdpLedgerFake struct {
	// recordsHosts and recordErr are what SessionHostRecordOf answers (#1587).
	recordsHosts bool
	recordErr    error
	mu           sync.Mutex
	session      browser.Session
	unread       bool
	stall        bool
	uses         int
	// hang, when set, holds a read until it is closed, whatever its context says; then the
	// read fails, or with lateRunning answers the session running.
	hang        chan struct{}
	lateRunning bool
	// held is how many reads hang holds now, and mostHeld the most it held at once (#2176).
	held, mostHeld int
	// useHang, when set, holds a use's record until it is closed, whatever its context says.
	useHang chan struct{}
	// onUse runs, under the fake's lock, as each use is recorded.
	onUse func(*cdpLedgerFake)
	// views are the live views' tokens by their hash, and keys the keys that minted
	// them, by id.
	views map[string]browser.LiveView
	keys  map[string]alloc.ApplicationKey
	// keyReads counts the keys read, and onKey runs, under the lock, as each is read.
	keyReads int
	onKey    func(read int)
	// openAnswer, when set, is a view's last admission's scripted answer; opens is what
	// each admission was asked, and opened counts those admitted with no script. marked is
	// each view whose open was recorded, by its application and id.
	openAnswer func(ctx context.Context) (browser.Session, error)
	opens      []openAsked
	opened     int
	marked     [][2]string
	markErr    error
	// stands, when set, answers whether an open view stands, asked of a stream already open; stood is
	// what each was asked.
	stands func() (browser.Session, error)
	stood  []openAsked
}

// BrowserViewStands answers as scripted, or the session.
func (l *cdpLedgerFake) BrowserViewStands(_ context.Context, applicationID, id, sessionID, computeID string,
) (browser.Session, error) {
	l.mu.Lock()
	l.stood = append(l.stood, openAsked{applicationID: applicationID, viewID: id, sessionID: sessionID,
		computeID: computeID})
	script, session := l.stands, l.session
	l.mu.Unlock()

	if script != nil {
		return script()
	}

	return session, nil
}

// BrowserSessionEmbedOrigins answers the one session's application as embedded nowhere.
func (l *cdpLedgerFake) BrowserSessionEmbedOrigins(context.Context, string) ([]string, error) {
	return []string{}, nil
}

func (l *cdpLedgerFake) BrowserLiveViewByHash(_ context.Context, hash string) (browser.LiveView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	v, ok := l.views[hash]
	if !ok {
		return browser.LiveView{}, alloc.ErrBrowserLiveViewNotFound
	}

	return v, nil
}

func (l *cdpLedgerFake) BrowserLiveView(_ context.Context, id string) (browser.LiveView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for hash := range l.views {
		if v := l.views[hash]; v.ID == id {
			return v, nil
		}
	}

	return browser.LiveView{}, alloc.ErrBrowserLiveViewNotFound
}

func (l *cdpLedgerFake) BrowserLiveViewsByID(_ context.Context, ids []string) ([]browser.LiveView, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	var out []browser.LiveView

	for hash := range l.views {
		if v := l.views[hash]; slices.Contains(ids, v.ID) {
			out = append(out, v)
		}
	}

	return out, nil
}

func (l *cdpLedgerFake) BrowserLiveViewsRevokedSince(context.Context, time.Time, string, int,
) ([]alloc.EndedBrowserLiveView, error) {
	return nil, nil
}

func (l *cdpLedgerFake) ApplicationKey(_ context.Context, id string) (alloc.ApplicationKey, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.keyReads++
	if l.onKey != nil {
		l.onKey(l.keyReads)
	}

	k, ok := l.keys[id]
	if !ok {
		return alloc.ApplicationKey{}, alloc.ErrApplicationKeyNotFound
	}

	return k, nil
}

// openAsked is what the edge asked of a view's last admission.
type openAsked struct {
	applicationID, viewID, sessionID, computeID string
}

// AdmitBrowserView answers a view's last admission as the test scripted it, judging
// nothing: what the ledger admits is alloc.AdmitBrowserView's, whose own tests hold it
// against a real ledger, and what the edge does with each answer is what these test. It
// records what was asked; with no script it admits, answering the session, and counts the
// open.
func (l *cdpLedgerFake) AdmitBrowserView(ctx context.Context, applicationID, id, sessionID, computeID string,
) (browser.Session, error) {
	l.mu.Lock()
	l.opens = append(l.opens, openAsked{applicationID: applicationID, viewID: id, sessionID: sessionID,
		computeID: computeID})
	script, session := l.openAnswer, l.session
	l.mu.Unlock()

	if script != nil {
		return script(ctx)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.opened++

	return session, nil
}

// MarkBrowserViewOpened records that the edge recorded a view's open.
func (l *cdpLedgerFake) MarkBrowserViewOpened(_ context.Context, applicationID, id, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.marked = append(l.marked, [2]string{applicationID, id})

	return l.markErr
}

// SessionHostRecordOf answers that the session records its hosts where the fake says so, or
// fails where it says that.
func (l *cdpLedgerFake) SessionHostRecordOf(context.Context, string) (alloc.SessionHostRecord, bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return alloc.SessionHostRecord{}, l.recordsHosts, l.recordErr
}

func newCDPLedger() *cdpLedgerFake {
	return &cdpLedgerFake{session: browser.Session{ID: "s1", ApplicationID: "app1", ComputeID: "c1",
		State: browser.StateRunning}}
}

func (l *cdpLedgerFake) BrowserSession(ctx context.Context, id string) (browser.Session, error) {
	l.mu.Lock()
	stall, hang, lateRunning, session := l.stall, l.hang, l.lateRunning, l.session
	l.mu.Unlock()

	// A READ THAT WAITS ON SOMETHING NO CONTEXT REACHES.
	if hang != nil {
		l.mu.Lock()
		l.held++
		l.mostHeld = max(l.mostHeld, l.held)
		l.mu.Unlock()

		<-hang

		l.mu.Lock()
		l.held--
		l.mu.Unlock()

		if lateRunning {
			return session, nil
		}

		return browser.Session{}, errors.New("the ledger answered late")
	}

	// A LEDGER THAT DOES NOT ANSWER, until its caller stops waiting.
	if stall {
		<-ctx.Done()

		return browser.Session{}, ctx.Err()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	switch {
	case l.unread:
		return browser.Session{}, errors.New("the ledger could not be read")
	case id != l.session.ID:
		return browser.Session{}, alloc.ErrBrowserSessionNotFound
	}

	return l.session, nil
}

func (l *cdpLedgerFake) WorkspaceCompute(_ context.Context, id string) (workspace.Compute, error) {
	return workspace.Compute{ID: id, Node: "n1"}, nil
}

func (l *cdpLedgerFake) RecordBrowserActivity(context.Context, string, time.Time) error {
	l.mu.Lock()
	useHang := l.useHang
	l.mu.Unlock()

	// A WRITE THAT WAITS ON SOMETHING NO CONTEXT REACHES.
	if useHang != nil {
		<-useHang
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.onUse != nil {
		l.onUse(l)
	}

	l.uses++

	return nil
}

func (l *cdpLedgerFake) edit(f func(*cdpLedgerFake)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	f(l)
}

// resettableStream is a relay stream that says whether it was reset, and how, or closed.
type resettableStream struct {
	io.ReadWriteCloser

	mu     sync.Mutex
	resets []byte
	closed bool
	// sent is what was written to it.
	sent []byte
	// through has it carry what is written to its far end as well, and end with its reset.
	through bool
}

func (r *resettableStream) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.sent = append(r.sent, p...)
	r.mu.Unlock()

	if r.through {
		return r.ReadWriteCloser.Write(p)
	}

	return len(p), nil
}

func (r *resettableStream) Reset(code byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.resets = append(r.resets, code)

	if r.through {
		_ = r.ReadWriteCloser.Close()
	}
}

func (r *resettableStream) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true

	return nil
}

// cdpStreamsFake opens resettable streams, or answers err, and runs during before it
// answers: what happens while a stream opens.
type cdpStreamsFake struct {
	mu      sync.Mutex
	err     error
	during  func()
	streams []*resettableStream
	kinds   []nodeapi.StreamKind
	holds   []bool
	// engine, when set, is handed the far end of each stream.
	engine func(net.Conn)
}

func (s *cdpStreamsFake) OpenNodeStream(_ context.Context, _ string, open nodeapi.StreamOpen,
) (io.ReadWriteCloser, error) {
	s.mu.Lock()
	s.kinds = append(s.kinds, open.Kind)
	s.holds = append(s.holds, open.Hold)
	s.mu.Unlock()

	if s.during != nil {
		s.during()
	}

	if s.err != nil {
		return nil, s.err
	}

	near, far := net.Pipe()
	if s.engine != nil {
		go s.engine(far)
	}

	st := &resettableStream{ReadWriteCloser: near, through: s.engine != nil}

	s.mu.Lock()
	s.streams = append(s.streams, st)
	s.mu.Unlock()

	return st, nil
}

func applicationGrant(app string) *webauth.Grant {
	return &webauth.Grant{Principal: webauth.Principal{Kind: webauth.KindApplication, ApplicationID: app}}
}

// WHAT CHANGED WHILE A CDP STREAM OPENED, OR WHILE ITS USE WAS RECORDED, ADMITS NO
// STREAM: the session is read last before the stream is handed over, answered as the
// first read answers, and the stream is reset as lost, so nothing queued reaches the
// browser.
func TestWhatChangedWhileACDPStreamOpenedAdmitsNoStream(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		change func(*cdpLedgerFake)
		want   *api.Refusal
	}{
		"released":          {func(l *cdpLedgerFake) { l.session.State = browser.StateReleasing }, refuseCDPNotRunning},
		"moved":             {func(l *cdpLedgerFake) { l.session.ComputeID = "c2" }, refuseCDPNotRunning},
		"another's":         {func(l *cdpLedgerFake) { l.session.ApplicationID = "app2" }, refuseCDPNotFound},
		"gone":              {func(l *cdpLedgerFake) { l.session.ID = "s9" }, refuseCDPNotFound},
		"could not be read": {func(l *cdpLedgerFake) { l.unread = true }, refuseCDPUnread},
	} {
		for _, when := range []string{"while it opened", "while its use was recorded"} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()

				l := newCDPLedger()
				streams := &cdpStreamsFake{}

				if when == "while it opened" {
					streams.during = func() { l.edit(tc.change) }
				} else {
					l.onUse = func(l *cdpLedgerFake) {
						tc.change(l)
						l.onUse = nil
					}
				}

				e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
					log: slog.New(slog.DiscardHandler)}

				st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
				if st != nil || refused != tc.want {
					t.Fatalf("a stream opened as its session changed = %v, %v; want %v", st, refused, tc.want)
				}

				streams.mu.Lock()
				defer streams.mu.Unlock()

				if len(streams.streams) != 1 {
					t.Fatalf("%d streams were opened", len(streams.streams))
				}

				got := streams.streams[0]
				if len(got.resets) != 1 || got.resets[0] != mux.ResetLost || got.closed {
					t.Errorf("the stream was reset %v and closed %v, want reset as lost and never closed",
						got.resets, got.closed)
				}
			})
		}
	}
}

// ANOTHER APPLICATION'S SESSION IS ONE THAT DOES NOT EXIST, and nothing is opened for it.
func TestAnotherApplicationsCDPIsNotFound(t *testing.T) {
	t.Parallel()

	l := newCDPLedger()
	streams := &cdpStreamsFake{}
	e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
		log: slog.New(slog.DiscardHandler)}

	if _, refused := e.OpenCDP(t.Context(), applicationGrant("app2"), "s1"); refused != refuseCDPNotFound {
		t.Errorf("another application's session answered %v, want not found", refused)
	}

	if len(streams.streams) != 0 {
		t.Errorf("%d streams were opened for another application's session", len(streams.streams))
	}
}

// A KEEP-ALIVE'S SESSION IS BILLET'S (#1032): no CDP stream of it opens, whatever the key
// carries, and nothing is opened on its node.
func TestAKeepAlivesSessionOpensNoCDP(t *testing.T) {
	t.Parallel()

	l := newCDPLedger()
	l.session.KeepAliveRun = "r1"
	l.session.ContextID = "ctx1"
	streams := &cdpStreamsFake{}
	e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
		log: slog.New(slog.DiscardHandler)}

	g := applicationGrant("app1")
	g.Scopes = append(g.Scopes, webauth.ScopeBrowserContexts)

	if _, refused := e.OpenCDP(t.Context(), g, "s1"); refused != api.RefuseKeepAliveSession {
		t.Errorf("a keep-alive's session answered %v, want refused as billet's", refused)
	}

	if len(streams.streams) != 0 {
		t.Errorf("%d streams were opened for a keep-alive's session", len(streams.streams))
	}
}

// A NODE THAT HOLDS NO SUCH INSTANCE SAYS THE SESSION IS NOT RUNNING; one that cannot yet
// prove its guest runs is could-not-tell, asked again.
func TestANodesCDPRefusalsAreBilletsWords(t *testing.T) {
	t.Parallel()

	for err, want := range map[error]*api.Refusal{
		nodeplane.ErrStreamNotFound:   refuseCDPNotRunning,
		nodeplane.ErrStreamNotRunning: refuseCDPUnreached,
		errors.New("no channel"):      refuseCDPUnreached,
	} {
		e := &edgeBrowserCDP{a: newCDPLedger(), plane: &cdpStreamsFake{err: err}, base: t.Context(),
			every: time.Minute, log: slog.New(slog.DiscardHandler)}

		if _, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1"); refused != want {
			t.Errorf("a node's %v answered %v, want %v", err, refused, want)
		}
	}
}

// AN OPEN STREAM'S SESSION THAT CANNOT BE READ ENDS IT after cdpUnreadPasses reads in a
// row, and not before, whether each read fails or the ledger does not answer it; while it
// reads, the stream's use is recorded each time.
func TestACDPStreamWhoseSessionCannotBeReadEnds(t *testing.T) {
	t.Parallel()

	for name, unread := range map[string]func(*cdpLedgerFake){
		"failed":     func(l *cdpLedgerFake) { l.unread = true },
		"unanswered": func(l *cdpLedgerFake) { l.stall = true },
		"held":       func(l *cdpLedgerFake) { l.hang = make(chan struct{}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				l := newCDPLedger()
				e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
					log: slog.New(slog.DiscardHandler)}

				st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
				if refused != nil {
					t.Fatalf("OpenCDP: %v", refused)
				}
				defer st.End()

				// A HELD READ IS LET GO AS THE TEST ENDS, so the bubble's goroutines can.
				defer l.edit(func(l *cdpLedgerFake) {
					if l.hang != nil {
						close(l.hang)
						l.hang = nil
					}
				})

				time.Sleep(2*cdpRecheck + time.Second)
				synctest.Wait()

				l.edit(func(l *cdpLedgerFake) {
					if l.uses != 3 {
						t.Errorf("a stream open for two rechecks recorded %d uses, want its opening's and two", l.uses)
					}

					unread(l)
				})

				// EACH PASS COUNTS ONCE ITS READ ENDS, at most cdpLedgerWait after its tick.
				time.Sleep((cdpUnreadPasses-1)*cdpRecheck + cdpLedgerWait)
				synctest.Wait()

				if st.Life.Err() != nil {
					t.Fatalf("a stream ended after %d unread passes, before %d", cdpUnreadPasses-1, cdpUnreadPasses)
				}

				time.Sleep(cdpRecheck)
				synctest.Wait()

				if st.Life.Err() == nil {
					t.Errorf("a stream whose session went unread %d times in a row is still open", cdpUnreadPasses)
				}
			})
		})
	}
}

// A STREAM WHOSE SESSION IS NEVER READ AGAIN ENDS at its first expiry, counted from its
// opening: cdpUnreadPasses rechecks and a read's bound.
func TestACDPStreamNeverReadAgainEndsAtItsFirstExpiry(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		defer close(hang)

		l.edit(func(l *cdpLedgerFake) { l.hang = hang })

		expiry := cdpUnreadPasses*cdpRecheck + cdpLedgerWait

		time.Sleep(expiry - time.Second)
		synctest.Wait()

		if st.Life.Err() != nil {
			t.Fatal("a stream ended before its first expiry")
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a stream never read again is still open past its first expiry")
		}
	})
}

// A READ THAT ANSWERS RUNNING PAST ITS BOUND RENEWS NOTHING: the session may have been
// released while it was read, so the stream still ends at its first expiry.
func TestALateRunningReadRenewsNothing(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) { l.hang, l.lateRunning = hang, true })

		// THE FIRST RECHECK'S READ IS HELD PAST ITS BOUND, then answers running.
		time.Sleep(cdpRecheck + 2*cdpLedgerWait)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) { l.hang = nil })
		close(hang)
		synctest.Wait()

		// NOT ENDED BY IT EITHER: a late running is no word at all.
		if st.Life.Err() != nil {
			t.Fatal("a read that answered running late ended a stream still running")
		}

		// EVERY LATER READ FAILS, so only that late answer could have renewed it.
		l.edit(func(l *cdpLedgerFake) { l.unread = true })

		time.Sleep(cdpUnreadPasses*cdpRecheck + cdpLedgerWait - (cdpRecheck + 2*cdpLedgerWait) + time.Second)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a read that answered running past its bound renewed the stream")
		}
	})
}

// A READ THAT ANSWERS THE SESSION RELEASED ENDS THE STREAM HOWEVER LATE IT ANSWERS.
func TestALateReleasedReadEndsTheStream(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: cdpRecheck,
			log: slog.New(slog.DiscardHandler)}

		st, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1")
		if refused != nil {
			t.Fatalf("OpenCDP: %v", refused)
		}
		defer st.End()

		hang := make(chan struct{})
		l.edit(func(l *cdpLedgerFake) {
			l.hang, l.lateRunning = hang, true
			l.session.State = browser.StateReleasing
		})

		time.Sleep(cdpRecheck + 2*cdpLedgerWait)
		synctest.Wait()

		l.edit(func(l *cdpLedgerFake) { l.hang = nil })
		close(hang)
		synctest.Wait()

		if st.Life.Err() == nil {
			t.Error("a read that answered the session releasing, late, left its stream open")
		}
	})
}

// A STREAM IN USE KEEPS ITS SESSION FROM EVER BEING IDLE: its use is recorded at least
// three times within the shortest idle timeout a session may have.
func TestACDPStreamIsRecheckedWithinTheShortestIdleTimeout(t *testing.T) {
	t.Parallel()

	if 3*cdpRecheck > config.MinBrowserTimeout {
		t.Errorf("a stream's use is recorded every %s, too seldom for an idle timeout of %s", cdpRecheck,
			config.MinBrowserTimeout)
	}
}

// viewLedger is a ledger of one running session, s1 of app1, with a token of each mode
// of it minted by k1, which stands, and the tokens a test turns.
func viewLedger() *cdpLedgerFake {
	l := newCDPLedger()
	soon := time.Now().Add(time.Hour)

	l.views = map[string]browser.LiveView{
		"h-view":  {ID: "v1", SessionID: "s1", ApplicationID: "app1", KeyID: "k1", Mode: browser.ViewWatch, ExpiresAt: soon},
		"h-input": {ID: "v2", SessionID: "s1", ApplicationID: "app1", KeyID: "k1", Mode: browser.ViewInput, ExpiresAt: soon},
	}
	l.keys = map[string]alloc.ApplicationKey{
		"k1": {ID: "k1", ApplicationID: "app1", CreatedAt: time.Now().Add(-time.Hour)},
	}

	return l
}

// A VIEW SAYS WHETHER ITS SESSION RECORDS ITS HOSTS, AS THE LEDGER SAYS, AND SAYS IT RECORDS
// WHERE THE LEDGER COULD NOT TELL (#1587): a disclosure that could not be told is made.
func TestAViewSaysWhetherItsSessionRecordsItsHosts(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		records bool
		err     error
		want    bool
	}{
		"recording":     {true, nil, true},
		"not recording": {false, nil, false},
		"unread":        {false, errors.New("ledger busy"), true},
	} {
		l := viewLedger()
		l.recordsHosts, l.recordErr = c.records, c.err
		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		ref, refused := e.ResolveView(t.Context(), "s1", "h-view")
		if refused != nil {
			t.Fatalf("%s: ResolveView: %v", name, refused)
		}

		st, refused := e.OpenView(t.Context(), ref)
		if refused != nil {
			t.Fatalf("%s: OpenView: %v", name, refused)
		}

		if st.RecordsHosts != c.want {
			t.Errorf("%s: the view says records %t, want %t", name, st.RecordsHosts, c.want)
		}

		st.End()
	}
}

// A LIVE VIEW'S TOKEN OPENS ITS SESSION'S VIEW, on the engine's port its mode names, held
// to the key that minted it.
func TestALiveViewsTokenOpensItsModesStream(t *testing.T) {
	t.Parallel()

	for hash, want := range map[string]nodeapi.StreamKind{
		"h-view": nodeapi.StreamBrowserView, "h-input": nodeapi.StreamBrowserInput,
	} {
		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: viewLedger(), plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		ref, refused := e.ResolveView(t.Context(), "s1", hash)
		if refused != nil {
			t.Fatalf("%s: ResolveView: %v", hash, refused)
		}

		st, refused := e.OpenView(t.Context(), ref)
		if refused != nil {
			t.Fatalf("%s: OpenView: %v", hash, refused)
		}

		l, ok := e.a.(*cdpLedgerFake)
		if !ok || l.opened != 1 || len(l.opens) != 1 || l.opens[0] != (openAsked{applicationID: "app1",
			viewID: ref.ViewID, sessionID: "s1", computeID: "c1"}) {
			t.Errorf("%s: the open's admission was asked %+v", hash, l.opens)
		}

		// ITS OPEN IS RECORDED ONLY BY THE STREAM'S OPENED, which the edge calls once it
		// upgraded the viewer, of the token's own application and id.
		if len(l.marked) != 0 {
			t.Errorf("%s: an admission recorded the open before the edge upgraded: %v", hash, l.marked)
		}

		if st.Opened == nil {
			t.Fatalf("%s: the view's stream records no open", hash)
		}

		if err := st.Opened(t.Context()); err != nil || len(l.marked) != 1 ||
			l.marked[0] != [2]string{"app1", ref.ViewID} {
			t.Errorf("%s: Opened recorded %v, %v", hash, l.marked, err)
		}

		st.End()

		if len(streams.kinds) != 1 || streams.kinds[0] != want || ref.KeyID != "k1" || ref.ApplicationID != "app1" ||
			ref.ViewID == "" || ref.Input != (want == nodeapi.StreamBrowserInput) {
			t.Errorf("%s opened %v as %+v, want %s", hash, streams.kinds, ref, want)
		}
	}
}

// A VIEW OF INPUT'S OPEN ASKS FOR THE HOLD BEFORE THE VIEW IS JUDGED (#2500, #2506), and no other view's
// does; the edge writes no hold of its own, which its engine would take for the view's admission.
func TestAnInputStreamIsHeldBeforeItsViewIsAdmitted(t *testing.T) {
	t.Parallel()

	for hash, want := range map[string]bool{"h-view": false, "h-input": true} {
		l := viewLedger()
		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		ref, refused := e.ResolveView(t.Context(), "s1", hash)
		if refused != nil {
			t.Fatalf("%s: ResolveView: %v", hash, refused)
		}

		asked := false
		l.openAnswer = func(context.Context) (browser.Session, error) {
			asked = true

			if !slices.Equal(streams.holds, []bool{want}) {
				t.Errorf("%s: as the view was judged the opens asked for the hold %v, want %t once", hash, streams.holds, want)
			}

			return browser.Session{}, alloc.ErrBrowserLiveViewNotFound
		}

		if st, refused := e.OpenView(t.Context(), ref); st != nil || refused != refuseViewNotFound || !asked {
			t.Errorf("%s: OpenView = %+v, %v (judged: %t)", hash, st, refused, asked)
		}

		if got := string(streams.streams[0].sent); got != "" {
			t.Errorf("%s: the edge sent the engine %q itself, want nothing", hash, got)
		}
	}
}

// EVERY TOKEN THAT MAY NOT OPEN THE VIEW IS REFUSED ALIKE, and opens nothing: none, one of
// another session, one expired, one revoked, and one whose key was revoked, is another
// application's, or is gone.
func TestATokenThatMayNotOpenTheViewIsRefusedAlike(t *testing.T) {
	t.Parallel()

	for name, turn := range map[string]func(*cdpLedgerFake){
		"never minted":      func(l *cdpLedgerFake) { delete(l.views, "h-view") },
		"another session":   func(l *cdpLedgerFake) { v := l.views["h-view"]; v.SessionID = "s2"; l.views["h-view"] = v },
		"expired":           func(l *cdpLedgerFake) { v := l.views["h-view"]; v.ExpiresAt = time.Now(); l.views["h-view"] = v },
		"revoked":           func(l *cdpLedgerFake) { v := l.views["h-view"]; v.RevokedAt = time.Now(); l.views["h-view"] = v },
		"its key revoked":   func(l *cdpLedgerFake) { k := l.keys["k1"]; k.RevokedAt = time.Now(); l.keys["k1"] = k },
		"its key another's": func(l *cdpLedgerFake) { k := l.keys["k1"]; k.ApplicationID = "app2"; l.keys["k1"] = k },
		"its key gone":      func(l *cdpLedgerFake) { delete(l.keys, "k1") },
		"a mode unknown":    func(l *cdpLedgerFake) { v := l.views["h-view"]; v.Mode = "drive"; l.views["h-view"] = v },
	} {
		l := viewLedger()
		turn(l)

		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		if _, refused := e.ResolveView(t.Context(), "s1", "h-view"); refused != refuseViewNotFound {
			t.Errorf("%s: ResolveView = %v; want no such live view", name, refused)
		}

		if len(streams.kinds) != 0 {
			t.Errorf("%s: a stream was opened", name)
		}
	}
}

// A VIEW ITS LAST ADMISSION REFUSES OPENS NONE, its stream reset as lost and never
// closed: the ledger's refusal of the token or its key is no such live view, a session
// not running on the stream's compute is not running, and a ledger that did not answer
// (a transaction whose context ended within it among them) could not be read. What the
// ledger refuses is alloc.AdmitBrowserView's, held by its own tests against a real ledger.
func TestAViewItsLastAdmissionRefusesOpensNone(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		err  error
		want *api.Refusal
	}{
		"the token or its key refused": {alloc.ErrBrowserLiveViewNotFound, refuseViewNotFound},
		"the session not running":      {alloc.ErrBrowserViewNotRunning, refuseCDPNotRunning},
		"a golden that takes passkeys": {alloc.ErrPasskeysNotRefused, edge.ErrViewPasskeys},
		"the ledger not answering":     {context.DeadlineExceeded, refuseCDPUnread},
	} {
		l := viewLedger()
		l.openAnswer = func(context.Context) (browser.Session, error) { return browser.Session{}, c.err }

		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		ref, refused := e.ResolveView(t.Context(), "s1", "h-input")
		if refused != nil {
			t.Fatalf("%s: ResolveView: %v", name, refused)
		}

		if st, refused := e.OpenView(t.Context(), ref); st != nil || refused != c.want {
			t.Errorf("%s: a view its last admission refused = %v, %v", name, st, refused)

			continue
		}

		streams.mu.Lock()
		got := streams.streams[0]
		streams.mu.Unlock()

		if len(got.resets) != 1 || got.resets[0] != mux.ResetLost || got.closed {
			t.Errorf("%s: the stream was reset %v and closed %v, want reset as lost", name, got.resets, got.closed)
		}
	}
}

// A VIEW OPEN STAYS WHILE ITS TOKEN IS NOT REVOKED, expired or not.
func TestAnOpenViewStandsUntilItsTokenIsRevoked(t *testing.T) {
	t.Parallel()

	l := viewLedger()
	l.edit(func(l *cdpLedgerFake) {
		v := l.views["h-view"]
		v.ExpiresAt = time.Now().Add(-time.Hour)
		l.views["h-view"] = v

		v = l.views["h-input"]
		v.RevokedAt = time.Now()
		l.views["h-input"] = v
	})

	e := &edgeBrowserCDP{a: l, base: t.Context(), every: time.Minute, log: slog.New(slog.DiscardHandler)}

	got, err := e.ViewsStanding(t.Context(), []string{"v1", "v2", "v3"}, time.Now())
	if err != nil || len(got) != 2 || !got["v1"] || got["v2"] {
		t.Errorf("ViewsStanding = %v (%v), want the expired one standing and the revoked one not", got, err)
	}
}

// A TOKEN'S VIEW CARRIES ITS OWN TIME AND ITS KEY'S, which the edge holds it to.
func TestAResolvedViewCarriesItsTimes(t *testing.T) {
	t.Parallel()

	l := viewLedger()
	keyExpires := time.Now().Add(30 * time.Minute)
	l.edit(func(l *cdpLedgerFake) { k := l.keys["k1"]; k.ExpiresAt = keyExpires; l.keys["k1"] = k })

	e := &edgeBrowserCDP{a: l, base: t.Context(), every: time.Minute, log: slog.New(slog.DiscardHandler)}

	ref, refused := e.ResolveView(t.Context(), "s1", "h-view")
	if refused != nil {
		t.Fatalf("ResolveView: %v", refused)
	}

	if !ref.OpensUntil.Equal(l.views["h-view"].ExpiresAt) || !ref.KeyExpiresAt.Equal(keyExpires) {
		t.Errorf("the view resolved as %+v", ref)
	}
}

// A TOKEN ALREADY EXPIRED IS REFUSED BEFORE ITS KEY IS READ, as another session's is: its
// refusal waits on nothing its session decides.
func TestATokenAlreadyExpiredIsRefusedBeforeItsKeyIsRead(t *testing.T) {
	t.Parallel()

	l := viewLedger()
	l.edit(func(l *cdpLedgerFake) {
		v := l.views["h-view"]
		v.ExpiresAt = time.Now().Add(-time.Second)
		l.views["h-view"] = v
	})

	e := &edgeBrowserCDP{a: l, base: t.Context(), every: time.Minute, log: slog.New(slog.DiscardHandler)}

	if _, refused := e.ResolveView(t.Context(), "s1", "h-view"); refused != refuseViewNotFound {
		t.Fatalf("an expired token resolved with %v", refused)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.keyReads != 0 {
		t.Errorf("an expired token's key was read %d times", l.keyReads)
	}
}

// A LAST ADMISSION THAT ANSWERS PAST THE OPEN'S BOUND ADMITS NO VIEW, however it
// answered, and the stream is reset: one that failed with its context, and one that
// admitted, but only once the bound had passed.
func TestALastAdmissionPastTheOpensBoundAdmitsNone(t *testing.T) {
	t.Parallel()

	for name, admits := range map[string]bool{"failed with its context": false, "admitted late": true} {
		l := viewLedger()
		session := l.session
		l.openAnswer = func(ctx context.Context) (browser.Session, error) {
			// HELD UNTIL THE OPEN'S BOUND ENDS IT, or failed here if nothing bounds it.
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
				t.Error("the last admission was not bounded by the open's wait")
			}

			if admits {
				return session, nil
			}

			return browser.Session{}, ctx.Err()
		}

		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			openWait: 100 * time.Millisecond, log: slog.New(slog.DiscardHandler)}

		ref, refused := e.ResolveView(t.Context(), "s1", "h-input")
		if refused != nil {
			t.Fatalf("%s: ResolveView: %v", name, refused)
		}

		if st, refused := e.OpenView(t.Context(), ref); st != nil || refused != refuseCDPUnread {
			t.Fatalf("%s: a view whose last admission answered late = %v, %v", name, st, refused)
		}

		streams.mu.Lock()
		got := streams.streams[0]
		streams.mu.Unlock()

		if len(got.resets) != 1 || got.resets[0] != mux.ResetLost {
			t.Errorf("%s: the stream was reset %v, want reset as lost", name, got.resets)
		}

		if len(l.opens) != 1 || len(l.marked) != 0 {
			t.Errorf("%s: asked %d admissions and recorded %v", name, len(l.opens), l.marked)
		}
	}
}

// CDP TO A SESSION OF A CONTEXT NEEDS browser:contexts: the browser holds the context's
// sign-in, which CDP reads and writes whole. A key of the same application without it is
// refused before any stream opens, and one with it opens the stream.
func TestCDPToAContextsSessionNeedsTheContextsScope(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		l := newCDPLedger()
		l.session.ContextID = "ctx1"
		streams := &cdpStreamsFake{}
		e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		if _, refused := e.OpenCDP(t.Context(), applicationGrant("app1"), "s1"); refused != refuseCDPOfContext {
			t.Errorf("a key without browser:contexts answered %v, want refuseCDPOfContext", refused)
		}

		if len(streams.streams) != 0 {
			t.Fatalf("%d streams were opened for a key without browser:contexts", len(streams.streams))
		}

		g := webauth.NewApplicationGrant(t.Context(), webauth.Principal{Kind: webauth.KindApplication,
			ApplicationID: "app1"}, []string{webauth.ScopeBrowserSessions, webauth.ScopeBrowserContexts}, time.Time{})
		defer g.End()

		st, refused := e.OpenCDP(t.Context(), g, "s1")
		if refused != nil {
			t.Fatalf("a key with browser:contexts answered %v", refused)
		}

		st.End()
	})
}

// A MINT CARRIES ITS KEY'S browser:contexts TO THE LEDGER, which refuses a view of a
// context's session without it: the edge neither drops it nor grants it.
func TestALiveViewsMintCarriesItsKeysContextsScope(t *testing.T) {
	t.Parallel()

	for _, contexts := range []bool{false, true} {
		ledger := &viewLedgerFake{}
		e := &edgeBrowsers{views: ledger}

		if _, err := e.MintLiveView(t.Context(), api.LiveViewMint{ApplicationID: "a1", KeyID: "k1", SessionID: "s1",
			Mode: browser.ViewInput, TTL: browser.DefaultViewTTL, Contexts: contexts}); err != nil {
			t.Fatalf("MintLiveView: %v", err)
		}

		if ledger.asked.Contexts != contexts {
			t.Errorf("a mint by a key whose browser:contexts is %t asked the ledger %t", contexts, ledger.asked.Contexts)
		}
	}
}

// A VIEW'S OPEN RECORD REFUSED IS SAID IN THE EDGE'S WORDS: a token, a key or an
// application ended is the view's end, a session not running is its stop, and anything
// else is the ledger's own error.
func TestAViewsOpenRecordRefusedIsSaidInTheEdgesWords(t *testing.T) {
	t.Parallel()

	other := errors.New("the ledger did not answer")

	for refused, want := range map[error]error{
		alloc.ErrBrowserLiveViewNotFound: edge.ErrViewEnded,
		alloc.ErrBrowserViewNotRunning:   edge.ErrViewMoved,
		other:                            other,
	} {
		l := viewLedger()
		l.markErr = refused

		e := &edgeBrowserCDP{a: l, plane: &cdpStreamsFake{}, base: t.Context(), every: time.Minute,
			log: slog.New(slog.DiscardHandler)}

		ref, rr := e.ResolveView(t.Context(), "s1", "h-view")
		if rr != nil {
			t.Fatalf("ResolveView: %v", rr)
		}

		st, rr := e.OpenView(t.Context(), ref)
		if rr != nil {
			t.Fatalf("OpenView: %v", rr)
		}

		if err := st.Opened(t.Context()); !errors.Is(err, want) {
			t.Errorf("a record refused with %v answered %v, want %v", refused, err, want)
		}

		st.End()
	}
}

// A VIEW OF A SESSION STILL STARTING IS ONE TO WAIT FOR, NOT A REFUSAL (#2453), and opens no
// stream; CDP to it is refused in words of its own, and one asked to end is not starting.
func TestAViewOfAStartingSessionWaits(t *testing.T) {
	t.Parallel()

	l := viewLedger()
	l.session.State = browser.StateStarting
	l.recordsHosts = true
	l.openAnswer = func(context.Context) (browser.Session, error) {
		return browser.Session{}, fmt.Errorf("%w: session s1 is starting", alloc.ErrBrowserViewNotRunning)
	}

	streams := &cdpStreamsFake{}
	e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
		log: slog.New(slog.DiscardHandler)}

	ref, refused := e.ResolveView(t.Context(), "s1", "h-view")
	if refused != nil {
		t.Fatalf("ResolveView: %v", refused)
	}

	st, refused := e.OpenView(t.Context(), ref)
	if refused != nil || !st.Starting || !st.RecordsHosts || st.Stream != nil {
		t.Fatalf("a starting session's view = %+v, %v; want one to wait for, saying it records", st, refused)
	}

	if _, refused := e.openStream(t.Context(), "app1", "s1", nodeapi.StreamBrowserCDP, true, e.sessionNow("s1")); refused != refuseCDPStarting {
		t.Errorf("CDP to a starting session answered %v", refused)
	}

	// ITS TOKEN AND KEY ARE JUDGED EACH TIME IT IS ASKED: one revoked waits no longer, and one
	// that could not be read is not known to stand.
	for err, want := range map[error]*api.Refusal{
		alloc.ErrBrowserLiveViewNotFound: refuseViewNotFound,
		context.DeadlineExceeded:         refuseCDPUnread,
	} {
		l.openAnswer = func(context.Context) (browser.Session, error) { return browser.Session{}, err }

		if st, refused := e.OpenView(t.Context(), ref); st != nil || refused != want {
			t.Errorf("a wait whose token answered %v = %+v, %v; want %v", err, st, refused, want)
		}
	}

	l.session.Request = browser.RequestRelease

	if st, refused := e.OpenView(t.Context(), ref); st != nil || refused != refuseCDPNotRunning {
		t.Errorf("a starting session asked to end = %+v, %v; want not running", st, refused)
	}

	if len(streams.kinds) != 0 {
		t.Errorf("%d streams were opened", len(streams.kinds))
	}

	// ITS END IS THE LEDGER'S WORD, and only its own application's.
	for state, want := range map[browser.State]bool{browser.StateStarting: false, browser.StateRunning: false,
		browser.StateReleasing: false, browser.StateReleased: true, browser.StateFailed: true} {
		l.session.State = state

		if over, err := e.ViewedSessionEnded(t.Context(), ref); err != nil || over != want {
			t.Errorf("a %s session is over = %t, %v; want %t", state, over, err, want)
		}
	}

	l.session.State = browser.StateFailed

	if over, err := e.ViewedSessionEnded(t.Context(), edge.ViewRef{SessionID: "s1", ApplicationID: "other"}); err != nil || over {
		t.Errorf("another application's session is over = %t, %v", over, err)
	}
}

// A GOLDEN WHOSE CHROME DOES NOT REFUSE PASSKEYS IS NAMED TO THE APPLICATION (#2452), with its
// Chrome, by a mint and by a start every golden refuses for it; among other reasons a start says it
// with them.
func TestAPasskeysRefusalNamesItsGoldenAndChrome(t *testing.T) {
	t.Parallel()

	refused := fmt.Errorf("x: %w", &alloc.PasskeysNotRefused{GoldenID: "g1", Product: "Chrome/160.0.1.2",
		Rechecked: true})

	for name, got := range map[string]error{"a mint": mintRefusal(refused), "a start": startRefusal(refused)} {
		var named *api.PasskeysNotRefused
		if !errors.As(got, &named) || named.GoldenID != "g1" || named.Product != "Chrome/160.0.1.2" ||
			!named.Rechecked {
			t.Errorf("%s refused as %v, want the golden and its Chrome named", name, got)
		}
	}

	mixed := noGoldenFitsWords(fmt.Errorf("%w (%w) (%w)", alloc.ErrNoCapacity, alloc.ErrGoldenStale,
		alloc.ErrPasskeysNotRefused))
	if !strings.Contains(mixed, "does not refuse passkeys") {
		t.Errorf("a start no golden fits says %q, want passkeys among its reasons", mixed)
	}
}

// AN OPEN VIEW IS CONFIRMED ON A STREAM OF ITS OWN, judged by the ledger once that stream is open and last
// before the word is written: a view ended by then, by either's word, has nothing written. The stream is
// reset at every end.
func TestAViewIsConfirmedOnlyAsTheLedgerSaysItStands(t *testing.T) {
	t.Parallel()

	const word = "the word"

	for name, c := range map[string]struct {
		stands func(t *testing.T, streams *cdpStreamsFake) (browser.Session, error)
		still  bool
		// silent is an engine that never lets go of the stream.
		silent bool
		want   error
		// other is an error that says neither.
		other   bool
		written string
	}{
		"it stands":      {nil, true, false, nil, false, word},
		"it ended":       {errs(alloc.ErrBrowserLiveViewNotFound), true, false, edge.ErrViewEnded, false, ""},
		"it moved":       {errs(alloc.ErrBrowserViewNotRunning), true, false, edge.ErrViewMoved, false, ""},
		"not read":       {errs(errors.New("no ledger")), true, false, nil, true, ""},
		"ended since":    {nil, false, false, edge.ErrViewEnded, false, ""},
		"an engine hung": {nil, true, true, nil, true, word},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := make(chan string, 1)
			streams := &cdpStreamsFake{engine: func(far net.Conn) {
				b := make([]byte, len(word))
				n, _ := io.ReadFull(far, b) //nolint:errcheck // what was read says
				got <- string(b[:n])

				if !c.silent {
					_ = far.Close()
				}
			}}

			l := viewLedger()
			// ITS TOKEN'S TIME TO OPEN A VIEW IS OVER, which an open one outlives.
			l.edit(func(l *cdpLedgerFake) { v := l.views["h-input"]; v.ExpiresAt = time.Now(); l.views["h-input"] = v })

			if c.stands != nil {
				l.stands = func() (browser.Session, error) { return c.stands(t, streams) }
			}

			e := &edgeBrowserCDP{a: l, plane: streams, base: t.Context(), every: time.Minute,
				log: slog.New(slog.DiscardHandler)}

			wait := time.Minute
			if c.silent {
				wait = 50 * time.Millisecond
			}

			ctx, cancel := context.WithTimeout(t.Context(), wait)
			defer cancel()

			err := e.ConfirmView(ctx, edge.ViewRef{ApplicationID: "app1", SessionID: "s1", ViewID: "v2", KeyID: "k1",
				Input: true}, []byte(word), func() bool { return c.still })
			said := errors.Is(err, edge.ErrViewEnded) || errors.Is(err, edge.ErrViewMoved)

			if c.other && (err == nil || said) || !c.other && !errors.Is(err, c.want) {
				t.Errorf("ConfirmView = %v, want %v (another %t)", err, c.want, c.other)
			}

			if len(l.stood) != 1 || l.stood[0] != (openAsked{applicationID: "app1", viewID: "v2", sessionID: "s1",
				computeID: "c1"}) {
				t.Errorf("the ledger was asked %+v", l.stood)
			}

			if s := <-got; s != c.written {
				t.Errorf("the engine was written %q, want %q", s, c.written)
			}

			if len(streams.kinds) != 1 || streams.kinds[0] != nodeapi.StreamBrowserInput || !streams.holds[0] ||
				len(streams.streams[0].resets) == 0 {
				t.Errorf("opened %v held %v and reset %v", streams.kinds, streams.holds, streams.streams[0].resets)
			}
		})
	}
}

// errs has the ledger answer err, once a stream is open.
func errs(err error) func(*testing.T, *cdpStreamsFake) (browser.Session, error) {
	return func(t *testing.T, streams *cdpStreamsFake) (browser.Session, error) {
		t.Helper()

		streams.mu.Lock()
		defer streams.mu.Unlock()

		if len(streams.streams) != 1 {
			t.Error("the ledger was asked before the stream was open")
		}

		return browser.Session{}, err
	}
}
