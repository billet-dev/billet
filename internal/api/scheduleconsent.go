package api

import (
	"net/http"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/webauth"
)

// A schedule's consent (#1321, ADR-056): a mode that runs commands with nobody asked runs only on
// its owner's own word. A call from anything but the owner's own hand (webauth.Grant.OwnHand: a
// connector through MCP, or another client with a token for the API) may be an agent's own,
// reading what someone else wrote, so it is held to ConsentGuard, in the act's own transaction.

// RefuseBypass refuses the mode that lets an unattended agent do anything, asked by anything but
// its owner's own hand.
func RefuseBypass(mode string) *Refusal {
	if mode != PermissionBypass {
		return nil
	}

	return &Refusal{Status: http.StatusForbidden, Code: CodeForbidden,
		Message: "a schedule's bypassPermissions mode is set only by its owner's own hand, in billet's app or with " +
			"billet ws schedule, never through MCP or another client"}
}

// bypassGuard refuses any act on a schedule in bypassPermissions but to pause it or move it to
// another mode: what such a schedule asks is set, and fired, only by its owner's own hand. Firing
// one is judged as an edit that changes nothing, which is refused.
func bypassGuard(mode string, edit ScheduleEdit) *Refusal {
	if edit.PermissionMode != nil {
		return RefuseBypass(string(*edit.PermissionMode))
	}

	if edit.Paused != nil && *edit.Paused && edit == (ScheduleEdit{Paused: edit.Paused}) {
		return nil
	}

	return RefuseBypass(mode)
}

// awaitingConfirmation refuses what only a schedule's owner's own confirmation may do to one in
// auto: resume it, or fire it while it is paused.
func awaitingConfirmation(name string) *Refusal {
	return &Refusal{Status: http.StatusForbidden, Code: CodeForbidden, Message: AwaitingConfirmation(name)}
}

// ConsentGuard is what anything but a schedule's owner's own hand may do to it, judged on it as
// the act's own transaction reads it: bypassPermissions is set and fired only by its owner's own
// hand (bypassGuard); a schedule in auto or acceptEdits, whose agent works on its prompt with
// nobody there, may be made or changed only paused, and starts only when its owner resumes it: a
// resume of one is refused, a firing of one paused is refused, and a change to what one not
// paused runs (its prompt, mode, ref or golden) pauses it again (#1623: every mode a connector
// can name waits for the owner).
func ConsentGuard(s ScheduleState, edit *ScheduleEdit) *Refusal {
	if r := bypassGuard(s.PermissionMode, *edit); r != nil {
		return r
	}

	mode := s.PermissionMode
	if edit.PermissionMode != nil {
		mode = string(*edit.PermissionMode)
	}

	if !Unattended(mode) {
		return nil
	}

	switch {
	case edit.Paused != nil && !*edit.Paused:
		return awaitingConfirmation(s.Name)
	case *edit == (ScheduleEdit{}):
		// A FIRING, or a change of nothing: an auto schedule paused awaits its owner.
		if s.Paused {
			return awaitingConfirmation(s.Name)
		}
	case changesWhatRuns(s, *edit) && !s.Paused:
		paused := true
		edit.Paused = &paused
	}

	return nil
}

// PausedUnconfirmed is a create's decision for anything but its owner's own hand: refused in
// bypassPermissions, and a schedule in auto or acceptEdits saved paused, in the create's own
// insert, awaiting its owner's confirmation.
func PausedUnconfirmed(c *ScheduleCreate) *Refusal {
	if r := RefuseBypass(string(c.PermissionMode)); r != nil {
		return r
	}

	c.Paused = Unattended(string(c.PermissionMode))

	return nil
}

// Unattended says a schedule in mode runs its agent on its prompt with nobody there to ask, so
// it starts only on its owner's own confirmation: auto and acceptEdits. bypassPermissions is
// refused outright, and the default is never saved.
func Unattended(mode string) bool {
	return mode == PermissionAuto || mode == string(schedule.PermissionAcceptEdits)
}

// changesWhatRuns says edit changes what a schedule's runs do: its prompt, its mode, the ref its
// checkout is opened at, or its golden.
func changesWhatRuns(s ScheduleState, edit ScheduleEdit) bool {
	return edit.Prompt != nil && *edit.Prompt != s.Prompt ||
		edit.PermissionMode != nil && string(*edit.PermissionMode) != string(s.PermissionMode) ||
		edit.Ref != nil && *edit.Ref != s.Ref || edit.Golden != nil && *edit.Golden != s.Golden
}

// consentFor is the guard g's acts on a schedule are held to: none for its owner's own hand,
// ConsentGuard for anything else.
func consentFor(g *webauth.Grant) ScheduleGuard {
	if g.OwnHand() {
		return nil
	}

	return ConsentGuard
}
