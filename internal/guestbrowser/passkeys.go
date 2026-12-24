package guestbrowser

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"
)

// PasskeyAnswer is what became of the passkey requests the engine's own page made (#2452), from
// this closed set.
type PasskeyAnswer string

const (
	// PasskeysRefused is each of them told NotAllowedError at once, before Chrome opened a dialog.
	PasskeysRefused PasskeyAnswer = "refused"
	// PasskeysNotRefused is any of them left waiting or satisfied: a page's request may
	// open the dialog that takes a person's clicks and keys.
	PasskeysNotRefused PasskeyAnswer = "not_refused"
)

// passkeyBound bounds the whole check: its page's load, both requests, and the page closed.
const passkeyBound = 30 * time.Second

// passkeyUnready is the page's word for itself where a request would be refused whatever Chrome's
// filter does: it has no focus, no secure context or no API.
const passkeyUnready = "unready"

// judgePasskeys judges what the page was told of its two requests, to create a passkey and to sign
// in with one: refused only where both were told what a person's Cancel is, not refused where
// either was left waiting or satisfied, and could not tell for anything else.
func judgePasskeys(told []string) (PasskeyAnswer, error) {
	if slices.Contains(told, "waiting") || slices.Contains(told, "satisfied") {
		return PasskeysNotRefused, nil
	}

	if len(told) != 2 || told[0] != "NotAllowedError" || told[1] != "NotAllowedError" {
		return "", errors.New("guestbrowser: the passkey page never reached Chrome's filter")
	}

	return PasskeysRefused, nil
}

// answerPasskeys answers a passkeys request, which names only the running launch.
func answerPasskeys(ctx context.Context, conn net.Conn, req controlRequest, b Browsers) controlReply {
	if len(req.Identity) != 0 || req.Profile != 0 || req.Save || req.Learn || req.probing() || req.Hosts != nil ||
		req.RecordHosts || !launchShape.MatchString(req.Launch) {
		return refused(ErrRequestInvalid)
	}

	if err := conn.SetDeadline(time.Now().Add(passkeyBound + requestBound)); err != nil {
		return refused(ErrInternal)
	}

	answer, err := b.Passkeys(ctx, req.Launch)
	if err != nil {
		return refused(err)
	}

	if answer != PasskeysRefused && answer != PasskeysNotRefused {
		return refused(ErrInternal)
	}

	return controlReply{OK: true, State: StateRunning, Launch: req.Launch, Passkeys: answer}
}

// PasskeysOn asks the engine on conn whether launch's browser refuses passkey requests (#2452), the
// launch held to a list of allowed hosts where listed says so.
// An engine older than the request refuses it, which is ErrEngineTooOld; anything that cannot be
// read, an answer outside the closed set among it, is ErrUnknown: could not tell, never refused.
func PasskeysOn(ctx context.Context, conn net.Conn, launch string, listed bool) (PasskeyAnswer, error) {
	if !launchShape.MatchString(launch) {
		return "", ErrRequestInvalid
	}

	unbind, err := bound(ctx, conn, passkeyBound+requestBound)
	if err != nil {
		return "", err
	}
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opPasskeys, Launch: launch, Listed: listed}); err != nil {
		return "", err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br, expect{refusals: probeRefusals, members: []string{"ok", "state", "launch", "passkeys"}})

	switch {
	case errors.Is(err, ErrRequestInvalid):
		return "", fmt.Errorf("%w: %w", ErrEngineTooOld, err)
	case err != nil:
		return "", err
	}

	if (r.Passkeys != PasskeysRefused && r.Passkeys != PasskeysNotRefused) || r.State != StateRunning ||
		r.Launch != launch || r.Product != "" || r.Profile != 0 || len(r.Identity) != 0 || !endsHere(br, false) {
		return "", ErrUnknown
	}

	return r.Passkeys, nil
}
