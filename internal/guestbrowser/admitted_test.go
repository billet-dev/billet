package guestbrowser

import (
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// A VIEW TURNED AWAY BEFORE IT WAS ADMITTED TAKES NOBODY'S INPUT (#2500): its stream opens before its
// token is read for the last time, and is reset when that refuses it.
func TestAViewNeverAdmittedLeavesTheInputWhereItWas(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		h, ctx := startedHub(t, &fakeCaller{})
		h.addPage("S1", "T1", "", "")

		holder, _ := h.join(true)

		node, guest := net.Pipe()
		served := make(chan struct{})

		go func() {
			defer close(served)

			serveViewer(ctx, guest, h, true, quiet())
		}()

		go func() {
			for {
				if _, _, err := readLiveFrame(node, maxEngineFrame); err != nil {
					return
				}
			}
		}()

		synctest.Wait()

		h.mu.Lock()
		during := h.holder
		h.mu.Unlock()

		_ = node.Close()
		<-served

		h.mu.Lock()
		after := h.holder
		h.mu.Unlock()

		if during != holder || after != holder {
			t.Errorf("the input was its holder's while the view opened: %t, and once it was refused: %t (nobody's: %t)",
				during == holder, after == holder, after == nil)
		}
	})
}

// AN ADMITTED VIEW TAKES THE INPUT at the edge's word, at an older edge's viewer's first frame, which
// is acted on, and otherwise at admitWait and not before.
func TestAnAdmittedViewTakesTheInput(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		first  []byte
		wait   time.Duration
		chosen string
	}{
		"the edge's word":            {first: frameBytes(kindJoin, nil)},
		"an older edge's viewer":     {first: frameBytes(kindSelect, []byte(`{"id":"T2"}`)), chosen: "T2"},
		"an older edge, saying none": {wait: admitWait},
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

					serveViewer(ctx, guest, h, true, quiet())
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
				time.Sleep(2 * admitWait)

				if took, _ := look(); !took {
					t.Error("an admitted view was ended by its admission's wait")
				}

				_ = node.Close()
				<-served
			})
		})
	}
}
