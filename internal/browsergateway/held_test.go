package browsergateway

import (
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// THE GATEWAY SAYS HOW MANY SESSIONS IT HOLDS, EVERY REGISTRANT'S, ON ITS OWN SOCKET (#2200): none at
// first, then each node's alike, a forgotten one gone, so its host's converge restarts it only while
// it holds none.
func TestTheGatewaySaysHowManySessionsItHoldsOnItsOwnSocket(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)
	ctx := t.Context()

	if n, err := r.client.Held(ctx); err != nil || n != 0 {
		t.Fatalf("an empty gateway holds %d, %v; want 0", n, err)
	}

	a, b := Digest(sha256.Sum256([]byte("a"))), Digest(sha256.Sum256([]byte("b")))

	if err := r.client.Register(ctx, a, []string{"example.com"}); err != nil {
		t.Fatal(err)
	}

	// ANOTHER REGISTRANT'S counts as the asker's does.
	if err := r.reg.Register("node:remote", b, Rule{}); err != nil {
		t.Fatal(err)
	}

	if n, err := r.client.Held(ctx); err != nil || n != 2 {
		t.Errorf("the gateway holds %d, %v; want 2, every registrant's", n, err)
	}

	if err := r.client.Forget(ctx, a); err != nil {
		t.Fatal(err)
	}

	if n, err := r.client.Held(ctx); err != nil || n != 1 {
		t.Errorf("after a forget the gateway holds %d, %v; want 1", n, err)
	}
}

// blockingConn is a connection whose Close says it began and waits to be let go, so a forget that is
// closing it can be looked at.
type blockingConn struct {
	net.Conn
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockingConn) Close() error {
	c.once.Do(func() { close(c.entered) })
	<-c.release

	return nil
}

// A SESSION A FORGET IS STILL ENDING IS HELD (#2200): its connections are open until the forget has
// closed them, so a restart now would end them.
func TestASessionStillClosingIsHeld(t *testing.T) {
	t.Parallel()

	reg := NewRegistry()
	d := Digest(sha256.Sum256([]byte("closing")))

	if err := reg.Register("uid:0", d, Rule{}); err != nil {
		t.Fatal(err)
	}

	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })

	conn := &blockingConn{Conn: a, entered: make(chan struct{}), release: make(chan struct{})}

	_, done, err := reg.claimDigest(d, conn, func() {})
	if err != nil {
		t.Fatal(err)
	}

	forgot := make(chan struct{})

	go func() {
		defer close(forgot)
		reg.Forget("uid:0", d)
	}()

	<-conn.entered

	if n := reg.Held(); n != 1 {
		t.Errorf("a session whose forget is closing its connection: held %d, want 1", n)
	}

	close(conn.release)
	<-forgot
	done()

	if n := reg.Held(); n != 0 {
		t.Errorf("after its forget closed it: held %d, want 0", n)
	}
}

// A REMOTE NODE IS NOT TOLD HOW MANY SESSIONS THE GATEWAY HOLDS, NOR THE FILE IT RUNS (#2200): it
// learns nothing of another node's, and each is refused as a request, never left unanswered.
func TestARemoteNodeIsNotToldWhatTheGatewayHoldsOrRuns(t *testing.T) {
	t.Parallel()

	key, digest := testKey(t, x509.ExtKeyUsageClientAuth)
	r := newRemoteRig(t, map[[32]byte]string{digest: "a"}, nil, nil)

	for _, op := range []string{opHeld, opApplied} {
		ans, err := r.node(key).ask(t.Context(), controlRequest{Op: op})
		if !errors.Is(err, ErrControl) || ans.Error != controlRefusedRequest || ans.Held != nil || ans.Applied != "" {
			t.Errorf("a remote %s request answered %+v, %v; want it refused as a request", op, ans, err)
		}
	}
}

// A HELD OR APPLIED REQUEST NAMING ANYTHING ELSE IS REFUSED, as every other request is.
func TestAHeldOrAppliedRequestNamingAnythingIsRefused(t *testing.T) {
	t.Parallel()

	s := &ControlServer{Registry: NewRegistry(), Applied: func() (full, restart [32]byte) { return full, restart }}

	for _, op := range []string{opHeld, opApplied} {
		for _, req := range []controlRequest{{Op: op, Digest: strings.Repeat("a", 64)}, {Op: op, Open: true},
			{Op: op, Hosts: []string{"example.com"}}} {
			if ans := s.answer("uid:0", req); ans.Error != controlRefusedRequest {
				t.Errorf("%+v answered %+v, want refused as a request", req, ans)
			}
		}
	}

	if opName(opHeld) != opHeld || opName(opApplied) != opApplied {
		t.Errorf("the log names the requests %q and %q", opName(opHeld), opName(opApplied))
	}
}

