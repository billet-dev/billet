package browsergateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/billet-dev/billet/internal/egressprobe"
)

// controlRig is a control server on a Unix socket in a directory of the test's own, admitting the
// test's own account, and a client proving the socket the test's account's.
type controlRig struct {
	reg      *Registry
	path     string
	client   *Control
	identity [32]byte
	// refusals is what the rig's gateway proves on a refusals request, set by the test through
	// setRefusals, under refusalsMu, since its server reads it on a goroutine of its own.
	refusalsMu sync.Mutex
	refusals   func(ctx context.Context, public []netip.Addr) []Refusal
	// probe is what the rig's gateway answers a probe request, and probed each it was asked, under
	// refusalsMu (#1565).
	probe     error
	probed    []string
	probeLeft time.Duration
	// logs is what the rig's gateway logged.
	logs syncLog
}

// syncLog is a log a server writes from its own goroutines and a test reads.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}

func (r *controlRig) setRefusals(f func(ctx context.Context, public []netip.Addr) []Refusal) {
	r.refusalsMu.Lock()
	defer r.refusalsMu.Unlock()

	r.refusals = f
}

func newControlRig(t *testing.T, admit func(int) bool) *controlRig {
	t.Helper()

	return newControlRigAs(t, admit, false)
}

// newControlRigAs is newControlRig; as root a test asks it for a rig its own root test proves, since
// root's uid is no gateway account, and an unprivileged test run as root is skipped.
func newControlRigAs(t *testing.T, admit func(int) bool, asRoot bool) *controlRig {
	t.Helper()

	if os.Geteuid() == 0 && !asRoot {
		t.Skip("run unprivileged: the rig's gateway is the test's own account, which root's is not")
	}

	// A SHORT PATH, within a Unix socket's bound, which t.TempDir's can pass on macOS.
	dir, err := os.MkdirTemp("", "gw") //nolint:usetesting // a Unix socket's path bound
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	// ITS LINKS RESOLVED, as macOS's /var is one, which the proof refuses on the way.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "control.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}

	r := &controlRig{reg: NewRegistry(), path: path, identity: sha256.Sum256([]byte("the gateway's key"))}
	s := &ControlServer{Registry: r.reg, Identity: r.identity, Admit: admit, Log: slog.New(slog.NewTextHandler(&r.logs, nil)),
		Refusals: func(ctx context.Context, public []netip.Addr) []Refusal {
			r.refusalsMu.Lock()
			f := r.refusals
			r.refusalsMu.Unlock()

			if f == nil {
				return nil
			}

			return f(ctx, public)
		},
		Probe: func(ctx context.Context, url string, probe *egressprobe.Secret) error {
			r.refusalsMu.Lock()
			defer r.refusalsMu.Unlock()

			r.probeLeft = -1
			if d, ok := ctx.Deadline(); ok {
				r.probeLeft = time.Until(d)
			}

			r.probed = append(r.probed, url+" "+probe.Reveal())

			return r.probe
		}}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		_ = s.Serve(ctx, l.(*net.UnixListener)) //nolint:errcheck // what it serves is the test's to judge
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	r.client = &Control{Path: path, GatewayUID: os.Getuid(), dirOwner: os.Getuid()}

	return r
}

func ownAccount(uid int) bool { return uid == os.Getuid() }

