//go:build linux

package guestbrowser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	pipeTarget  = "0123456789ABCDEF0123456789ABCDEF"
	browserUUID = "01234567-89ab-cdef-0123-456789abcdef"
)

// devtoolsListener is a stand-in for Chrome's DevTools listener on the loopback: it lists the
// targets given, with status, and answers version as its browser target's address, counting
// what it was asked.
func devtoolsListener(t *testing.T, targets []string, version string, status ...int) (int, *atomic.Int32) {
	t.Helper()

	asked := new(atomic.Int32)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)

		switch r.URL.Path {
		case "/json/list":
			if len(status) > 0 {
				w.WriteHeader(status[0])
			}

			_, _ = fmt.Fprint(w, "[")

			for i, id := range targets {
				if i > 0 {
					_, _ = fmt.Fprint(w, ",")
				}

				_, _ = fmt.Fprintf(w, `{"id":%q,"type":"page"}`, id)
			}

			_, _ = fmt.Fprint(w, "]")
		case "/json/version":
			_, _ = fmt.Fprintf(w, `{"Browser":"Chrome/159","webSocketDebuggerUrl":%q}`, version)
		default:
			http.NotFound(w, r)
		}
	}))

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)

	_, portText, err := net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}

	return port, asked
}

// answerPipe answers the engine's pipe as Chrome would: the target it is asked to make, made
// with id, and its close; it says whether the close came, for the target made.
func answerPipe(t *testing.T, f *fakeChrome, id string) <-chan bool {
	t.Helper()

	closed := make(chan bool, 1)

	go func() {
		for m := range f.commands {
			msgID, _ := m["id"].(float64) //nolint:errcheck // a command without one is answered as id 0

			switch m["method"] {
			case "Target.createTarget":
				_, _ = fmt.Fprintf(f.out, `{"id":%d,"result":{"targetId":%q}}`+"\x00", int(msgID), id)
			case "Target.closeTarget":
				params, _ := m["params"].(map[string]any) //nolint:errcheck // checked by its value
				closed <- params["targetId"] == id

				_, _ = fmt.Fprintf(f.out, `{"id":%d,"result":{"success":true}}`+"\x00", int(msgID))

				return
			}
		}
	}()

	return closed
}

