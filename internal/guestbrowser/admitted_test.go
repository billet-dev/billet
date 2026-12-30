package guestbrowser

import (
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A VIEW TURNED AWAY BEFORE IT WAS ADMITTED TAKES NOBODY'S INPUT (#2500): its stream opens before its
// token is read for the last time, and is reset when that refuses it. Nor does one that went within
// the wait an older edge's views are given; and THE PERSON WHO HAS THE INPUT KEEPS IT THROUGHOUT,
// typing on and told nothing, until that wait is long over.
func TestAViewNeverAdmittedLeavesTheInputWhereItWas(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first []byte
		gone  time.Duration
	}{
		"at once":                         {},
		"as an older edge's wait ends":    {gone: AdmitWait - time.Millisecond},
		"long after, told to wait for it": {first: frameBytes(kindHold, nil), gone: 10 * AdmitWait},
		"with only half of that said":     {first: frameBytes(kindHold, nil)[:3], gone: 10 * AdmitWait},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				f := &fakeCaller{}
				h, ctx := startedHub(t, f)
				h.addPage("S1", "T1", "", "")

				holder, _ := h.join(true)

				synctest.Wait()
				show(t, ctx, h, "S1")

				for len(holder.ctrl) > 0 {
					<-holder.ctrl
				}

				node, guest := net.Pipe()
				served := make(chan struct{})

				go func() {
					defer close(served)

					serveInput(ctx, guest, h, (&inputPlaces{}).take(), quiet())
				}()

				typed := func(text string) {
					target, method, params, ok := inputEvent(kindText, []byte(`{"page":"T1","doc":1,"text":"`+text+`"}`))
					if !ok {
						t.Fatal("a text event was refused")
					}

					h.dispatch(ctx, holder, target, method, params)
				}

				if c.first != nil {
					if _, err := node.Write(c.first); err != nil {
						t.Fatal(err)
					}
				}

				time.Sleep(c.gone)
				synctest.Wait()
				typed("while-it-waited")

				_ = node.Close()
				<-served
				typed("once-it-went")

				time.Sleep(2 * AdmitWait)
				synctest.Wait()
				typed("long-after")

				if got := f.texts(); !slices.Equal(got, []string{"while-it-waited", "once-it-went", "long-after"}) {
					t.Errorf("the page was typed %q, want all its holder typed", got)
				}

				if n := len(holder.ctrl); n != 0 {
					t.Errorf("the person who had the input was told %q", <-holder.ctrl)
				}
			})
		})
	}
}

// AN ADMITTED VIEW TAKES THE INPUT at the edge's word, at an older edge's viewer's first frame, which
// is acted on, and otherwise at AdmitWait and not before.
func TestAnAdmittedViewTakesTheInput(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		// early is what the connection's other end sends long before first, which it sends as it is
		// admitted, and wait how long it says nothing instead.
		early  []byte
		first  []byte
		wait   time.Duration
		chosen string
	}{
		"the edge's word":             {first: slices.Concat(frameBytes(kindHold, nil), frameBytes(kindJoin, nil))},
		"the edge's word, long after": {early: frameBytes(kindHold, nil), first: frameBytes(kindJoin, nil)},
		"a word cut in two": {early: frameBytes(kindHold, nil)[:3],
			first: slices.Concat(frameBytes(kindHold, nil)[3:], frameBytes(kindJoin, nil))},
		"an older edge's viewer":     {first: frameBytes(kindSelect, []byte(`{"id":"T2"}`)), chosen: "T2"},
		"an older edge, saying none": {wait: AdmitWait},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h, ctx := startedHub(t, &fakeCaller{})
				h.addPage("S1", "T1", "", "")
				h.addPage("S2", "T2", "", "")

				holder, _ := h.join(true)

				node, guest := net.Pipe()
				served := make(chan struct{})

				go func() {
					defer close(served)

					serveInput(ctx, guest, h, (&inputPlaces{}).take(), quiet())
				}()

				go func() {
					for {
						if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
							return
						}
					}
				}()

				look := func() (bool, string) {
					synctest.Wait()

					h.mu.Lock()
					defer h.mu.Unlock()

					return h.holder != nil && h.holder != holder, h.selected
				}

				if c.early != nil {
					if _, err := node.Write(c.early); err != nil {
						t.Fatal(err)
					}

					time.Sleep(10 * AdmitWait)

					if took, _ := look(); took {
						t.Error("a view told to wait took the input before it was admitted")
					}
				}

				if c.first != nil {
					began := time.Now()

					if _, err := node.Write(c.first); err != nil {
						t.Fatal(err)
					}

					if waited := time.Since(began); waited != 0 {
						t.Errorf("an admitted view's first frame waited %s to be read", waited)
					}
				} else {
					time.Sleep(c.wait - time.Millisecond)

					if took, _ := look(); took {
						t.Error("a view nobody admitted took the input before its wait was over")
					}

					time.Sleep(time.Millisecond)
				}

				if took, chosen := look(); !took || chosen != c.chosen {
					t.Errorf("an admitted view took the input: %t, and chose %q; want it and %q", took, chosen, c.chosen)
				}

				// ITS WAIT'S DEADLINE IS NOT ITS CONNECTION'S.
				time.Sleep(2 * AdmitWait)

				if took, _ := look(); !took {
					t.Error("an admitted view was ended by its admission's wait")
				}

				_ = node.Close()
				<-served
			})
		})
	}
}