// A NODE REGISTERS, READS BACK, AND FORGETS ITS SESSIONS, AND LEARNS THE GATEWAY'S IDENTITY: an
// open session and a listed one are registered as the node's own, by its uid, read back, held by
// the registry with their rules, and forgotten; the identity is the gateway's.
func TestANodeRegistersReadsBackAndForgetsItsSessions(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)
	ctx := t.Context()

	open, listed := sha256.Sum256([]byte("open")), sha256.Sum256([]byte("listed"))

	if err := r.client.Register(ctx, open, nil); err != nil {
		t.Fatal(err)
	}

	if err := r.client.Register(ctx, listed, []string{"listed.example"}); err != nil {
		t.Fatal(err)
	}

	got, err := r.client.Registered(ctx)
	if err != nil || len(got) != 2 {
		t.Fatalf("read back %v, %v", got, err)
	}

	registrant := "uid:" + strconv.Itoa(os.Getuid())
	if held := r.reg.Registered(registrant); len(held) != 2 {
		t.Errorf("the registry holds %d sessions for %s, want 2", len(held), registrant)
	}

	if s := r.reg.sessions[listed]; s == nil || s.rule.listed() == false || s.rule.Hosts[0] != "listed.example" {
		t.Errorf("the listed session's rule: %+v", s)
	}

	if s := r.reg.sessions[open]; s == nil || s.rule.listed() {
		t.Errorf("the open session's rule: %+v", s)
	}

	id, err := r.client.Identity(ctx)
	if err != nil || id != r.identity {
		t.Errorf("the identity: %x, %v", id, err)
	}

	if err := r.client.Forget(ctx, open); err != nil {
		t.Fatal(err)
	}

	if got, err := r.client.Registered(ctx); err != nil || len(got) != 1 || got[0] != listed {
		t.Errorf("after forgetting one: %v, %v", got, err)
	}

	if err := r.client.Register(ctx, open, []string{}); !errors.Is(err, ErrRule) {
		t.Errorf("a list naming no host: %v, want ErrRule", err)
	}
}

// ask writes raw as one line on a fresh connection and answers the line it reads back, or "" for
// none.
func (r *controlRig) ask(t *testing.T, raw string) string {
	t.Helper()

	c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", r.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	if _, err := io.WriteString(c, raw); err != nil {
		return ""
	}

	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return ""
	}

	return line
}

// THE CONTROL CHANNEL TAKES ONLY WHAT IT SPEAKS: a registration both open and listed, or neither,
// a digest that is not one in lower-case hex, an operation it lacks, a field its requests lack,
// and two messages on one line are each refused, and nothing is registered.
func TestTheControlChannelTakesOnlyWhatItSpeaks(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)
	d := strings.Repeat("a", 64)

	for why, c := range map[string]struct{ raw, want string }{
		"open and listed":    {`{"op":"register","digest":"` + d + `","open":true,"hosts":["a.example"]}` + "\n", `{"error":"rule"}`},
		"neither":            {`{"op":"register","digest":"` + d + `"}` + "\n", `{"error":"rule"}`},
		"upper-case digest":  {`{"op":"register","digest":"` + "AA" + d[2:] + `","open":true}` + "\n", `{"error":"request"}`},
		"short digest":       {`{"op":"forget","digest":"aa"}` + "\n", `{"error":"request"}`},
		"another op":         {`{"op":"replace","digest":"` + d + `"}` + "\n", `{"error":"request"}`},
		"a field it lacks":   {`{"op":"identity","registrant":"node-2"}` + "\n", `{"error":"request"}`},
		"two messages":       {`{"op":"identity"}{"op":"identity"}` + "\n", `{"error":"request"}`},
		"a wildcard":         {`{"op":"register","digest":"` + d + `","hosts":["*.example"]}` + "\n", `{"error":"rule"}`},
		"identity with more": {`{"op":"identity","digest":"` + d + `"}` + "\n", `{"error":"request"}`},
	} {
		if got := r.ask(t, c.raw); got != c.want+"\n" {
			t.Errorf("%s: %q, want %q", why, got, c.want)
		}
	}

	if n := len(r.reg.sessions); n != 0 {
		t.Errorf("%d sessions were registered by refused requests", n)
	}
}

// A PEER THE GATEWAY DOES NOT ADMIT IS TOLD THAT ALONE (#2273), and its client says it is this
// account, never a node's key or a message out of bound.
func TestAPeerTheGatewayDoesNotAdmitIsToldThatAlone(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, func(int) bool { return false })

	// READ WITHOUT ASKING: the gateway answers a peer it refuses before it reads anything, and closes.
	c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", r.path)
	if err != nil {
		t.Fatal(err)
	}

	if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	got, err := io.ReadAll(c)
	_ = c.Close()

	if err != nil || string(got) != `{"error":"peer"}`+"\n" {
		t.Errorf("a peer not admitted was answered %q (%v), want the peer refusal alone", got, err)
	}

	id, err := r.client.Identity(t.Context())
	if !errors.Is(err, ErrAccountNotAdmitted) || errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("a node not admitted: %v, want ErrAccountNotAdmitted alone", err)
	}

	if want := fmt.Sprintf("(uid %d)", os.Geteuid()); !strings.Contains(err.Error(), want) {
		t.Errorf("the refusal %q does not name the account %s", err, want)
	}

	if id != ([32]byte{}) {
		t.Error("a node not admitted learned an identity")
	}
}

