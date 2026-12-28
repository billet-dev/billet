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
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
// with id, and its close; it says whether the close came, for the target made. Each of making runs
// just before the target is said made.
func answerPipe(t *testing.T, f *fakeChrome, id string, making ...func()) <-chan bool {
	t.Helper()

	closed := make(chan bool, 1)

	go func() {
		for m := range f.commands {
			msgID, _ := m["id"].(float64) //nolint:errcheck // a command without one is answered as id 0

			switch m["method"] {
			case "Target.createTarget":
				for _, do := range making {
					do()
				}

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

		e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port})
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

		if !closedWithin(t, closed) {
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

	e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port})

	if err := e.provePort(t.Context(), &browser{cdp: f.conn}); !errors.Is(err, errPortUnproved) {
		t.Errorf("a target of another shape: %v, want errPortUnproved", err)
	}

	closedWithin(t, closed)

	if n := asked.Load(); n != 0 {
		t.Errorf("the listener was asked %d times", n)
	}
}

// heldPort is a port of the loopback that refuses connections until listen is called: bound and not
// listening. ITS SOCKET HOLDS IT THROUGHOUT, since a port let go to be asked is one any program on
// the machine may take (#2620).
func heldPort(t *testing.T) (port int, listen func() (net.Listener, error)) {
	t.Helper()

	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC|syscall.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}

	f := os.NewFile(uintptr(fd), "a held port")
	t.Cleanup(func() { _ = f.Close() })

	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}

	bound, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}

	addr, ok := bound.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("an IPv4 socket's address is %T", bound)
	}

	return addr.Port, func() (net.Listener, error) {
		// THE LISTENER IS A COPY OF IT, so the socket is let go by both or its port still answers.
		defer func() { _ = f.Close() }()

		if err := syscall.Listen(fd, syscall.SOMAXCONN); err != nil {
			return nil, err
		}

		return net.FileListener(f)
	}
}

// A PORT NOTHING ANSWERS AT YET IS ASKED AGAIN, and refused once the bound passes.
func TestAPortNothingAnswersAtIsAskedAgainWithinItsBound(t *testing.T) {
	t.Parallel()

	port, _ := heldPort(t)

	f := newFakeChrome(t)
	closed := answerPipe(t, f, pipeTarget)

	e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port})

	// LONG ENOUGH FOR A STARVED RUNNER'S FIRST REFUSAL: a bound that ends before one is no answer.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := e.provePort(ctx, &browser{cdp: f.conn}); !errors.Is(err, errNotListening) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a port nothing answers at: %v, want errNotListening past its bound", err)
	}

	closedWithin(t, closed)
}

// stalling is a stand-in listener that answers as the pipe's Chrome does, but for where it stalls
// for delay: before its list ("list"), partway through it ("body"), or before its version.
type stalling struct {
	at    string
	delay time.Duration
	asked atomic.Int32
}

func (s *stalling) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.asked.Add(1)

	stall := func(at string) {
		if at != s.at {
			return
		}

		select {
		case <-time.After(s.delay):
		case <-r.Context().Done():
		}
	}

	if r.URL.Path != "/json/list" {
		stall("version")

		_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1/devtools/browser/%s"}`, browserUUID)

		return
	}

	stall("list")

	_, _ = fmt.Fprint(w, "[")
	_ = http.NewResponseController(w).Flush()

	stall("body")

	_, _ = fmt.Fprintf(w, `{"id":%q}]`, pipeTarget)
}

// serve answers a port of the loopback s listens on once listen is called, and refuses there until
// then.
func (s *stalling) serve(t *testing.T) (port int, listen func(after time.Duration)) {
	t.Helper()

	port, open := heldPort(t)

	srv := &http.Server{Handler: s, ReadHeaderTimeout: time.Minute}
	asked, served := make(chan time.Duration, 1), make(chan struct{})

	go func() {
		defer close(served)

		after, ok := <-asked
		if !ok {
			return
		}

		time.Sleep(after)

		l, err := open()
		if err != nil {
			t.Errorf("the late listener: %v", err)

			return
		}

		if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("the stand-in's listener: %v", err)
		}
	}()

	t.Cleanup(func() {
		close(asked)
		_ = srv.Close()
		<-served
	})

	return port, func(after time.Duration) { asked <- after }
}

