package lambdamicrovm

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
)

// silentStream is an engine that reads what it is sent and answers nothing until told, then
// one line; told at the test's end whatever the test did.
func silentStream(t *testing.T, answer chan struct{}) *streamConn {
	t.Helper()

	var once sync.Once

	t.Cleanup(func() { once.Do(func() { close(answer) }) })

	a, b := net.Pipe()
	opener := mux.Open(t.Context(), a, mux.Options{})
	acceptor := mux.Accept(t.Context(), b, mux.Options{}, func(context.Context, []byte) (io.ReadWriteCloser, error) {
		ours, theirs := net.Pipe()

		go func() {
			defer ours.Close()

			go func() { _, _ = io.Copy(io.Discard, ours) }() //nolint:errcheck // read until it ends

			<-answer
			_, _ = ours.Write([]byte("ok\n")) //nolint:errcheck // the test reads it
		}()

		return theirs, nil
	})

	t.Cleanup(func() {
		_ = opener.Close()
		_ = acceptor.Close()
		acceptor.Wait()
	})

	st, err := opener.Open(t.Context(), []byte("control"))
	if err != nil {
		t.Fatal(err)
	}

	return newStreamConn(st)
}

// A DEADLINE THAT PASSES ENDS A READ THAT WAITS, AS A TIMEOUT, and the stream with it.
func TestAPassedDeadlineEndsAStreamsReadAsATimeout(t *testing.T) {
	t.Parallel()

	c := silentStream(t, make(chan struct{}))

	if err := c.SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := c.Read(make([]byte, 1))
		done <- err
	}()

	select {
	case err := <-done:
		var ne net.Error
		if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
			t.Errorf("a read past its deadline answered %v, want a timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a read past its deadline never ended")
	}

	if err := c.SetDeadline(time.Time{}); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a stream a deadline ended took another: %v", err)
	}
}

// A TIMER THAT FIRES FOR A SETTING SINCE SUPERSEDED ENDS NOTHING, a cleared deadline's among them.
func TestAStaleDeadlinesTimerEndsNothing(t *testing.T) {
	t.Parallel()

	answer := make(chan struct{})
	c := silentStream(t, answer)

	if err := c.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	c.mu.Lock()
	first := c.armed
	c.mu.Unlock()

	if err := c.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}

	// THE FIRST SETTING'S TIMER, as if it fired just as it was stopped.
	c.expire(first)
	answer <- struct{}{}

	got := make([]byte, 3)
	if _, err := io.ReadFull(c, got); err != nil || string(got) != "ok\n" {
		t.Errorf("a stale timer ended the stream: %q %v", got, err)
	}
}

// THE EARLIER OF A READ AND A WRITE DEADLINE ENDS A READ THAT WAITS.
func TestTheEarlierDeadlineEndsAWait(t *testing.T) {
	t.Parallel()

	c := silentStream(t, make(chan struct{}))

	if err := c.SetReadDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if err := c.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() {
		_, err := c.Read(make([]byte, 1))
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("a read past the earlier deadline answered %v, want a timeout", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the earlier deadline ended nothing")
	}
}

// A DEADLINE MOVED OR CLEARED BEFORE IT PASSES ENDS NOTHING: the engine's answer is read.
func TestADeadlineMovedBeforeItPassesEndsNothing(t *testing.T) {
	t.Parallel()

	for name, move := range map[string]time.Time{"cleared": {}, "moved later": time.Now().Add(time.Hour)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answer := make(chan struct{})
			c := silentStream(t, answer)

			if err := c.SetDeadline(time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}

			c.mu.Lock()
			first := c.armed
			c.mu.Unlock()

			if err := c.SetDeadline(move); err != nil {
				t.Fatal(err)
			}

			// THE FIRST DEADLINE'S TIMER, as if it fired after the move: it ends nothing.
			c.expire(first)
			answer <- struct{}{}

			got := make([]byte, 3)
			if _, err := io.ReadFull(c, got); err != nil || string(got) != "ok\n" {
				t.Errorf("the answer after a deadline %s: %q %v", name, got, err)
			}
		})
	}
}

// A STREAM CLOSED TAKES NO DEADLINE, and a timer firing as it closed ends nothing more.
func TestAClosedStreamTakesNoDeadline(t *testing.T) {
	t.Parallel()

	c := silentStream(t, make(chan struct{}))

	if err := c.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	c.mu.Lock()
	armed := c.armed
	c.mu.Unlock()

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	c.expire(armed)

	c.mu.Lock()
	expired := c.expired
	c.mu.Unlock()

	if expired {
		t.Error("a timer firing as its stream closed marked it expired")
	}

	if err := c.SetDeadline(time.Now().Add(time.Hour)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("a closed stream took a deadline: %v", err)
	}
}
