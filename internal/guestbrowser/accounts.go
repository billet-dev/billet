package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/url"
	"slices"
	"strings"
)

// SIGNING IN WITH AN ACCOUNT OF ANOTHER SITE (FedCM, #2452): a page asks Chrome for one, and Chrome
// asks which in a window of its own, which is in no screencast and, where a button opened it, takes
// the page's clicks and keys. The engine is told of it over CDP, shows it to every viewer as the
// page's dialog, and passes on the account the one holding input chooses.
//
// AN APPLICATION THAT CHOOSES OVER CDP GOES ON DOING SO: Chrome tells every client that asks, each
// under an id of its own, and the first to answer is taken (measured 2026-12-22, Chrome 159). Being
// told changes nothing of what the site sees.
//
// A FRAME OF ANOTHER SITE IS TOLD OF ON ITS OWN SESSION ALONE, and its window takes the whole page's
// input all the same (measured the same day): a provider's own button is often such a frame. So the
// engine follows a page's frames, and what one asks is its page's dialog.

const (
	// kindAccounts is a choice of account, and kindAccountError the provider's refusal of one, which
	// takes the page's input as well.
	kindAccounts     = "accounts"
	kindAccountError = "accounterror"
	// maxAccounts is how many accounts are shown, and maxAccountName, maxAccountEmail and
	// maxProvider the bytes of each one's name, address and provider.
	maxAccounts     = 12
	maxAccountName  = 100
	maxAccountEmail = 320
	maxProvider     = 260
)

// accountAsk is what Chrome asks a person about an account, on one page. Whose accounts they are is
// never logged.
type accountAsk struct {
	id uint64
	// session is the one it was told on, the page's own or a frame's, and chrome the id it has there.
	session  string
	chrome   string
	kind     string
	message  string
	accounts []toldAccount
}

// toldAccount is an account as a viewer is told it: At is its place among Chrome's, and New one that
// never signed in to the site.
type toldAccount struct {
	At       int    `json:"at"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	Provider string `json:"provider"`
	New      bool   `json:"new,omitempty"`
}

// frameAttached is a frame of another site, on session, in the page or the frame that parent is of.
func (h *hub) frameAttached(session, parent string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.frames[session] = h.pageOfLocked(parent)
}

// pageOfLocked is the session of the page that session's frame is in, or session itself.
func (h *hub) pageOfLocked(session string) string {
	if page, ok := h.frames[session]; ok {
		return page
	}

	return session
}

// forgetAccountsLocked forgets session, a page's or a frame's, and what it asked.
func (h *hub) forgetAccountsLocked(session string) {
	maps.DeleteFunc(h.accounts, func(page string, a *accountAsk) bool { return page == session || a.session == session })
	maps.DeleteFunc(h.frames, func(frame, page string) bool { return frame == session || page == session })
}

// accountsAsked is Chrome showing a window about accounts on session's page. One that asks nothing of
// a person (a sign-in under way), and one that leaves the page its input and has no account to choose
// (a provider the person is signed out of), is not shown.
func (h *hub) accountsAsked(session string, params json.RawMessage) {
	var p struct {
		DialogID   string `json:"dialogId"`
		DialogType string `json:"dialogType"`
		Title      string `json:"title"`
		Subtitle   string `json:"subtitle"`
		Accounts   []struct {
			Name       string `json:"name"`
			Email      string `json:"email"`
			ConfigURL  string `json:"idpConfigUrl"`
			LoginState string `json:"loginState"`
		} `json:"accounts"`
	}

	if json.Unmarshal(params, &p) != nil || p.DialogID == "" {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	// WHATEVER WAS ASKED BEFORE IT IS OVER: a page has one such window.
	page := h.pageOfLocked(session)
	delete(h.accounts, page)

	defer h.tellDialogLocked()

	// THE WORDS ARE CHROME'S, which name the site that asks, a frame's among them, and the provider.
	ask := &accountAsk{session: session, chrome: p.DialogID, message: clip(p.Title)}
	if p.Subtitle != "" {
		ask.message = clip(p.Title + "\n" + p.Subtitle)
	}

	switch {
	case p.DialogType == "AccountChooser" && len(p.Accounts) > 0:
		ask.kind = kindAccounts

		for at, a := range p.Accounts {
			provider := ""
			if u, err := url.Parse(a.ConfigURL); err == nil {
				provider = u.Host
			}

			// ONE THAT CANNOT BE SHOWN WHOLE IS NOT OFFERED: cut, its address could read as another's.
			// A provider's host has none of what JSON writes six bytes for, so the report stays bounded.
			if len(a.Email) > maxAccountEmail || len(provider) > maxProvider || strings.ContainsAny(provider, "&<>") {
				continue
			}

			ask.accounts = append(ask.accounts, toldAccount{At: at, Name: clipTo(a.Name, maxAccountName), Email: a.Email,
				Provider: provider, New: a.LoginState == "SignUp"})

			if len(ask.accounts) == maxAccounts {
				break
			}
		}
	case p.DialogType == "Error":
		ask.kind = kindAccountError
	default:
		return
	}

	h.dialogs++
	ask.id = h.dialogs
	h.accounts[page] = ask
}

// accountsClosed is that window gone: answered by a viewer, by an application or by its page going.
func (h *hub) accountsClosed(session string, params json.RawMessage) {
	var p struct {
		DialogID string `json:"dialogId"`
	}

	if json.Unmarshal(params, &p) != nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	page := h.pageOfLocked(session)
	if a := h.accounts[page]; a != nil && a.session == session && a.chrome == p.DialogID {
		delete(h.accounts, page)
		h.tellDialogLocked()
	}
}

// told is what a viewer is told of it.
func (a *accountAsk) told(p livePage) *toldDialog {
	return &toldDialog{Page: p.target, ID: a.id, Type: a.kind, URL: p.url, Message: a.message, Accounts: a.accounts}
}

// answerAccounts answers the choice of account a names for v, if v holds input and it is the one
// shown: with the account it chose, or with none, as a person closing Chrome's window does. Under the
// input lock. It says whether a named one.
func (h *hub) answerAccounts(ctx context.Context, v *viewer, a dialogAnswer) bool {
	var ask *accountAsk

	still := func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()

		p, ok := h.currentLocked()
		if !ok || !v.input || !h.holdsLocked(v) || p.target != a.Page || p.dialog != nil || h.signInLocked(p.target) != nil {
			return false
		}

		now := h.accounts[p.session]
		if now == nil || now.id != a.ID || (ask != nil && now != ask) {
			return false
		}

		ask = now

		return true
	}

	if !still() {
		return false
	}

	method, params := "FedCm.dismissDialog", map[string]any{"dialogId": ask.chrome}

	switch {
	case ask.kind == kindAccountError:
		method, params["dialogButton"] = "FedCm.clickDialogButton", "ErrorGotIt"
	case !*a.Accept:
		// AS A PERSON'S CLOSING IT: a site that asked of its own accord is not let ask again for a while,
		// and one whose button is pressed is.
		params["triggerCooldown"] = true
	case a.Account == nil || !slices.ContainsFunc(ask.accounts, func(o toldAccount) bool { return o.At == *a.Account }):
		return true
	default:
		method, params["accountIndex"] = "FedCm.selectAccount", *a.Account
	}

	cctx, cancel := context.WithTimeout(ctx, inputCallBound)
	defer cancel()

	if err := h.cdp.CallIf(cctx, &commit{by: &v.act, still: still}, ask.session, method, params, nil); err != nil && !errors.Is(err, errCDPNotSent) {
		h.log.Info("an answer about an account was not delivered")
	}

	return true
}
