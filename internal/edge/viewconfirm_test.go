package edge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/websocket"
)

// asksAfter opens a view, has its viewer send answers answers to a dialog and its engine ask by each of
// words, and returns the viewer's end.
func asksAfter(t *testing.T, vr *viewRig, answers int, words ...string) *websocket.Stream {
	t.Helper()

	s, err := vr.open(t, viewToken)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	engine := vr.engineEnd(t)

	if vr.views.input {
		want := slices.Clone(joinFrame)

		for range answers {
			sent := frame(kindAnswer, `{"n":1}`)
			want = append(want, sent...)

			if _, err := s.Write(sent); err != nil {
				t.Fatal(err)
			}
		}

		got := make([]byte, len(want))
		if _, err := io.ReadFull(engine, got); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("the engine was sent %q (%v)", got, err)
		}
	}

	go func() {
		for _, w := range words {
			_, _ = engine.Write(frame(kindConfirm, w)) //nolint:errcheck // a view that ends reads no more
		}
	}()

	return s
}

// THE EDGE SAYS YES ONLY OF A VIEW THAT STANDS, by the question's own word, read as it is asked; a view
// proved ended is ended there and then, and one nobody could read goes on, answered nothing. Its viewer is
// never shown the question.
func TestAViewsEngineIsAnsweredOnlyWhileItStands(t *testing.T) {
	t.Parallel()

	word := strings.Repeat("a1", confirmWordLen/2)

	for name, c := range map[string]struct {
		err error
		// code is what the view closes with, or 0 for one that goes on.
		code int
	}{
		"it stands":  {nil, 0},
		"it ended":   {ErrViewEnded, websocket.CloseAuthorisationEnded},
		"not read":   {errors.New("no ledger"), 0},
		"moved away": {ErrViewMoved, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, true)
			asked := make(chan []byte, 1)
			vr.views.confirm = func(ctx context.Context, ref ViewRef, sent []byte, still func() bool) error {
				by, bounded := ctx.Deadline()
				if ref.ViewID != "v1" || ref.KeyID != keyID || !still() || !bounded || time.Until(by) > confirmWithin {
					t.Errorf("asked of %+v, standing %v, until %v", ref, still(), by)
				}

				asked <- slices.Clone(sent)

				return c.err
			}

			s := asksAfter(t, vr, 1, word)

			if got, want := <-asked, frame(kindConfirmed, word); !bytes.Equal(got, want) {
				t.Errorf("answered %q, want %q", got, want)
			}

			if c.code != 0 {
				if _, err := io.Copy(io.Discard, s); websocket.CloseCode(err) != c.code {
					t.Errorf("the view closed with %v, want %d", err, c.code)
				}

				return
			}

			after := frame('i', `{"held":true}`)

			go func() { _, _ = vr.engineEnd(t).Write(after) }() //nolint:errcheck // the viewer's read says

			toldOfSession(t, s, false)
			readFrame(t, s, after, "after a question")
		})
	}
}

// A GUEST ASKS NO MORE THAN ITS PERSON ANSWERED, and only in its engine's own words: anything else ends
// the view as a relay lost.
func TestAnEngineAsksOnlyForWhatItsViewerAnswered(t *testing.T) {
	t.Parallel()

	word := strings.Repeat("0", confirmWordLen)

	for name, c := range map[string]struct {
		answers int
		words   []string
		// said is how many are answered before the view ends.
		said int
	}{
		"nothing was answered": {0, []string{word}, 0},
		"one too many":         {1, slices.Repeat([]string{word}, questionsAnAnswer+1), questionsAnAnswer},
		"many answers":         {20, slices.Repeat([]string{word}, maxQuestions+1), maxQuestions},
		"a word too short":     {1, []string{word[1:]}, 0},
		"a word too long":      {1, []string{word + "0"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			vr := newViewRig(t, true)
			said := make(chan struct{}, 2*maxQuestions)
			vr.views.confirm = func(context.Context, ViewRef, []byte, func() bool) error {
				said <- struct{}{}

				return nil
			}

			s := asksAfter(t, vr, c.answers, c.words...)

			if _, err := io.Copy(io.Discard, s); websocket.CloseCode(err) != websocket.CloseRelayLost {
				t.Errorf("the view closed with %v, want its relay lost", err)
			}

			// ONE ASKED JUST BEFORE THE END may be answered nothing.
			if n := len(said); n > c.said {
				t.Errorf("%d questions were answered, want at most %d", n, c.said)
			}
		})
	}
}