// failedWrite is a connection whose request cannot be written, as one the gateway closed, and whose
// reads give what the gateway left before it closed.
type failedWrite struct{ io.Reader }

var errClosed = errors.New("the gateway closed its end")

func (failedWrite) Write([]byte) (int, error) { return 0, errClosed }

// A WRITE THAT FAILED IS ITS OWN ERROR unless the gateway left a peer refusal to read, which alone
// replaces it (#2273): never another answer read as success, nor nothing read as a refusal.
func TestAFailedWriteGivesWayOnlyToAPeerRefusal(t *testing.T) {
	t.Parallel()

	if _, err := askOn(failedWrite{strings.NewReader(`{"error":"peer"}` + "\n")}, []byte(`{"op":"identity"}`)); !errors.Is(err, ErrAccountNotAdmitted) {
		t.Errorf("a refusal left before the close: %v, want ErrAccountNotAdmitted", err)
	}

	for name, left := range map[string]string{
		"an identity": `{"identity":"` + strings.Repeat("ab", 32) + `"}` + "\n",
		"a success":   `{}` + "\n",
		"a refusal":   `{"error":"rule"}` + "\n",
		"nothing":     "",
	} {
		if ans, err := askOn(failedWrite{strings.NewReader(left)}, []byte(`{"op":"identity"}`)); !errors.Is(err, errClosed) ||
			ans.Identity != "" || ans.Error != "" || ans.Held != nil {
			t.Errorf("%s left before the close: %+v, %v, want the write's own error and no answer", name, ans, err)
		}
	}
}

// A PEER THAT CLOSES WITHOUT A LINE is said apart from one whose message is out of bound (#2273).
func TestAPeerThatClosesWithoutALineIsSaidApart(t *testing.T) {
	t.Parallel()

	if _, err := readControlWithin[controlAnswer](strings.NewReader(""), maxAnswer); !errors.Is(err, ErrControl) ||
		!strings.Contains(err.Error(), "closed without a message") {
		t.Errorf("an empty read: %v, want the peer closed without a message", err)
	}

	// A RESET WITH NOTHING READ, as Linux gives a socket whose peer closed with the request unread.
	if _, err := readControlWithin[controlAnswer](iotest.ErrReader(syscall.ECONNRESET), maxAnswer); !errors.Is(err, ErrControl) ||
		errors.Is(err, ErrAccountNotAdmitted) || !strings.Contains(err.Error(), "closed without a message") {
		t.Errorf("a reset with nothing read: %v, want the peer closed without a message, never a refusal", err)
	}

	// A RESET AFTER PART OF A LINE is a message cut short, not none.
	cut := io.MultiReader(strings.NewReader(`{"err`), iotest.ErrReader(syscall.ECONNRESET))
	if _, err := readControlWithin[controlAnswer](cut, maxAnswer); !errors.Is(err, ErrControl) ||
		!strings.Contains(err.Error(), "within its bound") {
		t.Errorf("a reset after part of a line: %v, want one that is not one line", err)
	}

	// ONE OBJECT OF ITS BOUND AND ITS NEWLINE, a byte over, all of it read: only the length check
	// refuses it.
	head, tail := `{"error":"`, `"}`
	long := head + strings.Repeat("x", maxAnswer-len(head)-len(tail)) + tail + "\n"

	if _, err := readControlWithin[controlAnswer](strings.NewReader(long), maxAnswer); !errors.Is(err, ErrControl) ||
		!strings.Contains(err.Error(), "within its bound") {
		t.Errorf("an oversized message: %v, want one out of bound", err)
	}

	if _, err := readControlWithin[controlAnswer](strings.NewReader(`{"error":""}`), maxAnswer); !errors.Is(err, ErrControl) ||
		!strings.Contains(err.Error(), "within its bound") {
		t.Errorf("a message with no end of line: %v, want one that is not one line", err)
	}
}

