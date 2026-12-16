package guestbrowser

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// THE FIRST FRAME READ AFTER A COMMIT OF THE CAST PAGE IS HELD (#2155): Chrome may send the old
// document's last frame after the commit, so the first is shown and takes no input, and the next is
// stamped a document of its own, so input aimed at the held frame never lands, then or later; what
// names the next frame does.
func TestTheFirstFrameAfterACommitTakesNoInput(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		h.navigated("S1")

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("maybe the old page"), 1), held)

		// SHOWN, under the commit's document.
		frame, ok := frameOf(holder)
		if !ok {
			t.Fatal("the first frame after a commit was not shown")
		}

		if meta, img := parseFrame(t, frame); string(img) != "maybe the old page" || meta.Doc != held {
			t.Fatalf("the held frame was shown as %q of document %d, want document %d", img, meta.Doc, held)
		}

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("on-the-held-frame"))

		next := h.frameDocOf("S1")
		if next == held {
			t.Fatalf("the second frame after a commit was stamped the held frame's document %d", held)
		}

		h.onFrame(ctx, "S1", frameParams(t, []byte("the new page"), 2), next)

		if frame, ok := frameOf(holder); !ok {
			t.Fatal("the second frame after a commit was not shown")
		} else if meta, _ := parseFrame(t, frame); meta.Doc != next {
			t.Fatalf("the second frame was shown as document %d, want %d", meta.Doc, next)
		}

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("aimed-at-the-held-frame"))
		h.dispatch(ctx, holder, inputTarget{"T1", next}, "Input.insertText", text("on-the-new-page"))

		// NOR ONCE THE HOLD'S BOUND HAS PASSED.
		time.Sleep(2 * firstFrameHold)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("late-on-the-held-frame"))

		if got := f.texts(); !slices.Equal(got, []string{"on-the-new-page"}) {
			t.Errorf("the page was typed %q, want only what named the frame after the held one", got)
		}
	})
}

// A HELD FRAME NO SECOND FOLLOWS TAKES INPUT AFTER ITS BOUND (#2155): a page that does not change
// sends one frame after its commit, which is its own, so its view is never left taking nothing.
func TestAHeldFrameNoSecondFollowsTakesInputAfterItsBound(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		h.navigated("S1")

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("a page that does not change"), 1), held)

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("within-the-bound"))

		time.Sleep(firstFrameHold)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("after-the-bound"))

		if got := f.texts(); !slices.Equal(got, []string{"after-the-bound"}) {
			t.Errorf("the page was typed %q, want only what came after the hold's bound", got)
		}
	})
}

// AN EARLIER HOLD'S BOUND RELEASES NO LATER ONE (#2155): a page that commits again within a held
// frame's bound holds its new first frame for a whole bound of its own.
func TestAnEarlierHoldsBoundReleasesNoLaterHold(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		h.navigated("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("first document"), 1), h.frameDocOf("S1"))

		time.Sleep(firstFrameHold / 2)
		synctest.Wait()

		h.navigated("S1")

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("second document"), 2), held)

		// PAST THE FIRST HOLD'S BOUND, WITHIN THE SECOND'S.
		time.Sleep(firstFrameHold/2 + firstFrameHold/4)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("within-its-own-bound"))

		time.Sleep(firstFrameHold / 2)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("after-its-own-bound"))

		if got := f.texts(); !slices.Equal(got, []string{"after-its-own-bound"}) {
			t.Errorf("the page was typed %q, want only what came after the second hold's own bound", got)
		}
	})
}

// A HOLD'S BOUND RELEASES NOTHING ONCE ITS CAST STARTED AGAIN (#2155): a cast started is no commit,
// and its page takes input once a frame of the new cast is shown, never at an earlier hold's bound.
func TestAHoldsBoundReleasesNothingOnceItsCastStartedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")

		holder, _ := h.join(true)
		synctest.Wait()
		show(t, ctx, h, "S1")

		text := func(s string) map[string]any { return map[string]any{"text": s} }

		h.navigated("S1")

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("held"), 1), held)

		// THE CAST STARTED AGAIN WITHIN THE HOLD'S BOUND, its frames not yet come.
		h.mu.Lock()
		h.castLocked("S1")
		h.mu.Unlock()

		time.Sleep(2 * firstFrameHold)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held}, "Input.insertText", text("before-a-frame-of-the-cast"))

		if got := f.texts(); len(got) != 0 {
			t.Errorf("the page was typed %q before a frame of its new cast was shown", got)
		}
	})
}

// NOTHING IS HELD BUT THE CAST PAGE'S FIRST FRAME AFTER ITS COMMIT (#2155): a page committed while
// another is cast holds nothing, and a cast started is no commit.
func TestOnlyTheCastPagesCommitHoldsAFrame(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)

		h.addPage("S1", "T1", "https://a.example/", "")
		h.addPage("S2", "T2", "https://b.example/", "")

		_, _ = h.join(true)
		synctest.Wait()

		h.mu.Lock()
		casting := h.casting
		h.mu.Unlock()

		other := "S1"
		if casting == "S1" {
			other = "S2"
		}

		holdOf := func(session string) frameHold {
			h.mu.Lock()
			defer h.mu.Unlock()

			i := slices.IndexFunc(h.pages, func(p livePage) bool { return p.session == session })

			return h.pages[i].hold
		}

		h.navigated(other)

		if got := holdOf(other); got != holdNone {
			t.Errorf("a commit of a page not cast holds %d", got)
		}

		h.navigated(casting)

		if got := holdOf(casting); got != holdFirst {
			t.Fatalf("a commit of the cast page holds %d, want its first frame held", got)
		}

		h.mu.Lock()
		h.castLocked(casting)
		h.mu.Unlock()

		if got := holdOf(casting); got != holdNone {
			t.Errorf("a cast started holds %d, want nothing", got)
		}

		show(t, ctx, h, casting)
	})
}
