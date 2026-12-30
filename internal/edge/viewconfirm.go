package edge

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"time"
)

// A PASSWORD A VIEWER TYPED REACHES ITS SITE ONLY ON THE EDGE'S YES, asked for just before it is given
// (guestbrowser's confirm.go). The engine asks on the view's own stream (kindConfirm); the edge reads the
// view's token, key and session again, and says yes on a stream of its own, by the question's word
// (kindConfirmed). It never says no: a view proved ended is ended, and one nobody could read is answered
// nothing, which the engine takes for no.

const (
	kindConfirm   byte = 'q'
	kindConfirmed byte = 'y'
	// kindAnswer is the viewer's answer to a dialog, a sign-in's among them.
	kindAnswer byte = 'a'

	// confirmWordLen is a question's word; confirmWithin how long a yes to it counts, as the engine holds it.
	confirmWordLen = 32
	confirmWithin  = 2 * time.Second
	// questionsAnAnswer is how often an engine asks for one answer of its viewer's at most, and
	// maxQuestions how many it may have left to ask: a guest that asks more is no engine of billet's, and
	// each question is a stream and a read of the ledger.
	questionsAnAnswer = 3
	maxQuestions      = 4 * questionsAnAnswer
)

// joinFrame is the edge's word that a view of input was admitted.
var joinFrame = engineFrame(kindJoin, []byte(`{"confirms":true}`))

// engineFrame is one frame in the engine's encoding.
func engineFrame(kind byte, payload []byte) []byte {
	out := make([]byte, 5, 5+len(payload))
	out[0] = kind
	binary.BigEndian.PutUint32(out[1:], uint32(len(payload)))

	return append(out, payload...)
}

// viewConfirms is what one view's engine may ask.
type viewConfirms struct {
	mu   sync.Mutex
	left int
	// one is held while a question is answered, however fast the engine asks.
	one chan struct{}
}

func newViewConfirms() *viewConfirms { return &viewConfirms{one: make(chan struct{}, 1)} }

// answering counts an answer of the viewer's, before it is sent.
func (c *viewConfirms) answering() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.left = min(c.left+questionsAnAnswer, maxQuestions)
}

// asked reads a question of n bytes from r and answers its word.
func (c *viewConfirms) asked(n int64, r io.Reader) ([]byte, error) {
	if n != confirmWordLen {
		return nil, errEngineFrame
	}

	word := make([]byte, n)
	if _, err := io.ReadFull(r, word); err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.left == 0 {
		return nil, errEngineFrame
	}

	c.left--

	return word, nil
}

// confirmView says yes to the question word while view ref stands, within the time a yes counts.
func (s *Server) confirmView(authority context.Context, ref ViewRef, c *viewConfirms, word []byte, ended func() bool) {
	by := time.Now().Add(confirmWithin)

	ctx, cancel := context.WithDeadline(authority, by)
	defer cancel()

	select {
	case c.one <- struct{}{}:
		defer func() { <-c.one }()
	case <-ctx.Done():
		return
	}

	// ASKED OF THE TIME ITSELF, since the context's own timer may not have run yet.
	if !time.Now().Before(by) || ended() {
		return
	}

	err := s.opts.Views.ConfirmView(ctx, ref, engineFrame(kindConfirmed, word), func() bool { return !ended() })

	switch {
	case err == nil || ended():
	case errors.Is(err, ErrViewEnded):
		// AS THE WATCH WOULD, once it read it.
		s.views.held.end(ref.ViewID)
	default:
		s.opts.Log.Warn("a live view could not be confirmed for a sign-in, which was not given", "error", err)
	}
}