// A BOUND THAT ENDS A REQUEST IS NO ANSWER (#2620): a port that refused and then only accepted is
// one nothing answered at; one heard from, in part or by its list, is one that ran out of time.
func TestABoundThatEndsARequestIsNoAnswer(t *testing.T) {
	t.Parallel()

	for at, c := range map[string]struct {
		want, not error
		logged    string
	}{
		"list":    {errNotListening, errPortUnproved, "nothing answered at the port"},
		"body":    {errPortUnproved, errNotListening, "out of time"},
		"version": {errPortUnproved, errNotListening, "out of time"},
	} {
		t.Run(at, func(t *testing.T) {
			t.Parallel()

			s := &stalling{at: at, delay: time.Hour}
			port, listen := s.serve(t)

			// REFUSED FOR A WHILE FROM THE PROOF'S FIRST REQUEST, however slow this test was to it.
			f := newFakeChrome(t)
			closed := answerPipe(t, f, pipeTarget, func() { listen(time.Second) })
			b := &browser{cdp: f.conn}
			e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err := e.provePort(ctx, b)
			if !errors.Is(err, c.want) || errors.Is(err, c.not) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%v, want %v at its bound", err, c.want)
			}

			if got := ioClass(err); got != c.logged {
				t.Errorf("logged as %q, want %q", got, c.logged)
			}

			if s.asked.Load() == 0 {
				t.Error("the listener was never asked, so nothing stalled")
			}

			if b.port != 0 || b.path != "" {
				t.Errorf("an unproved listener's %d %q was taken", b.port, b.path)
			}

			closedWithin(t, closed)
		})
	}
}

// A VERDICT STANDS WHENEVER IT CAME: only a request the bound or a cancel ended, at a port that had
// refused and never been heard, is a port nothing answered at.
func TestOnlyAnUnansweredPortsEndIsNothingAnswered(t *testing.T) {
	t.Parallel()

	timeout := fmt.Errorf("%w: %w", errPortUnproved, context.DeadlineExceeded)
	cancelled := fmt.Errorf("%w: %w", errPortUnproved, context.Canceled)
	verdict := fmt.Errorf("%w: it lists no target the pipe made", errPortUnproved)

	for why, c := range map[string]struct {
		err            error
		refused, heard bool
		ended          error
		nothing        bool
	}{
		"its bound":              {timeout, true, false, context.DeadlineExceeded, true},
		"a cancel":               {cancelled, true, false, context.Canceled, true},
		"a verdict at the bound": {verdict, true, false, context.DeadlineExceeded, false},
		"heard before":           {timeout, true, true, context.DeadlineExceeded, false},
		"never refused":          {timeout, false, false, context.DeadlineExceeded, false},
		"a bound not passed":     {timeout, true, false, nil, false},
	} {
		got := portFailure(c.err, c.refused, c.heard, c.ended)
		if errors.Is(got, errNotListening) != c.nothing || (c.nothing && !errors.Is(got, c.ended)) ||
			(!c.nothing && !errors.Is(got, c.err)) {
			t.Errorf("%s: %v", why, got)
		}
	}
}

// WHAT BECAME OF THE PORT IS SAID IN THE ENGINE'S LOG, where a failed image's build shows it: each
// way to fail by its own words, never "other".
func TestAPortsFailureIsNamedInTheLog(t *testing.T) {
	t.Parallel()

	for want, err := range map[string]error{
		"nothing answered at the port": fmt.Errorf("%w: %w", errNotListening, context.DeadlineExceeded),
		"out of time":                  fmt.Errorf("%w: %w", errPortUnproved, context.DeadlineExceeded),
		"cancelled":                    fmt.Errorf("%w: %w", errNotListening, context.Canceled),
		"not proved Chrome's":          fmt.Errorf("%w: it lists no target the pipe made", errPortUnproved),
	} {
		if got := ioClass(err); got != want {
			t.Errorf("%v is logged as %q, want %q", err, got, want)
		}
	}
}

// A CHROME SLOW TO ITS FIRST ANSWER IS WAITED FOR as long as its step is given, which a
// validation's start makes longer than the CDP proxy waits for a handshake (#2620).
func TestAPortSlowerThanTheProxysBoundIsProvedWithinItsStart(t *testing.T) {
	t.Parallel()

	port, listen := (&stalling{at: "list", delay: cdpHeaderBound + time.Second}).serve(t)

	f := newFakeChrome(t)
	closed := answerPipe(t, f, pipeTarget, func() { listen(0) })
	b := &browser{cdp: f.conn}
	e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port, FirstStart: 2 * time.Minute})

	if err := e.provePort(t.Context(), b); err != nil || b.port != port {
		t.Errorf("a slow Chrome's port: %d, %v", b.port, err)
	}

	closedWithin(t, closed)
}

