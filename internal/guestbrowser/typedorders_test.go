package guestbrowser

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// orderedPage is a stand-in for Chrome, whose page has a focus that moves and does not always answer. It says
// where each thing typed went.
type orderedPage struct {
	*fakeCaller

	went []string

	// mu guards what the test changes while the engine asks.
	mu     sync.Mutex
	focus  string
	silent bool
}

// is answers what has the page's focus and whether it answers nothing.
func (p *orderedPage) is() (focus string, silent bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.focus, p.silent
}

// moves gives the page's focus to focus.
func (p *orderedPage) moves(focus string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.focus = focus
}

// falls has the page answer nothing from now on, or answer again.
func (p *orderedPage) falls() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.silent = !p.silent
}

func (p *orderedPage) Call(ctx context.Context, session, method string, params, result any) error {
	if err := p.answers(ctx, method); err != nil {
		return err
	}

	return p.fakeCaller.Call(ctx, session, method, params, result)
}

func (p *orderedPage) CallIf(ctx context.Context, w *commit, session, method string, params, result any) error {
	at, _ := params.(map[string]any) //nolint:errcheck // nil has no members

	if !w.begin() {
		return errCDPNotSent
	}

	w.end(true)

	switch method {
	case "Runtime.callFunctionOn":
		if err := p.answers(ctx, method); err != nil {
			return err
		}

		focus, _ := p.is()
		if focus == hiding {
			args, _ := at["arguments"].([]map[string]any) //nolint:errcheck // an empty one fails the test
			p.went = append(p.went, fmt.Sprint(args[0]["value"], " hidden"))
		}

		return json.Unmarshal([]byte(fmt.Sprintf(`{"result":{"value":%t}}`, focus == hiding)), result)
	case "Input.insertText":
		p.went = append(p.went, fmt.Sprint(at["text"], " plain"))
	case "Input.dispatchKeyEvent":
		p.went = append(p.went, fmt.Sprint(at["key"], " ", at["type"]))
	}

	return p.answers(ctx, method)
}

// answers waits for a page that does not.
func (p *orderedPage) answers(ctx context.Context, method string) error {
	if _, silent := p.is(); !silent || (method != "Runtime.evaluate" && method != "Runtime.callFunctionOn") {
		return nil
	}

	<-ctx.Done()

	return ctx.Err()
}

// TestWhatIsTypedFaresAsTheTableSays runs random orders of all that a viewer types and does and all that may come
// between, by a clock that jumps by hours, and holds each to the table: what is marked goes to a field that hides
// it or is lost, what follows a loss is lost with it until a choice reached the page, and anything else is written
// as it always was.
func TestWhatIsTypedFaresAsTheTableSays(t *testing.T) {
	t.Parallel()

	seen := map[string]int{}

	for seed := range uint64(1500) {
		synctest.Test(t, func(t *testing.T) { typedOrder(t, seed, seen) })
	}

	for _, want := range []string{"hidden written", "hidden lost", "lost behind one", "plain written", "plain not written", "chose",
		"a choice lost", "a choice of nothing", "a silent page's", "a question's", "another document's", "a new holder", "hours"} {
		if seen[want] < 20 {
			t.Errorf("%q came %d times in every order", want, seen[want])
		}
	}
}

