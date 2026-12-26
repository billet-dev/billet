package microvmbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/httptransport"
	"github.com/billet-dev/billet/internal/relay/mux"
	"github.com/billet-dev/billet/internal/websocket"
)

// Dial is the node's half: one connection of class to the bridge at url (wss://, the
// MicroVM's endpoint and Path), header carrying the endpoint's token, admitted on secret.
// It answers the connection's multiplexer, on which the node opens streams by their Stream,
// once the bridge welcomed it: ErrRefused for a secret the bridge refused, ErrMalformed for
// a hello it does not read, and any other failure as could-not-tell. A redirect is never
// followed, since the token and the secret would go with it. ctx bounds the dial and, after
// it, the connection's life.
func Dial(ctx context.Context, url string, header http.Header, client *http.Client, class Class,
	secret [SecretSize]byte, opts Options,
) (*mux.Session, error) {
	if !strings.HasPrefix(url, "wss://") {
		return nil, errors.New("microvmbridge: the bridge is reached over wss:// only")
	}

	held := &http.Client{Transport: httptransport.Shared()}
	if client != nil {
		copied := *client
		held = &copied
	}

	held.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	stream, resp, err := websocket.Dial(ctx, url, Subprotocol, header, held)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()

			return nil, fmt.Errorf("microvmbridge: the endpoint answered %d", resp.StatusCode)
		}

		return nil, fmt.Errorf("microvmbridge: dial: %w", err)
	}

	hello := make([]byte, 0, helloSize)
	hello = append(hello, helloVersion, byte(class))
	hello = append(hello, secret[:]...)

	if err := welcomed(ctx, stream, hello, opts.helloWait()); err != nil {
		// CLOSED BEHIND THE ANSWER: a close's handshake with a bridge that stopped
		// answering waits out its own bound, which the caller should not.
		go func() { _ = stream.Close() }()

		return nil, err
	}

	return mux.Open(ctx, stream, opts.mux()), nil
}

// welcomed sends hello and waits, within wait, for the bridge's welcome.
func welcomed(ctx context.Context, stream io.ReadWriteCloser, hello []byte, wait time.Duration) error {
	answered := make(chan error, 1)

	go func() {
		if _, err := stream.Write(hello); err != nil {
			answered <- err

			return
		}

		var got [1]byte
		if _, err := io.ReadFull(stream, got[:]); err != nil {
			answered <- err

			return
		}

		if got[0] != welcome {
			answered <- fmt.Errorf("microvmbridge: the bridge answered %d, not its welcome", got[0])

			return
		}

		answered <- nil
	}()

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case err := <-answered:
		switch {
		case err == nil:
			return nil
		case websocket.CloseCode(err) == CloseRefused:
			return ErrRefused
		case websocket.CloseCode(err) == CloseMalformed:
			return ErrMalformed
		default:
			return fmt.Errorf("microvmbridge: the hello: %w", err)
		}
	case <-timer.C:
		return fmt.Errorf("microvmbridge: no welcome within %s", wait)
	case <-ctx.Done():
		return ctx.Err()
	}
}
