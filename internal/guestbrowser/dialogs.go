package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"
)

// THE DIALOGS A PAGE'S SCRIPT OPENS (#2452): alert, confirm, prompt, and the question a page asks
// before it is left. Chrome draws them itself, so they are in no screencast, and until one is
// answered its page runs nothing and takes no input. The engine shows the watched page's open
// dialog to every viewer and passes on the answer of the one holding input. One nobody answers
// stays open, as it would on a person's own screen, for a viewer to come or for the application's
// own CDP client, whose answer closes it here too.

// dialogKinds are the kinds of dialog Chrome names.
var dialogKinds = []string{"alert", "confirm", "prompt", "beforeunload"}

// errDialogOpened ends the wait on an input event whose page opened a dialog.
var errDialogOpened = errors.New("guestbrowser: the page opened a dialog")

// liveDialog is a page's open dialog. Its words are the page's own, bounded, and never logged.
type liveDialog struct {
	id      uint64
	kind    string
	address string
	message string
	text    string
}

// dialogOpened is a dialog Chrome opened over session's page, read in its place among the page's
// other events.
func (h *hub) dialogOpened(session string, params json.RawMessage) {
	var p struct {
		URL           string `json:"url"`
		Message       string `json:"message"`
		Type          string `json:"type"`
		DefaultPrompt string `json:"defaultPrompt"`
	}

	if json.Unmarshal(params, &p) != nil || !slices.Contains(dialogKinds, p.Type) {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(q livePage) bool { return q.session == session })
	if i < 0 {
		return
	}

	h.dialogs++
	h.pages[i].dialog = &liveDialog{id: h.dialogs, kind: p.Type, address: clip(p.URL), message: clip(p.Message),
		text: clip(p.DefaultPrompt)}

	if h.asked != nil && h.dispatching == session {
		h.asked(errDialogOpened)
	}

	h.tellDialogLocked()
}

// dialogClosed is session's page's dialog answered, by a viewer, by an application's own CDP client
// or by Chrome.
func (h *hub) dialogClosed(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	i := slices.IndexFunc(h.pages, func(q livePage) bool { return q.session == session })
	if i < 0 || h.pages[i].dialog == nil {
		return
	}

	h.pages[i].dialog = nil
	h.tellDialogLocked()
}

// dialogJSONLocked is the watched page's open dialog as a viewer is told it, or {"dialog": null}.
func (h *hub) dialogJSONLocked() []byte {
	type dialog struct {
		Page    string `json:"page"`
		ID      uint64 `json:"id"`
		Type    string `json:"type"`
		URL     string `json:"url"`
		Message string `json:"message"`
		Text    string `json:"text"`
	}

	var out struct {
		Dialog *dialog `json:"dialog"`
	}

	if p, ok := h.currentLocked(); ok && p.dialog != nil {
		out.Dialog = &dialog{Page: p.target, ID: p.dialog.id, Type: p.dialog.kind, URL: p.dialog.address,
			Message: p.dialog.message, Text: p.dialog.text}
	}

	return mustJSON(out)
}

// tellDialogLocked tells every viewer the watched page's dialog, if that is not what they were last
// told.
func (h *hub) tellDialogLocked() {
	msg := frameBytes(kindDialog, h.dialogJSONLocked())
	if slices.Equal(msg, h.toldDialog) {
		return
	}

	h.toldDialog = msg

	for v := range h.viewers {
		latest(v.dialog, msg)
	}
}

// dialogAnswer is a viewer's answer to the dialog it names: accept is OK, or leaving the page; text
// is what it typed into a prompt.
type dialogAnswer struct {
	Page   string `json:"page"`
	ID     uint64 `json:"id"`
	Accept bool   `json:"accept"`
	Text   string `json:"text"`
}

// answerDialog answers the dialog a names for v, if v holds input and that dialog is still the open
// one of the page being watched: an answer meant for one dialog is never given to the next.
func (h *hub) answerDialog(ctx context.Context, v *viewer, payload []byte) {
	var a dialogAnswer
	if decodeStrict(payload, &a) != nil || a.Page == "" || a.ID == 0 || len(a.Text) > maxInsertText ||
		!utf8.ValidString(a.Text) {
		return
	}

	h.lockInput()
	defer h.unlockInput()

	var session, kind string

	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, ok := h.currentLocked()
		if !ok || !v.input || h.holder != v || p.target != a.Page || p.dialog == nil || p.dialog.id != a.ID {
			return false
		}

		session, kind = p.session, p.dialog.kind

		return true
	}

	if !still() {
		return
	}

	params := map[string]any{"accept": a.Accept}
	if kind == "prompt" && a.Accept {
		params["promptText"] = a.Text
	}

	cctx, cancel := context.WithTimeout(ctx, inputCallBound)
	defer cancel()

	err := h.cdp.CallIf(cctx, still, session, "Page.handleJavaScriptDialog", params, nil)
	if err != nil && !errors.Is(err, errCDPNotSent) {
		// NEITHER THE DIALOG NOR THE ANSWER IS NAMED: they are a page's words and a person's.
		h.log.Info("a dialog's answer was not delivered")
	}
}
