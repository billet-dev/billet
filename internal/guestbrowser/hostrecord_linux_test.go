package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// event reads the next event the engine's reader passes on, as the events loop would.
func event(t *testing.T, f *fakeChrome) cdpEvent {
	t.Helper()

	select {
	case ev := <-f.conn.Events():
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("no event was passed on")

		return cdpEvent{}
	}
}

// recordingBrowser is a browser on a fake Chrome whose launch records, its reader stamping as the
// engine's does.
func recordingBrowser(t *testing.T) (*browser, *fakeChrome) {
	t.Helper()

	f := newFakeChrome(t)
	b := &browser{cdp: f.conn, rec: newHostRecorder()}
	b.watchCommits(t.Context())

	return b, f
}

// A NETWORK EVENT READ BEFORE THE RECORD WAS ARMED IS NEVER COUNTED, WHENEVER IT IS HANDLED
// (#1587): the verification page's last requests, read before the start armed its record and
// handled after, are not the session's.
func TestANetworkEventReadBeforeArmingIsNeverCounted(t *testing.T) {
	t.Parallel()

	b, f := recordingBrowser(t)

	f.write(t, `{"method":"Network.requestWillBeSent","sessionId":"S","params":{"requestId":"1",`+
		`"request":{"url":"http://early.example.com/"}}}`)

	early := event(t, f)

	b.recording.Store(true)
	b.recordNetwork(early)

	f.write(t, `{"method":"Network.requestWillBeSent","sessionId":"S","params":{"requestId":"2",`+
		`"request":{"url":"http://late.example.com/"}}}`)
	b.recordNetwork(event(t, f))

	if got := b.rec.snapshot(); len(got.Hosts) != 1 || got.Hosts[0].Host != "late.example.com" {
		t.Errorf("the record is %+v; want the request read after arming alone", got)
	}
}

// A WEBSOCKET IS RECORDED BY ITS HOST, AND ANSWERED BY ITS HANDSHAKE (#1587): Chrome never says one
// as a request, and nothing of its path, query or port is kept.
func TestAWebSocketIsRecordedByItsHost(t *testing.T) {
	t.Parallel()

	b, f := recordingBrowser(t)
	b.recording.Store(true)

	f.write(t, `{"method":"Network.webSocketCreated","sessionId":"S","params":{"requestId":"w1",`+
		`"url":"wss://ws.example.com:8443/chat?token=secret"}}`)
	b.recordNetwork(event(t, f))

	if got := b.rec.snapshot(); len(got.Hosts) != 1 || got.Hosts[0] != (RecordedHost{Host: "ws.example.com", Requests: 1}) {
		t.Fatalf("a WebSocket created left the record %+v; want its host, not yet answered", got)
	}

	f.write(t, `{"method":"Network.webSocketHandshakeResponseReceived","sessionId":"S","params":{"requestId":"w1"}}`)
	b.recordNetwork(event(t, f))

	f.write(t, `{"method":"Network.webSocketClosed","sessionId":"S","params":{"requestId":"w1"}}`)
	b.recordNetwork(event(t, f))

	if got := b.rec.snapshot(); len(got.Hosts) != 1 ||
		got.Hosts[0] != (RecordedHost{Host: "ws.example.com", Requests: 1, Answered: true}) {
		t.Errorf("a WebSocket's handshake left the record %+v; want its host answered", got)
	}
}

// answeringCDP answers every command the fake reads, recording its method, session and params, and
// refuses those fail names.
func answeringCDP(t *testing.T, f *fakeChrome, fail map[string]bool) func() []map[string]any {
	t.Helper()

	var (
		calls = make(chan map[string]any, 64)
		seen  []map[string]any
	)

	go func() {
		for m := range f.commands {
			calls <- m

			id, method := m["id"], m["method"]

			reply := fmt.Sprintf(`{"id":%v,"result":{}}`, id)
			if method == "Target.attachToTarget" {
				reply = fmt.Sprintf(`{"id":%v,"result":{"sessionId":"joined"}}`, id)
			}

			if name, ok := method.(string); ok && fail[name] {
				reply = fmt.Sprintf(`{"id":%v,"error":{"code":-32000,"message":"refused"}}`, id)
			}

			f.write(t, reply)
		}
	}()

	return func() []map[string]any {
		for {
			select {
			case m := <-calls:
				seen = append(seen, m)
			default:
				return seen
			}
		}
	}
}

