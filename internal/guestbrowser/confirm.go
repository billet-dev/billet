package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// A PASSWORD A PERSON TYPED IS GIVEN TO ITS SITE ONLY ONCE THE EDGE SAYS THEY MAY STILL ACT. A site
// asks for it when its page has loaded again, so it is asked about then and not as it is typed: as each is
// about to be given the engine asks its viewer's edge (kindConfirm), which reads the view's access again
// and says yes (kindConfirmed). NO ANSWER IS NO, and nothing else says it.
//
// THE YES COMES ON A CONNECTION OF ITS OWN, since the viewer's own may wait unread behind its
// inputs. What makes it the answer to one question is that question's word, 128 random bits that only the viewer's
// edge was told, which is taken out as it is answered: one to a question over, or said twice, is none.
//
// AN EDGE THAT DID NOT SAY IT ANSWERS (joinWord) is asked nothing.

const (
	// confirmHolds is how long after it was asked a yes holds: a write whose turn comes later asks
	// again, as does a question nobody answered by then. confirmWait is how long all of that may take
	// for one password: as long as one input to Chrome may, since a frame's holds the input meanwhile, and for
	// as long as Chrome then takes, whoever types. So the edge is asked at most three times for one, which is
	// what it answers (its questionsAnAnswer).
	confirmHolds = 2 * time.Second
	confirmWait  = inputCallBound
	// pictureHeld is how long a question's viewer is sent no picture at most, and pictureEvery how often it is
	// sent one after that, until the question is over.
	pictureHeld  = 2 * time.Second
	pictureEvery = time.Second
	// confirmWordLen is a question's word, in lower-case hex.
	confirmWordLen = 32
	// maxJoinWord bounds what the edge says as it joins its viewer.
	maxJoinWord = 256
	// maxAnswers is how many connections the input port takes beside its viewers' for answers alone.
	maxAnswers = 4
)

var (
	errNotConfirmed = errors.New("guestbrowser: the edge did not say that the viewer may still act")
	errViewerOver   = errors.New("guestbrowser: the viewer may no longer act")
)

// joinWord is kindJoin's payload, empty from an edge that says nothing.
type joinWord struct {
	// Confirms is an edge that answers kindConfirm.
	Confirms bool `json:"confirms"`
}

// questions are those asked and not answered, each by its word.
type questions struct {
	mu   sync.Mutex
	open map[string]chan struct{}
}

// ask opens a question, and returns what its yes closes and what forgets it.
func (q *questions) ask() (string, <-chan struct{}, func(), error) {
	word, err := newLaunch()
	if err != nil {
		return "", nil, nil, err
	}

	yes := make(chan struct{})

	q.mu.Lock()
	defer q.mu.Unlock()

	if q.open == nil {
		q.open = map[string]chan struct{}{}
	}

	q.open[word] = yes

	return word, yes, func() {
		q.mu.Lock()
		defer q.mu.Unlock()

		delete(q.open, word)
	}, nil
}

// yes answers the question whose word is word, if one is open.
func (q *questions) yes(word string) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if asked := q.open[word]; asked != nil {
		delete(q.open, word)
		close(asked)
	}
}

// holdPictures begins what has v sent few pictures (pictureHeld), and returns what ends it.
func (v *viewer) holdPictures() func() {
	if v.asking.Add(1) == 1 {
		v.holds.Add(1)
	}

	return func() {
		v.asking.Add(-1)

		select {
		case v.asked <- struct{}{}:
		default:
		}
	}
}

// confirm asks v's edge whether v may still act, until end at most, and answers until when its yes holds.
// Never with the hub's lock held.
func (h *hub) confirm(ctx context.Context, v *viewer, end time.Time) (time.Time, error) {
	for {
		until := time.Now().Add(confirmHolds)

		// ALL OF IT IS OVER BY end, the write on a yes that came just before it too.
		if until.After(end) {
			until = end
		}

		if !time.Now().Before(until) {
			return time.Time{}, errNotConfirmed
		}

		if yes, err := h.askOnce(ctx, v, until); yes || err != nil {
			return until, err
		}
	}
}

// askOnce asks v's edge once, and says whether it said yes by until.
func (h *hub) askOnce(ctx context.Context, v *viewer, until time.Time) (bool, error) {
	word, yes, forget, err := h.questions.ask()
	if err != nil {
		return false, err
	}
	defer forget()

	v.sendCtrl(frameBytes(kindConfirm, []byte(word)))

	late := time.NewTimer(time.Until(until))
	defer late.Stop()

	select {
	case <-v.act.gone:
		return false, errViewerOver
	case <-ctx.Done():
		return false, ctx.Err()
	case <-late.C:
		return false, nil
	case <-yes:
		return true, nil
	}
}

// inputPlaces are the input port's places. ANSWERS HAVE A FEW OF THEIR OWN, so neither views nor other
// answers leave a person's password without one, and an answer never takes a view's.
type inputPlaces struct {
	mu             sync.Mutex
	views, answers int
}

// inputPlace is a connection's place among them.
type inputPlace struct {
	of     *inputPlaces
	answer bool
}

// take is a place for a connection that has said nothing yet: a view's while there is one, and otherwise
// an answer's, or nil.
func (p *inputPlaces) take() *inputPlace {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch {
	case p.views < maxInputViewers+pendingViewers:
		p.views++

		return &inputPlace{of: p}
	case p.answers < maxAnswers:
		p.answers++

		return &inputPlace{of: p, answer: true}
	}

	return nil
}

// answers moves a connection that says it is an answer to an answer's place, and says whether there was one.
func (p *inputPlace) answers() bool {
	p.of.mu.Lock()
	defer p.of.mu.Unlock()

	switch {
	case p.answer:
	case p.of.answers >= maxAnswers:
		return false
	default:
		p.of.views--
		p.of.answers++
		p.answer = true
	}

	return true
}

func (p *inputPlace) leave() {
	p.of.mu.Lock()
	defer p.of.mu.Unlock()

	if p.answer {
		p.of.answers--
	} else {
		p.of.views--
	}
}

// answered reads the rest of an answer, whose first byte was read, by its connection's deadline.
func (h *hub) answered(conn net.Conn) {
	kind, payload, err := readLiveFrame(conn, confirmWordLen)
	if err == nil && kind == kindConfirmed {
		h.questions.yes(string(payload))
	}
}

// joins reads the rest of the edge's word that a view was admitted, and says whether that edge answers.
func joins(conn io.Reader) (bool, error) {
	_, payload, err := readLiveFrame(conn, maxJoinWord)
	if err != nil {
		return false, err
	}

	var word joinWord

	return len(payload) > 0 && json.Unmarshal(payload, &word) == nil && word.Confirms, nil
}
