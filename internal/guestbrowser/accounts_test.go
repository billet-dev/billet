package guestbrowser

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

// A CHOICE OF ACCOUNT IS TOLD TO EVERY VIEWER AND MADE BY THE ONE HOLDING INPUT (#2452), and only
// while it is what the watched page shows.
func TestAChoiceOfAccountIsMadeByTheInputHolderAlone(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		f := &fakeCaller{}
		h, ctx := startedHub(t, f)
		h.addPage("S1", "T1", "https://a.example/", "")

		watching, _ := h.join(false)
		holder, _ := h.join(true)
		_, _ = toldDialogTo(t, watching), toldDialogTo(t, holder)

		ask := func(session, id, kind, accounts string) {
			h.accountsAsked(session, json.RawMessage(fmt.Sprintf(
				`{"dialogId":%q,"dialogType":%q,"title":"Sign in","subtitle":"with b","accounts":[%s]}`, id, kind, accounts)))
		}
		answer := func(v *viewer, page string, id int, accept bool, account any) {
			h.answerDialog(ctx, v, mustJSON(map[string]any{"page": page, "id": id, "accept": accept, "text": "", "account": account}))
		}
		// asked is each command about an account Chrome was sent since the last.
		seen := 0
		asked := func() []string {
			f.mu.Lock()
			defer f.mu.Unlock()

			var out []string

			for _, c := range f.calls[seen:] {
				if strings.HasPrefix(c.method, "FedCm.") {
					out = append(out, c.session+" "+c.method+" "+string(mustJSON(c.params)))
				}
			}

			seen = len(f.calls)

			return out
		}
		want := func(what string, commands ...string) {
			t.Helper()

			if got := asked(); !slices.Equal(got, commands) {
				t.Errorf("%s: Chrome was sent %q, want %q", what, got, commands)
			}
		}

		const two = `{"name":"A","email":"a@b.example","idpConfigUrl":"https://b.example/c.json","loginState":"SignUp"},` +
			`{"name":"C","email":"c@b.example","idpConfigUrl":"https://b.example/c.json","loginState":"SignIn"}`

		ask("S1", "7", "AccountChooser", two)

		const told = `{"dialog":{"page":"T1","id":1,"type":"accounts","url":"https://a.example/","message":"Sign in\nwith b","text":"",` +
			`"accounts":[{"at":0,"name":"A","email":"a@b.example","provider":"b.example","new":true},` +
			`{"at":1,"name":"C","email":"c@b.example","provider":"b.example"}]}}`

		for _, v := range []*viewer{watching, holder} {
			if got := toldDialogTo(t, v); got != told {
				t.Errorf("a viewer was told %q, want %q", got, told)
			}
		}

		answer(watching, "T1", 1, true, 1)
		answer(holder, "T2", 1, true, 1)
		answer(holder, "T1", 2, true, 1)
		want("not the holder's, another page's, another choice's")

		for _, account := range []any{nil, -1, 2} {
			answer(holder, "T1", 1, true, account)
		}

		want("accounts that were not offered")
		answer(holder, "T1", 1, true, 1)
		want("the second", `S1 FedCm.selectAccount {"accountIndex":1,"dialogId":"7"}`)

		// THE PROVIDER'S REFUSAL takes the page's input too, and has one answer.
		ask("S1", "8", "Error", "")

		if got := toldDialogTo(t, holder); !strings.Contains(got, `"id":2,"type":"accounterror"`) {
			t.Errorf("a refused account was told as %q", got)
		}

		// THE LAST ONE'S CLOSING closes none after it.
		h.accountsClosed("S1", json.RawMessage(`{"dialogId":"7"}`))
		answer(holder, "T1", 2, true, nil)
		want("a refusal seen", `S1 FedCm.clickDialogButton {"dialogButton":"ErrorGotIt","dialogId":"8"}`)
		h.accountsClosed("S1", json.RawMessage(`{"dialogId":"8"}`))

		if got := toldDialogTo(t, holder); got != noDialog {
			t.Errorf("once closed the holder was told %q", got)
		}

		answer(holder, "T1", 2, true, nil)
		want("after it closed")

		ask("S1", "9", "AccountChooser", two)
		_ = toldDialogTo(t, holder)

		// A SCRIPT'S DIALOG COMES FIRST: what is not shown is not answered.
		h.dialogOpened("S1", json.RawMessage(`{"type":"alert"}`))
		answer(holder, "T1", 3, false, nil)
		want("under a script's dialog")
		h.dialogClosed("S1")

		again := askedOf(t, holder, "accounts")

		answer(holder, "T1", 3, false, nil)
		want("as it was shown before the script's dialog")
		answer(holder, "T1", again, false, nil)
		want("cancelled", `S1 FedCm.dismissDialog {"dialogId":"9","triggerCooldown":true}`)

		// WHAT ASKS A PERSON NOTHING is not shown, and ends what was.
		for _, kind := range []string{"AutoReauthn", "ConfirmIdpLogin", "AccountChooser"} {
			ask("S1", "10", "AccountChooser", two)

			accounts := two
			if kind == "AccountChooser" {
				accounts = ""
			}

			ask("S1", "11", kind, accounts)

			if got := toldDialogTo(t, holder); got != noDialog {
				t.Errorf("%s with %q was told as %q", kind, accounts, got)
			}
		}

		// ONE ASKED BEFORE ITS PAGE IS LISTED is told with it, and goes with it.
		ask("S2", "12", "AccountChooser", two)
		h.addPage("S2", "T2", "https://c.example/", "")

		if got := toldDialogTo(t, holder); !strings.Contains(got, `"page":"T2"`) {
			t.Errorf("a new page's choice was told as %q", got)
		}

		h.removePage("", "T2")

		if got := toldDialogTo(t, holder); got != noDialog || len(h.accounts) != 0 {
			t.Errorf("with its page gone the holder was told %q, and %d are kept", got, len(h.accounts))
		}
	})
}