// methods is the methods of calls, each on session.
func methods(t *testing.T, calls []map[string]any, session string) []string {
	t.Helper()

	var out []string

	for _, m := range calls {
		if s, ok := m["sessionId"].(string); !ok || s != session {
			t.Errorf("%v was sent on session %q, want %q", m["method"], s, session)
		}

		name, ok := m["method"].(string)
		if !ok {
			t.Errorf("a command named no method: %v", m)
		}

		out = append(out, name)
	}

	return out
}

// A RECORDING LAUNCH'S IFRAME IS RECORDED, GIVEN ITS OWN CHILDREN, TOLD OF ITS ACCOUNTS' WINDOWS, AND
// THEN LET RUN, and a worker
// of a launch that records nothing is only let run (#1587).
func TestARecordingIframeIsRecordedThenLetRun(t *testing.T) {
	t.Parallel()

	e := NewEngine(Config{Log: slog.New(slog.DiscardHandler)})

	b, f := recordingBrowser(t)
	calls := answeringCDP(t, f, nil)

	e.setupWorker(t.Context(), b, "IF", true, true)

	got := calls()
	if m := methods(t, got, "IF"); !slices.Equal(m, []string{"Network.enable", "Target.setAutoAttach",
		"FedCm.enable", "Runtime.runIfWaitingForDebugger"}) {
		t.Fatalf("an iframe was sent %v", m)
	}

	params, err := json.Marshal(got[0]["params"])
	if err != nil || string(params) != `{"maxPostDataSize":0,"maxResourceBufferSize":1,"maxTotalBufferSize":1}` {
		t.Errorf("its Network domain was enabled with %s", params)
	}

	attach, err := json.Marshal(got[1]["params"])
	if err != nil || string(attach) != `{"autoAttach":true,"filter":[{"type":"iframe"},{"type":"worker"}],"flatten":true,`+
		`"waitForDebuggerOnStart":true}` {
		t.Errorf("its children were attached with %s", attach)
	}

	g := newFakeChrome(t)
	quiet := &browser{cdp: g.conn}
	qcalls := answeringCDP(t, g, nil)

	e.setupWorker(t.Context(), quiet, "W", false, true)

	if m := methods(t, qcalls(), "W"); !slices.Equal(m, []string{"Runtime.runIfWaitingForDebugger"}) {
		t.Errorf("a worker of a launch that records nothing was sent %v", m)
	}
}

// A RECORDING PAGE WHOSE NETWORK DOMAIN IS REFUSED STILL RUNS WITH ITS IDENTITY (#1587): its
// recording is best-effort, never a reason to close it.
func TestARecordingPageWhoseNetworkIsRefusedStillRuns(t *testing.T) {
	t.Parallel()

	e := NewEngine(Config{Log: slog.New(slog.DiscardHandler)})

	b, f := recordingBrowser(t)
	b.attached, b.ready, b.waiting = map[string]string{"T": "PS"}, map[string]bool{}, map[string]chan string{}
	b.info, b.order = map[string]targetInfo{"T": {TargetID: "T", Type: "page"}}, map[string]uint64{"T": 1}
	b.hub = newHub(f.conn, slog.New(slog.DiscardHandler))

	calls := answeringCDP(t, f, map[string]bool{"Network.enable": true, "Target.setAutoAttach": true})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	e.setupPage(ctx, b, "PS", targetInfo{TargetID: "T", Type: "page"}, true)

	sent := calls()

	// ITS SIGN-INS ARE TAKEN BEFORE IT RUNS, on a session of their own: a page's first document can ask
	// for one.
	joins := slices.IndexFunc(sent, func(c map[string]any) bool {
		return c["method"] == "Fetch.enable" && c["sessionId"] == "joined"
	})
	runs := slices.IndexFunc(sent, func(c map[string]any) bool { return c["method"] == "Runtime.runIfWaitingForDebugger" })

	if joins < 0 || runs < joins {
		t.Fatalf("the page's sign-ins were joined at %d and it was let run at %d", joins, runs)
	}

	m := methods(t, slices.DeleteFunc(sent, func(c map[string]any) bool {
		return c["method"] == "Target.attachToTarget" || c["sessionId"] == "joined"
	}), "PS")
	if slices.Contains(m, "Target.closeTarget") || !slices.Contains(m, "Runtime.runIfWaitingForDebugger") {
		t.Errorf("a page whose recording was refused was sent %v; want it let run, never closed", m)
	}

	b.attachMu.Lock()
	ready := b.ready["T"]
	b.attachMu.Unlock()

	if !ready {
		t.Error("a page whose recording was refused was never made ready")
	}
}

