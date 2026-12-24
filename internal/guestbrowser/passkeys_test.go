package guestbrowser

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
)

// AN ENGINE SAYS WHETHER ITS CHROME REFUSES PASSKEYS (#2452), and only its own word is a refusal:
// an engine too old to be asked, a launch not running and a reply that cannot be read are each an
// error, never "refused".
func TestAnEngineSaysWhetherItRefusesPasskeys(t *testing.T) {
	t.Parallel()

	for _, want := range []PasskeyAnswer{PasskeysRefused, PasskeysNotRefused} {
		got, err := PasskeysOn(t.Context(), answering(t, &fakeBrowsers{passkeys: want}), testLaunch, false)
		if err != nil || got != want {
			t.Errorf("an engine that found %s answered %q, %v", want, got, err)
		}
	}

	for name, c := range map[string]struct {
		b      *fakeBrowsers
		launch string
		want   error
	}{
		"an answer outside the set": {&fakeBrowsers{passkeys: "maybe"}, testLaunch, ErrInternal},
		"a page that did not load":  {&fakeBrowsers{passkeysErr: errors.New("no page")}, testLaunch, ErrInternal},
		"another operation":         {&fakeBrowsers{passkeysErr: ErrBusy}, testLaunch, ErrBusy},
		"another launch":            {&fakeBrowsers{passkeys: PasskeysRefused}, strings.Repeat("a", 32), ErrNotRunning},
	} {
		if got, err := PasskeysOn(t.Context(), answering(t, c.b), c.launch, false); got != "" || !errors.Is(err, c.want) {
			t.Errorf("%s: answered %q, %v; want %v", name, got, err, c.want)
		}
	}

	if _, err := PasskeysOn(t.Context(), replyFrom(t, `{"ok":false,"error":"request_invalid"}`+"\n"), testLaunch, false); !errors.Is(
		err, ErrEngineTooOld) {
		t.Errorf("an engine that cannot read the request answered %v; want ErrEngineTooOld", err)
	}

	running := `{"ok":true,"state":"running","launch":"` + testLaunch + `"`
	for name, line := range map[string]string{
		"another word":     running + `,"passkeys":"hello"}`,
		"no answer":        running + `}`,
		"another launch":   `{"ok":true,"state":"running","launch":"` + strings.Repeat("a", 32) + `","passkeys":"refused"}`,
		"another state":    `{"ok":true,"state":"idle","launch":"` + testLaunch + `","passkeys":"refused"}`,
		"a mode besides":   running + `,"passkeys":"refused","launches":"cgroup"}`,
		"something behind": running + `,"passkeys":"refused"}` + "\n{}",
	} {
		got, err := PasskeysOn(t.Context(), replyFrom(t, line+"\n"), testLaunch, false)
		if got != "" || !errors.Is(err, ErrUnknown) || strings.Contains(err.Error(), "hello") {
			t.Errorf("%s: answered %q, %v; want ErrUnknown quoting nothing", name, got, err)
		}
	}
}

// A LAUNCH THAT IS NONE is refused before anything is sent, and an engine that is gone is no answer.
func TestPasskeysOnAnEngineItCannotAsk(t *testing.T) {
	t.Parallel()

	node, guest := net.Pipe()
	_ = guest.Close()

	if got, err := PasskeysOn(t.Context(), node, "no launch", false); got != "" || !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a launch that is none answered %q, %v", got, err)
	}

	if got, err := PasskeysOn(t.Context(), node, testLaunch, false); got != "" || err == nil ||
		errors.Is(err, ErrEngineTooOld) || errors.Is(err, ErrRequestInvalid) {
		t.Errorf("an engine that is gone answered %q, %v", got, err)
	}
}

