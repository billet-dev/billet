package guestbrowser

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedPage answers each request a page makes with the next of its words, the last again after.
type scriptedPage struct {
	fakeCaller

	said  []string
	asked []string
	// most is how many requests it takes: one asked for ever fails rather than never ending.
	most int
}

func (p *scriptedPage) Call(ctx context.Context, session, method string, params, result any) error {
	if len(p.asked) >= p.most {
		return errors.New("asked once too often")
	}

	said := p.said[min(len(p.asked), len(p.said)-1)]
	p.answer(method, func(string) string { return fmt.Sprintf(`{"result":{"value":%q}}`, said) })

	what, ok := params.(map[string]any)
	if !ok {
		return errors.New("a request with no script")
	}

	p.asked = append(p.asked, fmt.Sprint(what["expression"]))

	return p.fakeCaller.Call(ctx, session, method, params, result)
}

// A PASSKEY REQUEST'S ANSWER IS TAKEN ONLY WHEN IT SETTLES (#2452): one left waiting is asked once
// more and no further, a page without the focus is waited for and then said to be unready, and one
// that would not end when it was aborted is an error, never an answer.
func TestAPasskeyRequestIsAskedUntilItSettles(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		said  []string
		want  string
		times int
		took  time.Duration
		fails bool
	}{
		"refused at once":       {[]string{"NotAllowedError"}, "NotAllowedError", 1, 0, false},
		"waiting, then refused": {[]string{"waiting", "NotAllowedError"}, "NotAllowedError", 2, 0, false},
		"waiting twice":         {[]string{"waiting", "waiting", "NotAllowedError"}, "waiting", 2, 0, false},
		"satisfied":             {[]string{"satisfied", "NotAllowedError"}, "satisfied", 1, 0, false},
		"the focus comes late":  {[]string{"unready", "unready", "NotAllowedError"}, "NotAllowedError", 3, 2 * verifyPoll, false},
		"the focus never comes": {[]string{"unready"}, "unready", int(passkeyFocusWait/verifyPoll) + 1, passkeyFocusWait, false},
		"one that will not end": {[]string{"unsettled", "NotAllowedError"}, "", 1, 0, true},
	} {
		synctest.Test(t, func(t *testing.T) {
			page := &scriptedPage{said: c.said, most: c.times}
			began := time.Now()

			got, err := askPasskey(t.Context(), page, "S1", "create")
			if got != c.want || (err != nil) != c.fails || len(page.asked) != c.times || time.Since(began) != c.took {
				t.Errorf("%s: answered %q, %v after %d requests in %v; want %q after %d in %v", name, got, err,
					len(page.asked), time.Since(began), c.want, c.times, c.took)
			}

			if slices.ContainsFunc(page.asked, func(s string) bool { return !strings.Contains(s, `asks["create"]()`) }) {
				t.Errorf("%s: the page was asked for another kind of request", name)
			}
		})
	}

	page := &scriptedPage{said: []string{"NotAllowedError"}, most: 1}
	if got, err := askPasskey(t.Context(), page, "S1", "get"); got != "NotAllowedError" || err != nil ||
		!strings.Contains(page.asked[0], `asks["get"]()`) {
		t.Errorf("a request to sign in answered %q, %v", got, err)
	}

	broken := &scriptedPage{said: []string{"NotAllowedError"}, most: 1}
	broken.fail = map[string]error{"Runtime.evaluate": errCDPClosed}

	if got, err := askPasskey(t.Context(), broken, "S1", "get"); got != "" || !errors.Is(err, errCDPClosed) {
		t.Errorf("a page that could not be asked answered %q, %v", got, err)
	}
}

// ONLY THE RUNNING LAUNCH IS ASKED, and not while the engine does something else.
func TestPasskeysAsksOnlyTheRunningLaunch(t *testing.T) {
	t.Parallel()

	exited := make(chan struct{})
	close(exited)

	for name, c := range map[string]struct {
		cur      *browser
		stopping bool
	}{
		"none running":   {nil, false},
		"another launch": {&browser{launch: strings.Repeat("a", 32), exited: make(chan struct{})}, false},
		"one stopping":   {&browser{launch: testLaunch, exited: make(chan struct{})}, true},
		"one exited":     {&browser{launch: testLaunch, exited: exited}, false},
	} {
		e := NewEngine(Config{State: t.TempDir()})
		e.cur, e.stopping = c.cur, c.stopping

		if got, err := e.Passkeys(t.Context(), testLaunch); got != "" || !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s: answered %q, %v; want ErrNotRunning", name, got, err)
		}
	}

	e := NewEngine(Config{State: t.TempDir()})
	e.op.Lock()

	if got, err := e.Passkeys(t.Context(), testLaunch); got != "" || !errors.Is(err, ErrBusy) {
		t.Errorf("an engine at another operation answered %q, %v; want ErrBusy", got, err)
	}
}
