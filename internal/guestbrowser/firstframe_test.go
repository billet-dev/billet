package guestbrowser

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// heldPage is a hub casting S1, at document one, a holder of input joined, a frame shown; and the
// text typed so far.
func heldPage(t *testing.T) (*hub, context.Context, *viewer, *fakeCaller) {
	t.Helper()

	f := &fakeCaller{}
	h, ctx := startedHub(t, f)

	h.addPage("S1", "T1", "https://a.example/", "")

	holder, _ := h.join(true)
	synctest.Wait()
	show(t, ctx, h, "S1")

	return h, ctx, holder, f
}

func typed(s string) map[string]any { return map[string]any{"text": s} }

// THE FIRST FRAME READ AFTER A COMMIT OF THE CAST PAGE IS HELD (#2155): Chrome may send the old
// document's last frame after the commit, so the first is shown and takes no input, and the next is
// stamped a document of its own, so input aimed at the held frame never lands, then or later; what
// names the next frame does.
func TestTheFirstFrameAfterACommitTakesNoInput(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, holder, f := heldPage(t)

		h.navigated("S1", "F1", "L1", false)

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("maybe the old page"), 1), held)

		// SHOWN, under the commit's document.
		frame, ok := frameOf(holder)
		if !ok {
			t.Fatal("the first frame after a commit was not shown")
		}

		meta, img := parseFrame(t, frame)
		if string(img) != "maybe the old page" || meta.Doc != held.doc {
			t.Fatalf("the held frame was shown as %q of document %d, want document %d", img, meta.Doc, held.doc)
		}

		made := meta.Made

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("on-the-held-frame"))

		next := h.frameDocOf("S1")
		if next == held {
			t.Fatalf("the second frame after a commit was stamped the held frame's document %d", held.doc)
		}

		h.onFrame(ctx, "S1", frameParams(t, []byte("the new page"), 2), next)

		if frame, ok := frameOf(holder); !ok {
			t.Fatal("the second frame after a commit was not shown")
		} else if meta, _ := parseFrame(t, frame); meta.Doc != next.doc {
			t.Fatalf("the second frame was shown as document %d, want %d", meta.Doc, next.doc)
		} else if meta.Made != made || made == 0 {
			t.Errorf("one document was shown as made %d and then %d, want one number for as long as it is loaded", made, meta.Made)
		}

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("aimed-at-the-held-frame"))
		h.dispatch(ctx, holder, inputTarget{"T1", next.doc}, "Input.insertText", typed("on-the-new-page"))

		// NOR ONCE ITS DOCUMENT HAS PAINTED, OR ITS CAP HAS PASSED.
		h.painted("S1", "F1", "L1")
		time.Sleep(firstFrameCap + firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("late-on-the-held-frame"))

		if got := f.texts(); !slices.Equal(got, []string{"on-the-new-page"}) {
			t.Errorf("the page was typed %q, want only what named the frame after the held one", got)
		}
	})
}

// A HELD FRAME NO SECOND FOLLOWS TAKES INPUT ONCE ITS DOCUMENT HAS PAINTED (#2191): a page that does
// not change sends one frame after its commit, which takes input firstPaintMargin after its main
// frame's first paint is read, whether that is read before the frame or after it.
func TestAHeldFrameTakesInputOnceItsDocumentHasPainted(t *testing.T) {
	t.Parallel()

	for name, paintFirst := range map[string]bool{"paint read after the frame": false,
		"paint read before the frame": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, ctx, holder, f := heldPage(t)

				h.navigated("S1", "F1", "L1", false)

				if paintFirst {
					h.painted("S1", "F1", "L1")
				}

				held := h.frameDocOf("S1")
				h.onFrame(ctx, "S1", frameParams(t, []byte("a page that does not change"), 1), held)

				if !paintFirst {
					// AN IFRAME'S FIRST PAINT IS NOT ITS PAGE'S, NOR ANOTHER PAGE'S.
					h.painted("S1", "F2", "L1")
					h.painted("S9", "F1", "L1")
					time.Sleep(2 * firstPaintMargin)
					synctest.Wait()

					h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("before-its-paint"))

					h.painted("S1", "F1", "L1")
				}

				time.Sleep(firstPaintMargin / 2)
				synctest.Wait()

				h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("within-the-margin"))

				time.Sleep(firstPaintMargin / 2)
				synctest.Wait()

				h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("after-the-margin"))

				if got := f.texts(); !slices.Equal(got, []string{"after-the-margin"}) {
					t.Errorf("the page was typed %q, want only what came after its paint's margin", got)
				}
			})
		})
	}
}