// NOTHING BUT AN ANSWER IS WORTH A QUESTION: a viewer who types gives their engine none.
func TestAnEngineAsksNothingForWhatItsViewerTyped(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, true)
	vr.views.confirm = func(context.Context, ViewRef, []byte, func() bool) error {
		t.Error("a question was answered for a viewer who answered nothing")

		return nil
	}

	s := asksAfter(t, vr, 0)
	engine := vr.engineEnd(t)
	typed := frame('t', `{"page":"T1","doc":1,"text":"a"}`)

	if _, err := s.Write(typed); err != nil {
		t.Fatal(err)
	}

	got := make([]byte, len(typed))
	if _, err := io.ReadFull(engine, got); err != nil || !bytes.Equal(got, typed) {
		t.Fatalf("the engine was sent %q (%v)", got, err)
	}

	go func() {
		_, _ = engine.Write(frame(kindConfirm, strings.Repeat("0", confirmWordLen))) //nolint:errcheck // a view that ends reads no more
	}()

	if _, err := io.Copy(io.Discard, s); websocket.CloseCode(err) != websocket.CloseRelayLost {
		t.Errorf("the view closed with %v, want its relay lost", err)
	}
}

// THE EDGE COUNTS AS THE ENGINE DOES, which asks three times for one answer, a yes to each good for two seconds
// (guestbrowser's TestAnEngineAsksWhatTheEdgeAllows holds that side to the same numbers): one that allowed fewer would end the view of an honest engine.
func TestTheEdgeAllowsWhatAnEngineAsks(t *testing.T) {
	t.Parallel()

	if confirmWithin != 2*time.Second || questionsAnAnswer != 3 {
		t.Errorf("a yes counts for %v and an answer is worth %d questions, want 2s and 3", confirmWithin, questionsAnAnswer)
	}
}

// ALL THAT AN ANSWER IS WORTH may be asked, and as many answers' as may be saved up, and the view goes on.
func TestAViewGoesOnWhileItsEngineAsksWhatItMay(t *testing.T) {
	t.Parallel()

	for answers, may := range map[int]int{1: questionsAnAnswer, 20: maxQuestions} {
		vr := newViewRig(t, true)
		said := make(chan struct{}, maxQuestions)
		vr.views.confirm = func(context.Context, ViewRef, []byte, func() bool) error {
			said <- struct{}{}

			return nil
		}

		s := asksAfter(t, vr, answers, slices.Repeat([]string{strings.Repeat("0", confirmWordLen)}, may)...)

		for i := range may {
			select {
			case <-said:
			case <-time.After(30 * time.Second):
				t.Fatalf("%d answers: %d questions were answered, want %d", answers, i, may)
			}
		}

		if _, err := s.Write(frame(kindAnswer, `{"n":1}`)); err != nil {
			t.Errorf("%d answers: the view ended: %v", answers, err)
		}

		got := make([]byte, 5)
		if _, err := io.ReadFull(vr.engineEnd(t), got); err != nil || got[0] != kindAnswer {
			t.Errorf("%d answers: the engine was sent %q after them (%v)", answers, got, err)
		}
	}
}