// A SIGN-IN SESSION CHROME SAYS IS DETACHED is its page's no longer, so the page is joined again.
func TestTheEngineHearsASignInSessionGo(t *testing.T) {
	f := newFakeChrome(t)

	b := &browser{cdp: f.conn, hub: newHub(&fakeCaller{}, quiet()), attached: map[string]string{},
		ready: map[string]bool{}, waiting: map[string]chan string{}, info: map[string]targetInfo{},
		order: map[string]uint64{}}
	b.hub.signIns["T1"] = &signIns{target: "T1", page: "S1", joined: []string{"J1"},
		taking: []string{"J1"}, replying: map[string]int{}}

	if len(b.hub.signInPages(false)) != 0 {
		t.Fatal("a page whose sign-ins are taken is to be joined again")
	}

	// AS IT IS READ, with no events loop running at all.
	b.watchCommits(t.Context())
	f.write(t, `{"method":"Target.detachedFromTarget","params":{"sessionId":"S2","targetId":"T2"}}`)
	f.write(t, `{"method":"Target.detachedFromTarget","params":{"sessionId":"J1","targetId":"T1"}}`)

	for deadline := time.Now().Add(10 * time.Second); len(b.hub.signInPages(false)) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a page whose sign-in session went is not joined again")
		}
	}

	// SO IS A PAGE'S OWN, though its sign-ins are not yet known.
	if s, _, _ := b.hub.ownSignIns("S2", "T2"); !s.gone {
		t.Error("a page whose session went before its sign-ins were known is taken for one there still")
	}
}

// A PAGE'S SIGN-IN IS SHOWN OVER ITS OWN 401 PAGE, or over the error page Chrome shows in place of one with
// no body, and over no other: not one restored from history, though at that address, nor another's error.
func TestASignInIsShownOverTheDocumentThatAskedForItAlone(t *testing.T) {
	const (
		asked = `"url":"https://a.example/in"`
		empty = `"url":"chrome-error://chromewebdata/","unreachableUrl":"https://a.example/in#part"`
		other = `"url":"chrome-error://chromewebdata/","unreachableUrl":"https://b.example/in"`
	)

	for _, c := range []struct {
		kind, at string
		shown    bool
	}{
		{"Navigation", asked, true},
		{"BackForwardCacheRestore", asked, false},
		{"Navigation", empty, true},
		{"BackForwardCacheRestore", empty, false},
		{"Navigation", other, false},
		{"Navigation", `"url":"chrome-error://chromewebdata/"`, false},
	} {
		f := newFakeChrome(t)
		h := newHub(&fakeCaller{}, quiet())

		b := &browser{cdp: f.conn, hub: h, attached: map[string]string{}, ready: map[string]bool{},
			waiting: map[string]chan string{}, info: map[string]targetInfo{}}
		h.addPage("S1", "T1", "https://a.example/", "")
		h.signIns["T1"] = &signIns{target: "T1", page: "S1", joined: []string{"J1"}, replying: map[string]int{},
			asks: []*signIn{{question: question{id: 1}, main: true, address: "https://a.example/in"}}}
		b.watchCommits(t.Context())

		f.write(t, fmt.Sprintf(`{"method":"Page.frameNavigated","sessionId":"S1","params":{"type":%q,`+
			`"frame":{"id":"T1","loaderId":"L2",%s}}}`, c.kind, c.at))

		settled := func() (bool, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()

			asks := h.signIns["T1"].asks

			return len(asks) == 0 || asks[0].shown, len(asks) == 1
		}

		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			done, left := settled()
			if done && left != c.shown {
				t.Errorf("after a %s to %s the sign-in is shown: %v, want %v", c.kind, c.at, left, c.shown)
			}

			if done {
				break
			}

			if time.Now().After(deadline) {
				t.Fatalf("a %s to %s changed nothing", c.kind, c.at)
			}
		}
	}
}

// A SETUP THAT ENDS LATE, its page attached anew meanwhile, takes nothing from the one in its place.
func TestALateSetupLeavesItsReplacementsSignIns(t *testing.T) {
	f := &fakeCaller{results: map[string]func(string) string{"Target.attachToTarget": func(string) string {
		return `{"sessionId":"J2"}`
	}}}
	b := &browser{hub: newHub(f, quiet()), attached: map[string]string{"T1": "S2"}}

	for _, page := range []string{"S2", "S1"} {
		if err := b.joinSignIns(t.Context(), page, "T1"); err != nil {
			t.Fatal(err)
		}
	}

	if s := b.hub.signIns["T1"]; s == nil || s.page != "S2" || !slices.Equal(s.taking, []string{"J2"}) {
		t.Errorf("the page in its place has %+v", s)
	}

	if n := len(f.of("Target.attachToTarget")); n != 1 {
		t.Errorf("%d sessions were joined, want the one page's", n)
	}
}
