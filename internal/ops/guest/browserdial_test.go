package guest

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// engineAt listens as the engine's control socket in a directory of its own and answers each
// connection with serve.
func engineAt(t *testing.T, serve func(net.Conn)) string {
	t.Helper()

	dir, err := os.MkdirTemp("/tmp", "gbd") //nolint:usetesting // a Unix socket's path bound
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, guestbrowser.FreshControlSocket))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				serve(c)
			}()
		}
	}()

	return dir
}

// dialWith runs a dial of the control socket in dir with stdin, lingering linger, and answers
// what it wrote and how it ended.
func dialWith(t *testing.T, dir string, stdin io.Reader, linger time.Duration) (string, error) {
	t.Helper()

	var out bytes.Buffer

	env := cli.Env{Stdin: stdin, Stdout: &out, Stderr: io.Discard, Getenv: func(string) string { return "" }}
	err := dialSocket(t.Context(), env, []string{guestbrowser.FreshControlSocket}, dir, linger)

	return out.String(), err
}

// A DIAL JOINS ITS CALLER TO THE ENGINE AND TELLS THE ENGINE WHEN THE CALLER IS DONE: an engine
// that answers only once its caller's side ends hears that end, and its answer reaches the caller.
func TestADialTellsTheEngineItsCallerIsDone(t *testing.T) {
	t.Parallel()

	dir := engineAt(t, func(c net.Conn) {
		got, err := io.ReadAll(c)
		if err != nil {
			return
		}

		if _, err := c.Write(append([]byte("heard "), got...)); err != nil {
			return
		}
	})

	out, err := dialWith(t, dir, strings.NewReader("hello"), time.Minute)
	if err != nil || out != "heard hello" {
		t.Errorf("dial = %q, %v; want the engine's answer to what it heard", out, err)
	}
}

// A DIAL ENDS WHEN THE ENGINE ENDS ITS SIDE, though its caller is still there.
func TestADialEndsWhenTheEngineDoes(t *testing.T) {
	t.Parallel()

	dir := engineAt(t, func(c net.Conn) {
		if _, err := c.Write([]byte("bye")); err != nil {
			return
		}
	})

	stdin, held := io.Pipe()
	t.Cleanup(func() { _ = held.Close() })

	type result struct {
		out string
		err error
	}

	done := make(chan result, 1)

	go func() {
		out, err := dialWith(t, dir, stdin, time.Minute)
		done <- result{out, err}
	}()

	select {
	case r := <-done:
		if r.err != nil || r.out != "bye" {
			t.Errorf("dial = %q, %v; want the engine's last word and no error", r.out, r.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a dial outlived the engine's side")
	}
}

// A DIAL WHOSE CALLER HAS ENDED ENDS, though the engine keeps its side open: it lingers no longer
// than its bound.
func TestADialWhoseCallerEndedLingersNoLongerThanItsBound(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	dir := engineAt(t, func(net.Conn) { <-release })

	done := make(chan error, 1)

	go func() {
		_, err := dialWith(t, dir, strings.NewReader(""), 100*time.Millisecond)
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a dial past its linger: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a dial whose caller ended outlived its linger of 100ms")
	}
}

// A DIAL REACHES THE FRESH ENGINE'S FOUR SOCKETS AND NOTHING ELSE, and says when the engine is not
// there.
func TestADialReachesOnlyTheEnginesSockets(t *testing.T) {
	t.Parallel()

	dir := engineAt(t, func(net.Conn) {})

	if err := os.WriteFile(filepath.Join(dir, "other"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{nil, {"other"}, {"../" + guestbrowser.FreshControlSocket}, {"control", "cdp"}} {
		var out bytes.Buffer

		env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

		err := dialSocket(t.Context(), env, args, dir, time.Second)
		if err == nil || !strings.Contains(err.Error(), "usage:") && !strings.Contains(err.Error(), "unexpected argument") {
			t.Errorf("dial %q: %v, want refused before anything is dialled", args, err)
		}
	}

	if _, err := dialWith(t, t.TempDir(), strings.NewReader(""), time.Second); err == nil ||
		!strings.Contains(err.Error(), "the engine's control") {
		t.Errorf("a dial of an engine that is not there: %v, want it said", err)
	}
}

// A DIAL LINGERS FOR WHAT THE ENGINE STILL SAYS once its caller has ended: an engine that answers a
// moment after the caller's last word is heard.
func TestADialLingersForTheEnginesLastWord(t *testing.T) {
	t.Parallel()

	dir := engineAt(t, func(c net.Conn) {
		if _, err := io.ReadAll(c); err != nil {
			return
		}

		time.Sleep(200 * time.Millisecond)

		if _, err := c.Write([]byte("late")); err != nil {
			return
		}
	})

	out, err := dialWith(t, dir, strings.NewReader("hi"), time.Minute)
	if err != nil || out != "late" {
		t.Errorf("dial = %q, %v; want the engine's late answer", out, err)
	}
}

// failingCaller is a caller's side that fails at its first read, saying so on failed.
type failingCaller struct {
	failed chan struct{}
	once   sync.Once
}

func (f *failingCaller) Read([]byte) (int, error) {
	f.once.Do(func() { close(f.failed) })

	return 0, errors.New("the caller's input broke")
}

// AN ENGINE THAT ANSWERS AFTER ITS CALLER'S SIDE FAILED STILL GETS ITS ANSWER TO THE CALLER, as a
// refusal mid-transfer does: the caller's side fails first, and the engine's word, sent after,
// is read within the dial's linger, its failure said beside it.
func TestADialCarriesTheEnginesRefusalPastAFailedCaller(t *testing.T) {
	t.Parallel()

	caller := &failingCaller{failed: make(chan struct{})}

	dir := engineAt(t, func(c net.Conn) {
		<-caller.failed

		// THE DIAL HAS TAKEN THE CALLER'S FAILURE by now, and waits on the engine.
		time.Sleep(200 * time.Millisecond)

		if _, err := c.Write([]byte("refused")); err != nil {
			return
		}
	})

	out, err := dialWith(t, dir, caller, time.Minute)
	if out != "refused" || err == nil || !strings.Contains(err.Error(), "the caller's side") {
		t.Errorf("dial = %q, %v; want the engine's refusal beside the caller's side's failure", out, err)
	}
}
