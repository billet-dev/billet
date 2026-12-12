package lambdamicrovm

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/relay/mux"
)

// silentStream is an engine that reads what it is sent and answers nothing until told, then
// one line.
func silentStream(t *testing.T, answer <-chan struct{}) *streamConn {
	t.Helper()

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

// A DEADLINE MOVED OR CLEARED BEFORE IT PASSES ENDS NOTHING: the engine's answer is read.
func TestADeadlineMovedBeforeItPassesEndsNothing(t *testing.T) {
	t.Parallel()

	for name, move := range map[string]time.Time{"cleared": {}, "moved later": time.Now().Add(time.Hour)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answer := make(chan struct{})
			c := silentStream(t, answer)

			if err := c.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}

			if err := c.SetDeadline(move); err != nil {
				t.Fatal(err)
			}

			time.Sleep(300 * time.Millisecond)
			close(answer)

			got := make([]byte, 3)
			if _, err := io.ReadFull(c, got); err != nil || string(got) != "ok\n" {
				t.Errorf("the answer after a deadline %s: %q %v", name, got, err)
			}
		})
	}
}