// A VIEW THAT ONLY WATCHES IS NEVER ASKED ABOUT: its engine's question is a kind nobody reads.
func TestAViewThatOnlyWatchesIsNeverConfirmed(t *testing.T) {
	t.Parallel()

	vr := newViewRig(t, false)
	vr.views.confirm = func(context.Context, ViewRef, []byte, func() bool) error {
		t.Error("a view that only watches was confirmed")

		return nil
	}

	s := asksAfter(t, vr, 0)
	after := frame('i', `{"held":false}`)
	engine := vr.engineEnd(t)

	// THE QUESTION FIRST, on one goroutine: the frame after it shows that the view goes on.
	go func() {
		_, _ = engine.Write(append(frame(kindConfirm, strings.Repeat("0", confirmWordLen)), after...)) //nolint:errcheck // the viewer's read says
	}()

	toldOfSession(t, s, false)
	readFrame(t, s, after, "after a question")
}

// ONE QUESTION A VIEW AT A TIME, each for as long as a yes to it counts from when it was asked: one that
// waited past that behind another is not answered at all, nor is one whose view ended meanwhile.
func TestQuestionsAreAnsweredInTurnAndInTime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		vr := newOfflineViewRig(t, t.Context(), true)

		confirms := newViewConfirms()

		var (
			answered atomic.Int64
			over     atomic.Bool
		)

		vr.views.confirm = func(ctx context.Context, _ ViewRef, _ []byte, _ func() bool) error {
			answered.Add(1)

			<-ctx.Done()

			return ctx.Err()
		}

		ask := func() {
			go vr.srv.confirmView(t.Context(), ViewRef{ViewID: "v1"}, confirms, make([]byte, confirmWordLen), over.Load)
		}

		ask()
		synctest.Wait()
		ask()
		time.Sleep(confirmWithin / 2)
		ask()
		synctest.Wait()

		if answered.Load() != 1 {
			t.Fatalf("%d were answered at once, want 1", answered.Load())
		}

		time.Sleep(confirmWithin / 2)
		synctest.Wait()

		if answered.Load() != 2 {
			t.Fatalf("%d were answered, want the one still in time", answered.Load())
		}

		ask()

		over.Store(true)

		time.Sleep(confirmWithin)
		synctest.Wait()

		if answered.Load() != 2 {
			t.Error("a view that ended was confirmed")
		}
	})
}

// TWO ASKED AT ONE INSTANT leave the second no time once the first has taken all of it, whichever of its turn and
// its end is seen first.
func TestAQuestionWhoseTurnComesAsItsTimeEndsIsNotAnswered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		vr := newOfflineViewRig(t, t.Context(), true)

		var answered atomic.Int64

		vr.views.confirm = func(ctx context.Context, _ ViewRef, _ []byte, _ func() bool) error {
			answered.Add(1)

			<-ctx.Done()

			return ctx.Err()
		}

		const views = 64

		for range views {
			confirms := newViewConfirms()

			for range 2 {
				go vr.srv.confirmView(t.Context(), ViewRef{ViewID: "v1"}, confirms, make([]byte, confirmWordLen), func() bool { return false })
			}
		}

		time.Sleep(confirmWithin)
		synctest.Wait()

		if got := answered.Load(); got != views {
			t.Errorf("%d were answered, want the first of each view's %d", got, views)
		}
	})
}

// A VIEW THAT ENDS WHILE THE LEDGER IS ASKED is known to have ended before the yes is written.
func TestAQuestionIsToldThatItsViewEndedMeanwhile(t *testing.T) {
	t.Parallel()

	vr := newOfflineViewRig(t, t.Context(), true)

	over, asked := false, false
	vr.views.confirm = func(_ context.Context, _ ViewRef, _ []byte, still func() bool) error {
		asked = true

		if !still() {
			t.Error("a view that stands was said to have ended")
		}

		over = true

		if still() {
			t.Error("a view that ended was said to stand")
		}

		return nil
	}

	vr.srv.confirmView(t.Context(), ViewRef{ViewID: "v1"}, newViewConfirms(), make([]byte, confirmWordLen), func() bool { return over })

	if !asked {
		t.Error("nothing was asked")
	}
}
