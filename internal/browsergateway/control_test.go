package browsergateway

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// controlRig is a control server on a Unix socket in a directory of the test's own, admitting the
// test's own account, and a client proving the socket the test's account's.
type controlRig struct {
	reg      *Registry
	path     string
	client   *Control
	identity [32]byte
}

func newControlRig(t *testing.T, admit func(int) bool) *controlRig {
	t.Helper()

	// A SHORT PATH, within a Unix socket's bound, which t.TempDir's can pass on macOS.
	dir, err := os.MkdirTemp("", "gw") //nolint:usetesting // a Unix socket's path bound
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "control.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}

	r := &controlRig{reg: NewRegistry(), path: path, identity: sha256.Sum256([]byte("the gateway's key"))}
	s := &ControlServer{Registry: r.reg, Identity: r.identity, Admit: admit, Log: slog.New(slog.DiscardHandler)}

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

// A PEER THE GATEWAY DOES NOT ADMIT IS ANSWERED NOTHING: its request is never read.
func TestAPeerTheGatewayDoesNotAdmitIsAnsweredNothing(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, func(int) bool { return false })

	if got := r.ask(t, `{"op":"identity"}`+"\n"); got != "" {
		t.Errorf("a peer not admitted was answered %q", got)
	}

	if _, err := r.client.Identity(t.Context()); err == nil {
		t.Error("a node not admitted learned an identity")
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