func typedOrder(t *testing.T, seed uint64, seen map[string]int) {
	t.Helper()

	rng := rand.New(rand.NewPCG(seed, 1))

	page := &orderedPage{fakeCaller: &fakeCaller{}, focus: hiding}
	y := newTypingThrough(t, func(f *fakeCaller) cdpCaller { page.fakeCaller = f; return page })

	f := page.fakeCaller
	f.answer("Runtime.evaluate", func(string) string {
		focus, _ := page.is()

		return string(mustMarshal(t, map[string]any{"result": map[string]any{"value": focus}}))
	})

	var (
		n, lost         uint64
		broken, dialog  bool
		want, happened  []string
		letter          int
		note            = func(s string) { seen[s]++; happened = append(happened, s) }
		pressed, unsent uint64
	)

	for range 40 {
		// WHAT COMES BETWEEN.
		switch rng.IntN(12) {
		case 0:
			page.moves(hiding)
		case 1:
			page.moves(plain)
		case 2:
			page.moves(`{"tag":""}`)
		case 3:
			page.falls()
		case 4:
			if dialog = !dialog; dialog {
				y.h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
			} else {
				y.h.dialogClosed("S1")
			}
		case 5:
			time.Sleep(time.Duration(1+rng.IntN(300)) * time.Minute)
			note("hours")
		case 6:
			// ANOTHER TAKES THE INPUT, whose numbers are their own.
			y.v, _ = y.h.join(true)
			n, lost, broken, pressed, unsent = 0, 0, false, 0, 0
			note("a new holder")
		}

		// WHAT ITS VIEWER DOES.
		marked, stale := rng.IntN(2) == 0, rng.IntN(12) == 0
		what := []string{"text", "text", "text", "enter", "press", "tab", "lift"}[rng.IntN(7)]

		if what == "lift" && pressed == 0 {
			continue
		}

		doc := castDoc(y.h)
		if stale {
			doc += 9
		}

		p := map[string]any{"page": "T1", "doc": doc}
		if what != "lift" {
			n++
		}

		p["n"] = n
		kind, says := kindKey, ""

		switch what {
		case "text":
			letter++
			kind, p["text"], p["hidden"] = kindText, fmt.Sprint(letter), marked
			says = fmt.Sprint(letter, map[bool]string{true: " hidden", false: " plain"}[marked])
		case "enter":
			p["type"], p["key"], p["code"], p["key_code"], p["hidden"] = "down", "Enter", "Enter", 13, marked
			says = "Enter keyDown"
		case "tab":
			p["type"], p["key"], p["code"], p["key_code"] = "raw", "Tab", "Tab", 9
			says, marked = "Tab rawKeyDown", false
		case "lift":
			p["n"], p["type"], p["key"], p["code"], p["hidden"] = pressed, "up", "Enter", "Enter", marked
			says = "Enter keyUp"
		case "press":
			kind, marked = kindPointer, false
			p["type"], p["x"], p["y"], p["button"], p["buttons"], p["clicks"] = "down", 1, 1, "left", 1, 1
		}

		if what == "enter" {
			pressed = n
		} else if what != "lift" {
			pressed = 0
		}

		// BY THE TABLE.
		focus, silent := page.is()
		reaches := !stale && !dialog
		chooses := what == "press" || what == "tab"
		written := reaches && (what != "lift" || unsent != pressed)

		if what != "lift" {
			written = written && (chooses || !broken) && (!marked || (focus == hiding && !silent))

			switch {
			case written && chooses:
				broken = false

				note("chose")
			case written:
				note(map[bool]string{true: "hidden written", false: "plain written"}[marked])
			case marked || broken:
				switch {
				case chooses:
					note("a choice lost")
				case broken:
					note("lost behind one")
				default:
					note("hidden lost")
				}

				if reaches && silent && marked && !broken {
					note("a silent page's")
				}

				lost, unsent, broken = n, n, true
			case chooses:
				unsent = n

				note("a choice of nothing")
			default:
				unsent = n

				note("plain not written")
			}

			if dialog && !stale {
				note("a question's")
			}

			if stale {
				note("another document's")
			}
		}

		if written && says != "" {
			want = append(want, says)
		}

		began := time.Now()
		y.h.does(t.Context(), y.v, kind, mustMarshal(t, p))

		if took := time.Since(began); took > inputCallBound {
			t.Fatalf("seed %d: %s took %v", seed, what, took)
		}

		y.h.mu.Lock()
		keys := y.v.keys
		y.h.mu.Unlock()

		if !slices.Equal(page.went, want) || keys.done != n || keys.lost != lost || keys.broken != broken {
			t.Fatalf("seed %d, after %q: the page was given %q, want %q; counted %+v, want %d done with, %d lost, broken %t",
				seed, happened, page.went, want, keys, n, lost, broken)
		}
	}
}