// A NODE BELIEVES ONLY THE GATEWAY'S SOCKET: one another account holds, or in a directory another
// account may write, is refused before anything is asked of it.
func TestANodeBelievesOnlyTheGatewaysSocket(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)

	other := &Control{Path: r.path, GatewayUID: os.Getuid() + 1, dirOwner: os.Getuid()}
	if _, err := other.Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a socket another account holds: %v, want ErrNotTheGateway", err)
	}

	if err := os.Chmod(filepath.Dir(r.path), 0o777); err != nil {
		t.Fatal(err)
	}

	if _, err := r.client.Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a socket in a directory any account may write: %v, want ErrNotTheGateway", err)
	}

	if err := os.Chmod(filepath.Dir(r.path), 0o755); err != nil {
		t.Fatal(err)
	}

	// A PATH NOT CLEAN, though it leads to the gateway's socket: none to believe.
	unclean := &Control{Path: filepath.Dir(r.path) + "/./control.sock", GatewayUID: os.Getuid(), dirOwner: os.Getuid()}
	if _, err := unclean.Identity(t.Context()); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a path not clean: %v, want ErrNotTheGateway", err)
	}

	if _, err := r.client.Identity(t.Context()); err != nil {
		t.Errorf("the gateway's own socket, its directory restored: %v", err)
	}
}

// THE NODE'S PROOF OF THE GATEWAY'S DIRECTORIES: the socket's own directory writable by another,
// sticky or not, is refused; a directory above it writable by another is refused unless sticky; a
// linked directory on the way, a file that is not a socket, and no gateway account named are
// refused.
func TestTheNodesProofOfTheGatewaysDirectories(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)
	ctx := t.Context()
	sock := filepath.Base(r.path)
	parent := filepath.Dir(r.path)

	// A NESTED COPY: the socket's directory under an ancestor whose mode the cases set.
	base := filepath.Join(filepath.Dir(parent), filepath.Base(parent)+"-base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(base, 0o755); _ = os.RemoveAll(base) }) //nolint:errcheck // a cleanup that fails leaves a temporary directory

	nested := filepath.Join(base, "run")
	if err := os.Mkdir(nested, 0o755); err != nil || os.Chmod(nested, 0o755) != nil {
		t.Fatal(err)
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", filepath.Join(nested, sock))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		s := &ControlServer{Registry: NewRegistry(), Admit: ownAccount, Log: slog.New(slog.DiscardHandler)}
		_ = s.Serve(ctx, l.(*net.UnixListener)) //nolint:errcheck // what it serves is the test's to judge
	}()

	at := func(path string) error {
		_, err := (&Control{Path: path, GatewayUID: os.Getuid(), dirOwner: os.Getuid()}).Identity(ctx)

		return err
	}

	for why, c := range map[string]struct {
		base, parent fs.FileMode
		ok           bool
	}{
		"both closed":                         {0o755, 0o755, true},
		"an ancestor sticky and open":         {fs.ModeSticky | 0o777, 0o755, true},
		"an ancestor open, not sticky":        {0o777, 0o755, false},
		"the socket's directory sticky, open": {0o755, fs.ModeSticky | 0o777, false},
		"the socket's directory open":         {0o755, 0o777, false},
	} {
		if os.Chmod(base, c.base) != nil || os.Chmod(nested, c.parent) != nil {
			t.Fatal("chmod")
		}

		err := at(filepath.Join(nested, sock))
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrNotTheGateway)) {
			t.Errorf("%s: %v, want admitted %t", why, err, c.ok)
		}
	}

	if os.Chmod(base, 0o755) != nil || os.Chmod(nested, 0o755) != nil {
		t.Fatal("chmod")
	}

	link := base + "-link"
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Remove(link) })

	if err := at(filepath.Join(link, "run", sock)); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a linked directory on the way: %v, want refused", err)
	}

	file := filepath.Join(nested, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := at(file); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("a file that is not a socket: %v, want refused", err)
	}

	if _, err := (&Control{Path: r.path}).Identity(ctx); !errors.Is(err, ErrNotTheGateway) {
		t.Errorf("no gateway account named: %v, want refused", err)
	}
}