// A MICROVM'S DEVTOOLS PORT IS PROVED ITS PIPE'S CHROME'S: a listener that lists the target the
// engine made over its pipe gives its browser target's path, its own port kept whatever host and
// port its answer names; one that does not list it, or answers a path not of the engine's
// grammar, is refused, nothing taken; and the target made is closed either way.
func TestAMicroVMsDevToolsPortIsProvedItsPipesChromes(t *testing.T) {
	t.Parallel()

	for why, c := range map[string]struct {
		targets []string
		version string
		want    error
		status  []int
	}{
		"its own, naming elsewhere": {[]string{"FFFF", pipeTarget}, "ws://203.0.113.9:4444/devtools/browser/" + browserUUID, nil, nil},
		"another Chrome's":          {[]string{"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}, "ws://127.0.0.1/devtools/browser/" + browserUUID, errPortUnproved, nil},
		"a path not of the grammar": {[]string{pipeTarget}, "ws://127.0.0.1/devtools/page/" + pipeTarget, errPortUnproved, nil},
		"an address that is none":   {[]string{pipeTarget}, "::", errPortUnproved, nil},
		"a list answered as a failure": {[]string{pipeTarget}, "ws://127.0.0.1/devtools/browser/" + browserUUID, errPortUnproved,
			[]int{http.StatusInternalServerError}},
	} {
		port, _ := devtoolsListener(t, c.targets, c.version, c.status...)

		f := newFakeChrome(t)
		closed := answerPipe(t, f, pipeTarget)

		e := NewEngine(Config{Launches: t.TempDir(), DevToolsPort: port})
		b := &browser{cdp: f.conn}

		// AS A LAUNCH ASKS IT: a MicroVM's engine finds its endpoint by the proof alone.
		err := e.devtoolsEndpoint(t.Context(), b)

		switch {
		case c.want == nil && err != nil:
			t.Errorf("%s: %v", why, err)
		case c.want == nil && (b.port != port || b.path != "/devtools/browser/"+browserUUID):
			t.Errorf("%s: took %d %q", why, b.port, b.path)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v, want %v", why, err, c.want)
		case c.want != nil && (b.port != 0 || b.path != ""):
			t.Errorf("%s: an unproved listener's %d %q was taken", why, b.port, b.path)
		}

		if !<-closed {
			t.Errorf("%s: the target made was not the one closed", why)
		}
	}
}

// A TARGET THE PIPE NAMES IN ANOTHER SHAPE IS NO PROOF: the listener is not asked at all.
func TestAPipesTargetOfAnotherShapeIsNoProof(t *testing.T) {
	t.Parallel()

	port, asked := devtoolsListener(t, []string{"not-an-id"}, "ws://127.0.0.1/devtools/browser/"+browserUUID)

	f := newFakeChrome(t)
	closed := answerPipe(t, f, "not-an-id")

	e := NewEngine(Config{Launches: t.TempDir(), DevToolsPort: port})

	if err := e.provePort(t.Context(), &browser{cdp: f.conn}); !errors.Is(err, errPortUnproved) {
		t.Errorf("a target of another shape: %v, want errPortUnproved", err)
	}

	<-closed

	if n := asked.Load(); n != 0 {
		t.Errorf("the listener was asked %d times", n)
	}
}

// A PORT NOTHING ANSWERS AT YET IS ASKED AGAIN, and refused once the bound passes.
func TestAPortNothingAnswersAtIsAskedAgainWithinItsBound(t *testing.T) {
	t.Parallel()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("a TCP listener's address is %T", l.Addr())
	}

	port := addr.Port
	_ = l.Close()

	f := newFakeChrome(t)
	closed := answerPipe(t, f, pipeTarget)

	e := NewEngine(Config{Launches: t.TempDir(), DevToolsPort: port})

	ctx, cancel := context.WithTimeout(t.Context(), 600*1e6)
	defer cancel()

	if err := e.provePort(ctx, &browser{cdp: f.conn}); !errors.Is(err, errNotListening) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a port nothing answers at: %v, want errNotListening past its bound", err)
	}

	<-closed
}

// A MICROVM LAUNCH ON NO FIXED PORT BELOW THE EPHEMERAL RANGE STARTS NOTHING.
func TestAMicroVMLaunchOnNoFixedPortStartsNothing(t *testing.T) {
	t.Parallel()

	for port, want := range map[int]bool{0: false, -1: false, 1: true, 9222: true, ephemeralPorts - 1: true,
		ephemeralPorts: false, 60000: false} {
		if got := fixedPort(port); got != want {
			t.Errorf("port %d fixed: %v, want %v", port, got, want)
		}
	}

	for _, port := range []int{0, ephemeralPorts, 60000} {
		var logged bytes.Buffer

		e := NewEngine(Config{Launches: t.TempDir(), DevToolsPort: port, Log: slog.New(slog.NewTextHandler(&logged, nil))})
		b := &browser{launch: "x"}

		if _, err := e.launch(t.Context(), b, Addition{}); !errors.Is(err, ErrStartFailed) {
			t.Errorf("port %d: %v, want ErrStartFailed", port, err)
		}

		// REFUSED FOR ITS PORT, before anything else is tried.
		if !strings.Contains(logged.String(), "DevTools port is not a fixed one") ||
			strings.Contains(logged.String(), "cgroup") {
			t.Errorf("port %d: refused for something else: %s", port, logged.String())
		}

		if b.cg != nil {
			t.Errorf("port %d: a leaf was made", port)
		}
	}
}