// closedWithin waits for the pipe's close of the target made, and says whether it was that one;
// a close that never comes fails the test rather than holding it.
func closedWithin(t *testing.T, closed <-chan bool) bool {
	t.Helper()

	select {
	case ok := <-closed:
		return ok
	case <-time.After(15 * time.Second):
		t.Error("the target made was never closed")

		return false
	}
}

// A LISTENER THAT COMES LATE IS PROVED ONCE IT ANSWERS, as Chrome's does after its pipe; one
// that answers as Chrome never would is refused at once, never asked again.
func TestALateListenerIsProvedAndAGarbledOneRefusedAtOnce(t *testing.T) {
	t.Parallel()

	// LATE: nothing at the port when the proof begins, Chrome's listener a moment after.
	port, open := heldPort(t)

	f := newFakeChrome(t)
	proving := make(chan struct{})
	closed := answerPipe(t, f, pipeTarget, func() { close(proving) })
	b := &browser{cdp: f.conn}

	const late = 300 * time.Millisecond

	listening, done := make(chan error, 1), make(chan struct{})

	t.Cleanup(func() { <-done })

	go func() {
		defer close(done)

		// LATE FROM THE PROOF'S OWN START, however slow this test was to it.
		select {
		case <-proving:
		case <-t.Context().Done():
			listening <- t.Context().Err()

			return
		}

		time.Sleep(late)

		lateL, err := open()
		if err != nil {
			listening <- err

			return
		}

		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/json/list":
				_, _ = fmt.Fprintf(w, `[{"id":%q}]`, pipeTarget)
			case "/json/version":
				_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://127.0.0.1/devtools/browser/%s"}`, browserUUID)
			}
		}))
		srv.Listener = lateL
		srv.Start()

		listening <- nil

		<-t.Context().Done()
		srv.Close()
	}()

	start := time.Now()
	err := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port}).provePort(t.Context(), b)

	if lerr := <-listening; lerr != nil {
		t.Fatalf("the late listener could not listen on its port: %v", lerr)
	}

	if err != nil || b.port != port || b.path != "/devtools/browser/"+browserUUID {
		t.Errorf("a listener that came late: %v, %d %q", err, b.port, b.path)
	}

	if took := time.Since(start); took < late-50*time.Millisecond {
		t.Errorf("the proof answered in %s, before the listener came", took)
	}

	closedWithin(t, closed)

	// GARBLED: something answers there that is no HTTP server at all.
	garbled, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = garbled.Close() })

	go func() {
		for {
			c, err := garbled.Accept()
			if err != nil {
				return
			}

			_, _ = c.Write([]byte("not http\r\n\r\n")) //nolint:errcheck // a client gone has nothing to read
			_ = c.Close()
		}
	}()

	gaddr, ok := garbled.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("a TCP listener's address is %T", garbled.Addr())
	}

	f2 := newFakeChrome(t)
	closed2 := answerPipe(t, f2, pipeTarget)

	start = time.Now()
	if err := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: gaddr.Port}).provePort(t.Context(), &browser{cdp: f2.conn}); !errors.Is(err, errPortUnproved) {
		t.Errorf("a garbled listener: %v, want errPortUnproved", err)
	}

	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("a garbled listener was asked again for %s", took)
	}

	closedWithin(t, closed2)
}

// A MICROVM LAUNCH ON NO FIXED PORT BELOW THE EPHEMERAL RANGE STARTS NOTHING.
func TestAMicroVMLaunchOnNoFixedPortStartsNothing(t *testing.T) {
	t.Parallel()

	for port, want := range map[int]bool{0: false, -1: false, 1: false, privilegedPorts - 1: false, privilegedPorts: true,
		9222: true, ephemeralPorts - 1: true, ephemeralPorts: false, 60000: false} {
		if got := fixedPort(port); got != want {
			t.Errorf("port %d fixed: %v, want %v", port, got, want)
		}
	}

	for _, port := range []int{0, ephemeralPorts, 60000} {
		var logged bytes.Buffer

		e := NewEngine(Config{MicroVM: true, Launches: t.TempDir(), DevToolsPort: port, Log: slog.New(slog.NewTextHandler(&logged, nil))})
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