// A GATEWAY'S REFUSAL REACHES THE NODE AS ITS KIND: a rule refused is ErrRule, and a session
// another registrant holds ErrRegistrant.
func TestAGatewaysRefusalReachesTheNodeAsItsKind(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)

	if err := r.client.Register(t.Context(), sha256.Sum256([]byte("x")), []string{"*.example"}); !errors.Is(err, ErrRule) {
		t.Errorf("a rule the gateway refused: %v, want ErrRule", err)
	}

	held := sha256.Sum256([]byte("another node's"))
	if err := r.reg.Register("uid:another", held, Rule{}); err != nil {
		t.Fatal(err)
	}

	if err := r.client.Register(t.Context(), held, nil); !errors.Is(err, ErrRegistrant) {
		t.Errorf("a session another registrant holds: %v, want ErrRegistrant", err)
	}
}

// A PROBE THE GATEWAY COULD NOT PRESENT REACHES THE NODE BY ITS KIND (#2113): the gateway answers
// "probe_" and the kind, logs it, and the node says it as the same kind, never anything the edge wrote.
func TestAProbeTheGatewayCouldNotPresentReachesTheNodeByItsKind(t *testing.T) {
	t.Parallel()

	for kind, failed := range map[string]error{
		egressprobe.KindKept:       fmt.Errorf("%w: kept", egressprobe.ErrKept),
		egressprobe.KindUnresolved: fmt.Errorf("%w: none", egressprobe.ErrUnresolved),
		egressprobe.KindUnreached:  fmt.Errorf("%w: refused", egressprobe.ErrUnreached),
		egressprobe.KindUnverified: egressprobe.ErrUnverified,
		egressprobe.KindUnread:     egressprobe.ErrUnread,
		egressprobe.KindAnswer:     fmt.Errorf("%w: it answered 500", egressprobe.ErrAnswer),
		egressprobe.KindBound:      fmt.Errorf("egressprobe: bound: %w", context.DeadlineExceeded),
		egressprobe.KindEnded:      fmt.Errorf("egressprobe: ended: %w", context.Canceled),
	} {
		r := newControlRig(t, ownAccount)

		r.refusalsMu.Lock()
		r.probe = failed
		r.refusalsMu.Unlock()

		got := r.ask(t, `{"op":"probe","url":"https://edge.example/x","probe":"p"}`+"\n")
		if want := `{"error":"probe_` + kind + `"}` + "\n"; got != want {
			t.Errorf("%s: the gateway answered %q, want %q", kind, got, want)
		}

		err := r.client.Probe(t.Context(), "https://edge.example/x", egressprobe.NewSecret("p"))
		if egressprobe.Kind(err) != kind || errors.Is(err, egressprobe.ErrRefused) {
			t.Errorf("%s: the node read %v (kind %q), want that kind", kind, err, egressprobe.Kind(err))
		}

		// A STOP IS SAID BY NO ORDER the gateway did not establish: it may have raced an answer.
		if kind == egressprobe.KindEnded && (err == nil || strings.Contains(err.Error(), "before the edge answered")) {
			t.Errorf("a probe the gateway ended reached the node as %v, which claims an order", err)
		}

		// SAID ON THE GATEWAY'S SIDE TOO, which saw it.
		if logs := r.logs.String(); !strings.Contains(logs, "why=probe_"+kind) {
			t.Errorf("%s: the gateway logged %q, want the kind", kind, logs)
		}
	}
}