func TestAPasskeysRequestNamesItsLaunchAlone(t *testing.T) {
	t.Parallel()

	for name, req := range map[string]controlRequest{
		"no launch":   {Op: opPasskeys},
		"a save":      {Op: opPasskeys, Launch: testLaunch, Save: true},
		"an identity": {Op: opPasskeys, Launch: testLaunch, Identity: json.RawMessage(`{}`)},
		"a probe":     {Op: opPasskeys, Launch: testLaunch, URL: "https://example.com"},
		"hosts":       {Op: opPasskeys, Launch: testLaunch, Hosts: []string{"a.example.com"}},
	} {
		// A REFUSED REQUEST IS ANSWERED BEFORE ITS CONNECTION IS TOUCHED.
		reply := answerPasskeys(t.Context(), nil, req, &fakeBrowsers{passkeys: PasskeysRefused})
		if reply.OK || reply.Error != CodeRequestInvalid {
			t.Errorf("%s: answered %+v; want request_invalid", name, reply)
		}
	}
}

// ONLY BOTH REQUESTS TOLD NO IS REFUSED, one waiting or satisfied is not refused, and anything else
// never reached Chrome's filter: could not tell, which is neither.
func TestOnlyBothRequestsRefusedIsRefused(t *testing.T) {
	t.Parallel()

	const no = "NotAllowedError"

	if got, err := judgePasskeys([]string{no, no}); got != PasskeysRefused || err != nil {
		t.Errorf("both refused is %q, %v", got, err)
	}

	for _, told := range [][]string{{"waiting", no}, {no, "waiting"}, {"satisfied", no}, {no, "satisfied"},
		{"waiting", "waiting"}, {passkeyUnready, "waiting"}} {
		if got, err := judgePasskeys(told); got != PasskeysNotRefused || err != nil {
			t.Errorf("told %q is %q, %v; want not refused", told, got, err)
		}
	}

	for _, told := range [][]string{nil, {no}, {no, no, no}, {"SecurityError", no}, {no, "SecurityError"},
		{passkeyUnready, no}, {no, passkeyUnready}, {"", no}, {"unsettled", no}, {no, "unsettled"}} {
		if got, err := judgePasskeys(told); got != "" || err == nil {
			t.Errorf("told %q is %q, %v; want could not tell", told, got, err)
		}
	}
}

// A LISTED LAUNCH IS ASKED WITH THE FIELD THAT AN OLDER ENGINE REFUSES (#2452), whose policy blocks
// the check's page, and no other request may carry it.
func TestAListedLaunchIsAskedAsOne(t *testing.T) {
	t.Parallel()

	for _, listed := range []bool{true, false} {
		node, guest := net.Pipe()
		line := make(chan string, 1)

		go func() {
			defer guest.Close()

			read, err := bufio.NewReader(guest).ReadString('\n')
			if err != nil {
				read = err.Error()
			}

			line <- read
		}()

		// THE PEER ANSWERS NOTHING: what it was asked is what is judged.
		if got, err := PasskeysOn(t.Context(), node, testLaunch, listed); err == nil {
			t.Errorf("a peer that answered nothing answered %q", got)
		}

		if asked := <-line; !strings.Contains(asked, `"op":"passkeys"`) ||
			strings.Contains(asked, `"listed":true`) != listed {
			t.Errorf("a launch listed %t was asked with %s", listed, asked)
		}

		_ = node.Close()
	}

	if got, err := PasskeysOn(t.Context(), answering(t, &fakeBrowsers{passkeys: PasskeysRefused}), testLaunch, true); err != nil || got != PasskeysRefused {
		t.Errorf("a listed launch's engine answered %q, %v", got, err)
	}

	conn := answering(t, &fakeBrowsers{})
	if err := sendRequest(conn, controlRequest{Op: opStatus, Listed: true}); err != nil {
		t.Fatal(err)
	}

	if reply, err := bufio.NewReader(conn).ReadString('\n'); err != nil ||
		!strings.Contains(reply, string(CodeRequestInvalid)) {
		t.Errorf("a status naming a list was answered %q, %v; want it refused", reply, err)
	}
}