// A DOCUMENT RESTORED FROM THE BACK-FORWARD CACHE HAS PAINTED (#2191): it says no first paint again,
// so its held frame takes input firstPaintMargin after it is read, never left waiting for the cap.
func TestARestoredDocumentsHeldFrameWaitsOnlyItsMargin(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, holder, f := heldPage(t)

		h.navigated("S1", "F1", "L1", true)

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("restored"), 1), held)

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("on-the-held-frame"))

		time.Sleep(firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("after-the-margin"))

		if got := f.texts(); !slices.Equal(got, []string{"after-the-margin"}) {
			t.Errorf("the page was typed %q, want only what came after the restored frame's margin", got)
		}
	})
}

// A HELD FRAME WHOSE DOCUMENT'S PAINT IS NEVER READ TAKES INPUT AT THE CAP (#2191), so a view is
// never left taking nothing.
func TestAHeldFrameWithNoPaintTakesInputAtTheCap(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, holder, f := heldPage(t)

		h.navigated("S1", "F1", "L1", false)

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("no paint said"), 1), held)

		time.Sleep(firstFrameCap - firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("before-the-cap"))

		time.Sleep(firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("at-the-cap"))

		if got := f.texts(); !slices.Equal(got, []string{"at-the-cap"}) {
			t.Errorf("the page was typed %q, want only what came at the cap", got)
		}
	})
}

// AN EARLIER HOLD'S RELEASE RELEASES NO LATER ONE (#2155, #2191): a page that commits again within a
// held frame's margin holds its new first frame until its own document has painted.
func TestAnEarlierHoldsReleaseReleasesNoLaterHold(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, holder, f := heldPage(t)

		h.navigated("S1", "F1", "L1", false)
		h.onFrame(ctx, "S1", frameParams(t, []byte("first document"), 1), h.frameDocOf("S1"))
		h.painted("S1", "F1", "L1")

		time.Sleep(firstPaintMargin / 2)
		synctest.Wait()

		h.navigated("S1", "F1", "L2", false)

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("second document"), 2), held)

		// A LATE PAINT OF THE FIRST DOCUMENT IS NOT THE SECOND'S.
		h.painted("S1", "F1", "L1")

		// PAST THE FIRST HOLD'S MARGIN, THE SECOND DOCUMENT NOT YET PAINTED.
		time.Sleep(firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("before-its-own-paint"))

		h.painted("S1", "F1", "L2")
		time.Sleep(firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("after-its-own-paint"))

		if got := f.texts(); !slices.Equal(got, []string{"after-its-own-paint"}) {
			t.Errorf("the page was typed %q, want only what came after the second document's own paint", got)
		}
	})
}

// A HOLD'S RELEASE RELEASES NOTHING ONCE ITS CAST STARTED AGAIN (#2155): a cast started is no commit,
// and its page takes input once a frame of the new cast is shown, never at an earlier hold's release.
func TestAHoldsReleaseReleasesNothingOnceItsCastStartedAgain(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx, holder, f := heldPage(t)

		h.navigated("S1", "F1", "L1", false)

		held := h.frameDocOf("S1")
		h.onFrame(ctx, "S1", frameParams(t, []byte("held"), 1), held)
		h.painted("S1", "F1", "L1")

		// THE CAST STARTED AGAIN WITHIN THE MARGIN, its frames not yet come.
		h.mu.Lock()
		h.castLocked("S1")
		h.mu.Unlock()

		time.Sleep(firstFrameCap + firstPaintMargin)
		synctest.Wait()

		h.dispatch(ctx, holder, inputTarget{"T1", held.doc}, "Input.insertText", typed("before-a-frame-of-the-cast"))
		h.dispatch(ctx, holder, inputTarget{"T1", castDoc(h)}, "Input.insertText", typed("by-its-new-number"))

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

		h.navigated(other, "F-other", "L-other", false)

		if got := holdOf(other); got != holdNone {
			t.Errorf("a commit of a page not cast holds %d", got)
		}

		h.navigated(casting, "F-cast", "L-cast", false)

		if got := holdOf(casting); got != holdFirst {
			t.Fatalf("a commit of the cast page holds %d, want its first frame held", got)
		}

		// ONCE STOPPED, that is: one that may be running still can send the frame before's.
		h.runs(casting, false)
		h.mu.Lock()
		h.castLocked(casting)
		h.mu.Unlock()

		if got := holdOf(casting); got != holdNone {
			t.Errorf("a cast started holds %d, want nothing", got)
		}

		show(t, ctx, h, casting)
	})
}