// standIn serves one scripted answer to each request on a Unix socket of the test's own, proved the
// test's own account's, so a client can be held to an answer no gateway of billet's gives.
func standIn(t *testing.T, answer string) *Control {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("run unprivileged: the stand-in is the test's own account, which root's is not")
	}

	dir, err := os.MkdirTemp("", "gw") //nolint:usetesting // a Unix socket's path bound
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	if dir, err = filepath.EvalSymlinks(dir); err != nil || os.Chmod(dir, 0o755) != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "control.sock")

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}

	served := make(chan struct{})

	go func() {
		defer close(served)

		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			buf := make([]byte, 4096)
			if _, err := c.Read(buf); err == nil {
				_, _ = c.Write([]byte(answer + "\n")) //nolint:errcheck // a client gone is the client's test to judge
			}

			_ = c.Close()
		}
	}()

	t.Cleanup(func() {
		_ = l.Close()
		<-served
	})

	return &Control{Path: path, GatewayUID: os.Getuid(), dirOwner: os.Getuid()}
}

// AN ANSWER THAT DOES NOT SAY IS NO ANSWER (#2200): a count missing, null or negative, or a refusal,
// is an error and never none; digests missing or short are an error and never a file.
func TestAnAnswerThatDoesNotSayIsNone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	for _, answer := range []string{`{}`, `{"held":null}`, `{"held":-1}`, `{"error":"request"}`} {
		n, err := standIn(t, answer).Held(ctx)
		if !errors.Is(err, ErrControl) || n != 0 {
			t.Errorf("held answered %s: %d, %v; want ErrControl", answer, n, err)
		}
	}

	if n, err := standIn(t, `{"held":3}`).Held(ctx); err != nil || n != 3 {
		t.Errorf("held answered 3: %d, %v", n, err)
	}

	whole := strings.Repeat("ab", 32)

	for _, answer := range []string{`{}`, `{"applied":"` + whole + `"}`, `{"applied":"` + whole + `","restart":"abcd"}`,
		`{"applied":"zz","restart":"` + whole + `"}`, `{"error":"request"}`} {
		if _, _, err := standIn(t, answer).Applied(ctx); !errors.Is(err, ErrControl) {
			t.Errorf("applied answered %s: %v; want ErrControl", answer, err)
		}
	}

	full, restart, err := standIn(t, `{"applied":"`+whole+`","restart":"`+strings.Repeat("cd", 32)+`"}`).Applied(ctx)
	if err != nil || full[0] != 0xab || restart[0] != 0xcd {
		t.Errorf("applied answered both: %x %x, %v", full, restart, err)
	}
}

// THE GATEWAY SAYS THE FILE IT RUNS ON ITS OWN SOCKET (#2200): what its Applied gives, in hex.
func TestTheGatewaySaysTheFileItRuns(t *testing.T) {
	t.Parallel()

	r := newControlRig(t, ownAccount)

	if _, _, err := r.client.Applied(t.Context()); !errors.Is(err, ErrControl) {
		t.Errorf("a gateway with nothing to say of its file answered %v, want refused", err)
	}

	full, restart := sha256.Sum256([]byte("whole")), sha256.Sum256([]byte("rest"))
	s := &ControlServer{Registry: r.reg, Admit: ownAccount, Log: slog.New(slog.DiscardHandler),
		Applied: func() ([32]byte, [32]byte) { return full, restart }}

	ans := s.answer("uid:0", controlRequest{Op: opApplied})
	if got, err := controlAnswerErr(ans); err != nil || got.Applied != hexOf(full) || got.Restart != hexOf(restart) {
		t.Errorf("applied answered %+v, %v", got, err)
	}
}

func hexOf(b [32]byte) string {
	const digits = "0123456789abcdef"

	out := make([]byte, 0, 64)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}

	return string(out)
}