// A NODE ASKS ITS GATEWAY TO PRESENT A SESSION'S EGRESS PROBE (#1565): the gateway is handed the URL and
// the probe, and its answer reaches the node as its kind: done, the edge recording nothing
// (egressprobe.ErrRefused), or not presented; a probe request carrying anything else, or missing
// either half, is refused unasked.
func TestANodeAsksItsGatewayToPresentAProbe(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)

	if err := r.client.Probe(t.Context(), "https://edge.example/browser/egress-probe", egressprobe.NewSecret("the-probe")); err != nil {
		t.Fatalf("a probe the gateway presented: %v", err)
	}

	r.refusalsMu.Lock()
	r.probe = egressprobe.ErrRefused
	r.refusalsMu.Unlock()

	if err := r.client.Probe(t.Context(), "https://edge.example/x", egressprobe.NewSecret("p")); !errors.Is(err, egressprobe.ErrRefused) {
		t.Errorf("a probe the edge recorded nothing for: %v, want egressprobe.ErrRefused", err)
	}

	// A STRICT CONTEXT'S SESSION SEEN AWAY FROM ITS PIN (#1565) reaches the node as that, never refused.
	r.refusalsMu.Lock()
	r.probe = egressprobe.ErrMismatch
	r.refusalsMu.Unlock()

	if err := r.client.Probe(t.Context(), "https://edge.example/x", egressprobe.NewSecret("p")); !errors.Is(err,
		egressprobe.ErrMismatch) || errors.Is(err, egressprobe.ErrRefused) {
		t.Errorf("a probe the edge saw away from its pin: %v, want egressprobe.ErrMismatch", err)
	}

	r.refusalsMu.Lock()
	r.probe = errors.New("unreachable")
	r.refusalsMu.Unlock()

	if err := r.client.Probe(t.Context(), "https://edge.example/x", egressprobe.NewSecret("p")); !errors.Is(err, ErrControl) ||
		errors.Is(err, egressprobe.ErrRefused) {
		t.Errorf("a probe the gateway could not present: %v, want ErrControl alone", err)
	}

	r.refusalsMu.Lock()
	asked := len(r.probed)
	r.refusalsMu.Unlock()

	for _, raw := range []string{
		`{"op":"probe","url":"https://edge.example/x"}`,
		`{"op":"probe","probe":"p"}`,
		`{"op":"probe","url":"https://edge.example/x","probe":"p","digest":"00"}`,
		`{"op":"probe","url":"https://edge.example/x","probe":"p","open":true}`,
		`{"op":"probe","url":"https://edge.example/x","probe":"p","hosts":[]}`,
		`{"op":"probe","url":"https://edge.example/x","probe":"p","addresses":[]}`,
		`{"op":"probe","url":"https://edge.example/x","probe":"p","addresses":["9.9.9.9"]}`,
		`{"op":"identity","url":"https://edge.example/x"}`,
		`{"op":"identity","probe":"p"}`,
		`{"op":"registered","url":"https://edge.example/x"}`,
		`{"op":"refusals","probe":"p"}`,
		`{"op":"forget","digest":"` + strings.Repeat("a", 64) + `","url":"https://edge.example/x"}`,
		`{"op":"register","digest":"` + strings.Repeat("a", 64) + `","open":true,"probe":"p"}`,
	} {
		if got := r.ask(t, raw+"\n"); !strings.Contains(got, `"request"`) {
			t.Errorf("%s answered %s, want the request refused", raw, got)
		}
	}

	r.refusalsMu.Lock()
	defer r.refusalsMu.Unlock()

	if len(r.probed) != asked || r.probed[0] != "https://edge.example/browser/egress-probe the-probe" {
		t.Errorf("the gateway was asked %q; want the first probe as sent, and nothing for a refused request", r.probed)
	}

	// THE GATEWAY'S OWN BOUND IS INSIDE ITS NODE'S, so it answers before the node gives up.
	if r.probeLeft <= 0 || r.probeLeft > probeWithin || probeWithin >= egressprobe.Within {
		t.Errorf("the gateway presented a probe with %v left (its bound %v, its node's %v)", r.probeLeft, probeWithin,
			egressprobe.Within)
	}

	// A GATEWAY CONFIGURED WITH NO EDGE (no Probe) SAYS SO, and its node hears it said apart; a
	// malformed probe is refused as a request first.
	none := &ControlServer{Registry: NewRegistry(), Log: slog.New(slog.DiscardHandler)}

	for _, bad := range []controlRequest{
		{Op: opProbe, URL: "https://edge.example/x"}, {Op: opProbe, Probe: "p"},
		{Op: opProbe, URL: "https://edge.example/x", Probe: "p", Open: true},
		{Op: opProbe, URL: "https://edge.example/x", Probe: "p", Hosts: []string{}},
	} {
		if ans := none.answer("uid:0", bad); ans.Error != controlRefusedRequest {
			t.Errorf("a gateway with no edge answered %+v to %+v, want the request refused", ans, bad)
		}
	}

	if ans := none.answer("uid:0", controlRequest{Op: opProbe, URL: "https://edge.example/x", Probe: "p"}); ans.Error !=
		controlProbeEdge {
		t.Errorf("a gateway with no edge answered %+v, want %s", ans, controlProbeEdge)
	}
}