// A CHOICE THAT CHANGED WHILE ITS ANSWER WAITED TO BE WRITTEN is not sent: the account was chosen
// among others.
func TestAnAnswerWaitingIsForNoLaterChoice(t *testing.T) {
	t.Parallel()

	f := &fakeCaller{hold: map[string]chan struct{}{"FedCm.selectAccount": make(chan struct{})}, started: make(chan string)}
	h := newHub(f, slog.New(slog.DiscardHandler))
	h.addPage("S1", "T1", "https://a.example/", "")
	holder, _ := h.join(true)

	const one = `{"dialogId":"1","dialogType":"AccountChooser","accounts":[{"name":"A"}]}`

	h.accountsAsked("S1", json.RawMessage(one))

	done := make(chan struct{})

	go func() {
		defer close(done)

		h.answerDialog(t.Context(), holder, mustJSON(map[string]any{"page": "T1", "id": 1, "accept": true, "account": 0}))
	}()

	<-f.started
	h.accountsAsked("S1", json.RawMessage(strings.Replace(one, `"1"`, `"2"`, 1)))
	close(f.hold["FedCm.selectAccount"])
	<-done

	if sent := f.of("FedCm.selectAccount"); len(sent) != 0 {
		t.Errorf("an account chosen among others was sent: %v", sent)
	}
}

// WHAT A VIEWER IS TOLD FITS WHAT IT READS, whatever the providers send.
func TestAccountsAreBounded(t *testing.T) {
	t.Parallel()

	h := newHub(&fakeCaller{}, slog.New(slog.DiscardHandler))
	h.addPage("S1", "T1", "https://a.example/"+strings.Repeat("&", 4096), "")

	long := strings.Repeat("<", 4096)
	account := map[string]any{"name": long, "email": long[:maxAccountEmail], "idpConfigUrl": "https://" + strings.Repeat("a", 250) + "/c"}
	accounts := slices.Repeat([]map[string]any{account}, 50)
	// ONE THAT CANNOT BE SHOWN WHOLE is left out, and the others keep their places.
	accounts[0] = map[string]any{"name": "A", "email": long}
	accounts[2] = map[string]any{"name": "A", "idpConfigUrl": "https://" + strings.Repeat("a", 4096) + "/c"}
	accounts[4] = map[string]any{"name": "A", "idpConfigUrl": "https://a&b/c"}
	h.accountsAsked("S1", mustJSON(map[string]any{"dialogId": "1", "dialogType": "AccountChooser", "title": long, "accounts": accounts}))

	h.mu.Lock()
	told := h.dialogJSONLocked()
	offered := h.accounts["S1"].accounts
	h.mu.Unlock()

	// THE VIEWER'S MAX_DIALOG.
	if len(told) > 64<<10 || len(offered) != maxAccounts || offered[0].At != 1 || offered[1].At != 3 || offered[2].At != 5 {
		t.Errorf("a viewer is told %d bytes and the accounts %+v", len(told), offered)
	}
}

// WHAT A FRAME OF ANOTHER SITE ASKS IS ITS PAGE'S (#2452), however deep the frame, answered on the
// frame's own session and gone with it.
func TestAFramesChoiceOfAccountIsItsPages(t *testing.T) {
	t.Parallel()

	f := &fakeCaller{}
	h := newHub(f, slog.New(slog.DiscardHandler))
	h.addPage("S1", "T1", "https://a.example/", "")

	holder, _ := h.join(true)
	_ = toldDialogTo(t, holder)

	h.frameAttached("F1", "S1")
	h.frameAttached("F2", "F1")

	const one = `{"dialogId":"5","dialogType":"AccountChooser","accounts":[{"name":"A"}]}`

	h.accountsAsked("F2", json.RawMessage(one))

	if got := toldDialogTo(t, holder); !strings.Contains(got, `"page":"T1","id":1,"type":"accounts"`) {
		t.Fatalf("a frame's choice was told as %q", got)
	}

	// THE SAME ID ON ANOTHER SESSION is another window's.
	h.accountsClosed("F1", json.RawMessage(`{"dialogId":"5"}`))
	h.answerDialog(t.Context(), holder, mustJSON(map[string]any{"page": "T1", "id": 1, "accept": true, "account": 0}))

	if sent := f.of("FedCm.selectAccount"); len(sent) != 1 || sent[0] != "F2" {
		t.Errorf("the choice was sent as %v, want on the frame's session", sent)
	}

	// ANOTHER FRAME GONE takes nothing of this one's.
	h.removePage("F1", "")

	if got := toldDialogTo(t, holder); got != "" {
		t.Errorf("another frame gone, the holder was told %q", got)
	}

	h.removePage("F2", "")

	if got := toldDialogTo(t, holder); got != noDialog {
		t.Errorf("its frame gone, the holder was told %q", got)
	}

	h.frameAttached("F3", "S1")
	h.removePage("S1", "")

	if len(h.frames) != 0 {
		t.Errorf("a page gone leaves the frames %v", h.frames)
	}
}
