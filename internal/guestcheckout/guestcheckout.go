// Package guestcheckout is how a workspace's node and control plane learn what its
// guest's checkout holds that is nowhere else (#1039): changes not committed and commits
// not on the remote, as the guest's git reports them. `billet guest checkout serve` in
// the guest answers; the node's provider and, through a relay stream, the control plane
// ask.
//
// THE PROTOCOL IS ONE REQUEST AND ONE ANSWER ON VSOCK Port. The asker writes one line,
// "report", "freeze" or "hold"; the guest answers one line, a Report as JSON. A report is
// read and changes nothing. A freeze first holds every write to the checkout (FIFREEZE),
// then reports, and keeps the checkout frozen until the connection closes or
// FreezeBound passes, whichever is first: the node stops the workspace's VMM while it
// holds the connection, so a clean answer and the destroy it allows see the same
// checkout (#1062's review of #517). A hold holds every write whatever the checkout
// holds, asks git nothing, and lets go as soon as the connection ends in any way or
// FreezeBound passes: the node snapshots the checkout's volume for a fork's view while it
// holds the connection, so the view is a checkout no write was halfway through (#1150).
//
// AND THE OWNER'S HOME IS SETTLED BEFORE THE VM IS STOPPED (#1316). A workspace's VMM is
// stopped with SIGKILL, so what its guest wrote to the owner's home and never flushed is
// lost from the home: the coding agent's latest turns among it. "settle" ends the coding
// agent (SIGTERM to its unit, a bounded wait for it to write its own last state) and then
// syncs the home and the checkout; "sync" only syncs, for a suspend that keeps the agent
// running; "resume-agent" starts the agent again, for a removal refused after it was
// settled. Each is answered Settled, Synced or Restarted, or Unsettled for a closed reason.
//
// AND ITS OWNER STARTS THE AGENT AGAIN (#1462): "start-agent" and "restart-agent" are answered
// Accepted at once, the start carried out after the answer, or Unsettled for a closed reason
// (start.go).
//
// WHAT THE GUEST SAYS IS ITS GUEST'S CLAIM, labelled so wherever it is shown, bounded,
// and decides nothing but that guest's own removal: an answer the asker cannot read, or
// any answer but "saved", refuses the removal it was asked for.
//
// A leaf: the standard library, and x/sys/unix for the guest's listener and its freeze.
package guestcheckout

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/guestclone"
)

// Port is the guest's checkout service's vsock port: below 1024, so a process in the
// guest without CAP_NET_BIND_SERVICE cannot bind it (measured for 1008 and 1023 on the
// guest kernel, guestsecrets.Port), beside the secrets' receiver's 1008.
const Port = 1009

// The requests, each one line.
const (
	// RequestReport asks what the checkout holds, and changes nothing.
	RequestReport = "report"
	// RequestFreeze holds every write to the checkout, then asks what it holds, and
	// keeps it held until the connection closes or FreezeBound passes.
	RequestFreeze = "freeze"
	// RequestHold holds every write to the checkout and keeps it held, whatever the
	// checkout holds, until the connection ends or FreezeBound passes (#1150): the hold a
	// view of a checkout is taken under. It asks nothing of git, and is answered Held.
	RequestHold = "hold"
	// RequestSettle ends the workspace's coding agent and syncs the owner's home and the
	// checkout, before the node stops the VM (#1316). It is answered Settled, or Unsettled.
	RequestSettle = "settle"
	// RequestSync syncs the owner's home and the checkout and ends nothing, before a
	// suspend's capture, which keeps the agent running. It is answered Synced, or Unsettled.
	RequestSync = "sync"
	// RequestResumeAgent starts the coding agent again, on the conversation it ran, after a
	// removal settled it and was refused. It is answered Restarted, or Unsettled.
	RequestResumeAgent = "resume-agent"
	// RequestSuspend, followed by its attempt (the generation it captures) and, when its
	// owner asked, RequestEndHolders, prepares the guest for its suspension's capture (#514,
	// ADR-017), behind the barrier (barrier.go): the coding agent ends, every application is
	// frozen, the processes that hold the owner's home are named or ended, the home and the
	// checkout are synced and the home is unmounted. It is answered Suspended, or Unsettled:
	// before the unmount with everything it did undone, from the unmount on with the
	// applications still held until an unsuspend mounts the home again.
	RequestSuspend = "suspend"
	// RequestEndHolders follows a suspend's attempt when its owner asked for the processes
	// that hold the home to be ended rather than named (#514).
	RequestEndHolders = "end-holders"
	// RequestSaysEnded follows a suspend's RequestEndHolders when its node reads what a refused suspend
	// ended (#1685): the answer of one refused for holders then names, beside them, those it ended
	// (Report.Ended). A guest older than it refuses the request whole, so a node asks it only of one at
	// guesthold.SaysEndedRevision.
	RequestSaysEnded = "says-ended"
	// RequestWake, followed by its attempt and the node's time in Unix nanoseconds, releases
	// a restored suspension once the node has pushed it its new compute's home: the home
	// proved mounted, the clock set to the node's when it is off, the agent started, and the
	// applications thawed last. It is answered Woken, or Unsettled with the applications
	// still held.
	RequestWake = "wake"
	// RequestUnsuspend, followed by its attempt and the node's time as a wake's is, releases
	// a guest whose suspend was aborted and whose VM never stopped: its owner's home is
	// mounted again from the document its receiver last confirmed, since its compute and its
	// key are the same ones, and then it is released as a wake is. It is answered Woken, or
	// Unsettled with the applications still held.
	RequestUnsuspend = "unsuspend"
	// RequestStartAgent is the workspace's owner's start of a coding agent that has ended, on
	// its conversation (#1462), and RequestRestartAgent the same of one that may still run,
	// whose session is ended first. Each is answered Accepted at once, its start carried out
	// after the answer, or Unsettled for a closed reason. Either may name a new conversation
	// after its word (#1526, StartRequest), which the agent begins on instead.
	RequestStartAgent   = "start-agent"
	RequestRestartAgent = "restart-agent"
)

// State is what a report says of the checkout.
type State string

const (
	// Saved is a checkout that holds nothing that is nowhere else.
	Saved State = "saved"
	// Unsaved is one that holds changes not committed or commits not on the remote.
	Unsaved State = "unsaved"
	// Unread is one whose contents the guest could not tell, for a closed reason.
	Unread State = "unread"
	// Held is a hold's answer: every write to the checkout held, and nothing asked of what
	// it holds.
	Held State = "held"
	// Settled is a settle's answer: the agent ended within its bound, and the home and the
	// checkout synced after it.
	Settled State = "settled"
	// Synced is a sync's answer: the home and the checkout synced.
	Synced State = "synced"
	// Restarted is a resume-agent's answer: the agent's unit started again.
	Restarted State = "restarted"
	// Suspended is a suspend's answer: the agent ended, the applications frozen, the home
	// and the checkout synced and the home unmounted.
	Suspended State = "suspended"
	// Woken is a wake's answer: the clock the node's, the agent started and the
	// applications thawed.
	Woken State = "woken"
	// Unsettled is a settle, sync or resume-agent that could not be done, for a closed
	// reason: what the home holds of the guest's last writes is could-not-tell. An owner's
	// start that is refused is answered Unsettled too, for a reason of the same set.
	Unsettled State = "unsettled"
	// Accepted is an owner's start admitted (#1462): it is carried out after the answer, under
	// the Request the answer names, and what became of it is read from the agent's state.
	Accepted State = "accepted"
)

// Why a checkout is unread: a closed set, so an asker names one without quoting the
// guest.
const (
	// WhyNoCheckout is a guest with no checkout mounted where it is served.
	WhyNoCheckout = "no_checkout"
	// WhyOwner is a checkout whose owner git cannot be run as.
	WhyOwner = "owner"
	// WhyGit is git failing, or not answering within GitBound.
	WhyGit = "git"
	// WhySubmodules is a repository holding submodules, which git would read under
	// each submodule's own configuration.
	WhySubmodules = "submodules"
	// WhyFreeze is a checkout whose writes could not be held.
	WhyFreeze = "freeze"
	// WhyBusy is a freeze asked while another holds the checkout.
	WhyBusy = "busy"
	// WhyRequest is a request the guest does not know.
	WhyRequest = "request"
	// WhyLayout is a checkout whose repository the report cannot judge: a linked
	// worktree's, whose index and refs live where no freeze of the checkout holds them;
	// one configured from another file, or with a URL rewritten; or one whose remotes'
	// tracking refs could be one another's.
	WhyLayout = "layout"
	// WhyHidden is a repository whose index marks entries git is told not to look at
	// (assume-unchanged, skip-worktree), whose edits status would not show.
	WhyHidden = "hidden"
)

// Why a home is unsettled: a closed set of its own.
const (
	// WhyAgent is a coding agent that did not end, or start again, within its bound.
	WhyAgent = "agent"
	// WhySync is a home or a checkout whose sync failed, or did not end within its bound.
	WhySync = "sync"
	// WhyNoAgent is a service given no agent to settle, or a guest with no agent to start.
	WhyNoAgent = "no_agent"
	// WhyApps is a suspend whose applications could not all be proved frozen, a unit outside
	// what the barrier keeps running found running, or a wake whose could not be thawed.
	WhyApps = "apps"
	// WhyHome is a suspend whose home could not be proved the one its kept document names,
	// or could not be unmounted, or a wake or an unsuspend whose home is not mounted.
	WhyHome = "home"
	// WhyHolders is a suspend refused because processes hold the owner's home, which it
	// names, or whose holders could not all be ended.
	WhyHolders = "holders"
	// WhyClock is a wake whose clock could not be set to the node's.
	WhyClock = "clock"
	// WhyBarrier is a request the barrier refuses while it holds the guest, or whose journal
	// could not be read: a settle, a sync or a resume-agent mid-suspension, or a suspend,
	// wake or unsuspend of another attempt than the one it holds.
	WhyBarrier = "barrier"
	// WhyStarting is an owner's start asked while a start of the agent is under way: another
	// owner's start, a refused removal's, or one systemd is still carrying out (#1462).
	WhyStarting = "starting"
	// WhySettling is an owner's start asked while a settle holds the agent for its VM's stop, or
	// while whether one holds cannot be read.
	WhySettling = "settling"
	// WhyRestarting is an owner's start asked while the agent's supervisor is starting it again.
	WhyRestarting = "restarting"
	// WhyRunning is an owner's start, not a restart, asked of an agent whose session is up.
	WhyRunning = "running"
)

var whys = map[string]bool{
	WhyNoCheckout: true, WhyOwner: true, WhyGit: true, WhySubmodules: true, WhyFreeze: true, WhyBusy: true,
	WhyRequest: true, WhyLayout: true, WhyHidden: true, WhyBarrier: true,
}

var unsettledWhys = map[string]bool{WhyAgent: true, WhySync: true, WhyNoAgent: true, WhyApps: true, WhyHome: true,
	WhyHolders: true, WhyClock: true, WhyBarrier: true, WhyBusy: true, WhyStarting: true, WhySettling: true,
	WhyRestarting: true, WhyRunning: true, WhyWorking: true}

// The bounds, sized from what was measured on 2026-12-01 on the shared Linux host
// (git 2.43.0, a loop-mounted ext4 as the checkout, its owner not root): a frozen
// checkout's status and log together took 30 ms, and nothing written while it was
// frozen landed until it was thawed.
const (
	// GitBound is how long one report's git may take, all of it.
	GitBound = 10 * time.Second
	// AnswerBound is how long an asker waits for the answer to its request.
	AnswerBound = GitBound + 3*time.Second
	// FreezeBound is the most a checkout stays frozen, from the moment it was frozen,
	// whatever the asker does: a node that stops answering never leaves its guest
	// unable to write.
	FreezeBound = 20 * time.Second
	// StopWithin is the most a node may take, from writing "freeze", to signal the
	// workspace's VMM: the guest freezes after it reads the request, so its own bound
	// ends later than this one by the margin at least.
	StopWithin = FreezeBound - 5*time.Second
)

// The bounds a report is held to.
const (
	// MaxNamed is the most names a report gives of each kind, the rest counted.
	MaxNamed = 50
	// MaxName is the most bytes a name is given.
	MaxName = 200
	// MaxCount is the most a report counts of each kind beyond what it names.
	MaxCount = 1 << 30
	// maxAnswer bounds an answer's line: every name at its longest with JSON's escapes
	// around it, well past what MaxNamed and MaxName allow.
	maxAnswer = 64 << 10
	// maxRequest bounds a request's line: an unsuspend's, its attempt and its node's time the
	// longest.
	maxRequest = 80
	// MaxHolders is the most holders of the home an answer names, the rest counted.
	MaxHolders = 8
)

// Report is what the guest's checkout holds that is nowhere else, as the guest says.
type Report struct {
	State State `json:"state"`
	// Uncommitted are paths with changes not committed, and UncommittedMore how many
	// more there are.
	Uncommitted     []string `json:"uncommitted,omitempty"`
	UncommittedMore int      `json:"uncommitted_more,omitempty"`
	// Unpushed are commits on no remote-tracking ref, each its short id and subject, and
	// UnpushedMore how many more.
	Unpushed     []string `json:"unpushed,omitempty"`
	UnpushedMore int      `json:"unpushed_more,omitempty"`
	// Why is an unread report's reason, one of the closed set.
	Why string `json:"why,omitempty"`
	// Branch is the branch a read checkout is on, by its short name, empty when detached
	// or none (#1037): what a conversation its agent held is resumed on by default. A
	// reader older than it refuses the member, which leaves a removal could-not-tell.
	Branch string `json:"branch,omitempty"`
	// Holders are the processes that hold the owner's home (#514): those a suspend refused
	// for, or those it ended at its owner's asking, and HoldersMore how many more there
	// were. Only a suspend's answer names any, and every one is the guest's word.
	Holders     []Holder `json:"holders,omitempty"`
	HoldersMore int      `json:"holders_more,omitempty"`
	// Ended are the holders a refused suspend proved it ended before it was refused, and EndedMore
	// how many more (#1685): beside a refusal alone, and only to a node that asked (RequestSaysEnded),
	// since a reader older than it refuses the member. Every one is the guest's word.
	Ended     []Holder `json:"ended,omitempty"`
	EndedMore int      `json:"ended_more,omitempty"`
	// Request is an Accepted start's own identity, 32 lower-case hexadecimal digits, which
	// the agent's state names its outcome by (#1462), beside Accepted alone.
	Request string `json:"request,omitempty"`
}

// Holder is a process that holds the owner's home, as the guest names it: its pid, the
// account it runs as, its command's name and the path through which it holds the home
// (its working directory, or a file it has open or mapped), each a Name. The guest's word,
// shown labelled so, and never put in an error.
type Holder struct {
	PID     int    `json:"pid"`
	User    string `json:"user"`
	Command string `json:"command"`
	Path    string `json:"path"`
	// start is the process's start time as the scan read it, which with its pid names the
	// process an end may signal; never written to an answer or a journal.
	//nolint:unused,nolintlint // read by holders_linux.go alone: unused elsewhere, and used on Linux
	start uint64
}

// check refuses a holder this package would not write.
func (h Holder) check() error {
	if h.PID <= 0 || h.PID > maxPID {
		return fmt.Errorf("%w: a holder whose pid is not one", ErrMalformed)
	}

	for _, field := range []string{h.User, h.Command, h.Path} {
		if field == "" || len(field) > MaxName || !printable(field) {
			return fmt.Errorf("%w: a holder with a name that is empty, longer than %d bytes or not printable",
				ErrMalformed, MaxName)
		}
	}

	return nil
}

// maxPID is the most a Linux pid can be (PID_MAX_LIMIT on 64-bit).
const maxPID = 1 << 22

// ErrMalformed is an answer that is not a report this package writes.
var ErrMalformed = errors.New("guestcheckout: the guest's answer is not a report")

// Check refuses a report this package would not write: a state outside the set, names
// for a saved or an unread checkout, an unsaved one naming nothing, too many names, a
// name too long or not printable UTF-8, a count below zero, or a reason outside the set.
// Its words quote nothing of the report.
func (r Report) Check() error {
	// EACH COUNT JUDGED ON ITS OWN, so no sum of a guest's numbers can wrap to nothing.
	named := len(r.Uncommitted) > 0 || len(r.Unpushed) > 0 || r.UncommittedMore > 0 || r.UnpushedMore > 0
	holders := len(r.Holders) > 0 || r.HoldersMore > 0

	switch {
	case r.UncommittedMore < 0 || r.UnpushedMore < 0 || r.UncommittedMore > MaxCount || r.UnpushedMore > MaxCount:
		return fmt.Errorf("%w: a count below zero or past %d", ErrMalformed, MaxCount)
	case len(r.Uncommitted) > MaxNamed || len(r.Unpushed) > MaxNamed:
		return fmt.Errorf("%w: more than %d names of a kind", ErrMalformed, MaxNamed)
	case r.HoldersMore < 0 || r.HoldersMore > MaxCount || len(r.Holders) > MaxHolders:
		return fmt.Errorf("%w: more than %d holders named, or a count of them below zero or past %d", ErrMalformed,
			MaxHolders, MaxCount)
	case r.HoldersMore > 0 && len(r.Holders) < MaxHolders:
		return fmt.Errorf("%w: holders counted beyond fewer than %d named", ErrMalformed, MaxHolders)
	}

	for _, h := range r.Holders {
		if err := h.check(); err != nil {
			return err
		}
	}

	// HOLDERS ONLY IN A SUSPEND'S ANSWER: those it ended, or those it refused for.
	if holders && r.State != Suspended && (r.State != Unsettled || r.Why != WhyHolders) {
		return fmt.Errorf("%w: holders named in an answer that is not a suspend's", ErrMalformed)
	}

	// WHAT A REFUSED SUSPEND ENDED, beside a refusal alone, bounded as its holders are.
	switch ended := len(r.Ended) > 0 || r.EndedMore != 0; {
	case ended && r.State != Unsettled:
		return fmt.Errorf("%w: ended holders named beside anything but a refusal", ErrMalformed)
	case r.EndedMore < 0 || r.EndedMore > MaxCount || len(r.Ended) > MaxHolders:
		return fmt.Errorf("%w: more than %d ended holders named, or a count of them below zero or past %d",
			ErrMalformed, MaxHolders, MaxCount)
	case r.EndedMore > 0 && len(r.Ended) < MaxHolders:
		return fmt.Errorf("%w: ended holders counted beyond fewer than %d named", ErrMalformed, MaxHolders)
	}

	for _, h := range r.Ended {
		if err := h.check(); err != nil {
			return err
		}
	}

	for _, names := range [][]string{r.Uncommitted, r.Unpushed} {
		for _, n := range names {
			if n == "" || len(n) > MaxName || !printable(n) {
				return fmt.Errorf("%w: a name that is empty, longer than %d bytes or not printable", ErrMalformed,
					MaxName)
			}
		}
	}

	// A BRANCH ONLY OF A CHECKOUT READ, and only one the ref grammar takes: it is the
	// default ref of a create, and a name git would not take is none the guest writes.
	if r.Branch != "" && (r.State == Unread || guestclone.CheckRef(r.Branch) != nil || guestclone.IsCommit(r.Branch)) {
		return fmt.Errorf("%w: a branch on an unread checkout, or one git would not name", ErrMalformed)
	}

	// A START'S IDENTITY BESIDE AN ACCEPTED START ALONE, and always beside one.
	if (r.State == Accepted) != (r.Request != "") || r.Request != "" && !IsStartRequest(r.Request) {
		return fmt.Errorf("%w: a start's identity beside anything but an accepted start, or one that is not one",
			ErrMalformed)
	}

	switch r.State {
	case Saved:
		if named || r.Why != "" {
			return fmt.Errorf("%w: a saved checkout that names something", ErrMalformed)
		}
	case Unsaved:
		if !named || r.Why != "" {
			return fmt.Errorf("%w: an unsaved checkout that names nothing", ErrMalformed)
		}
	case Unread:
		if named || !whys[r.Why] {
			return fmt.Errorf("%w: an unread checkout without one reason of the set", ErrMalformed)
		}
	case Held, Settled, Synced, Restarted, Suspended, Woken, Accepted:
		if named || r.Why != "" || r.Branch != "" {
			return fmt.Errorf("%w: a %s answer that names something", ErrMalformed, r.State)
		}
	case Unsettled:
		if named || r.Branch != "" || !unsettledWhys[r.Why] {
			return fmt.Errorf("%w: an unsettled answer without one reason of its set", ErrMalformed)
		}
	default:
		return fmt.Errorf("%w: a state outside the set", ErrMalformed)
	}

	return nil
}

// printable says s is UTF-8 with no control character.
func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}

	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}

	return true
}

// Name is s as a report may give it: printable, its control characters and invalid
// bytes each a '?', and at most MaxName bytes, cut at a rune's start.
func Name(s string) string {
	var b strings.Builder

	for _, r := range strings.ToValidUTF8(s, "?") {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			r = '?'
		}

		if b.Len()+utf8.RuneLen(r) > MaxName {
			break
		}

		b.WriteRune(r)
	}

	return b.String()
}

// unread is a report of why the checkout could not be read.
func unread(why string) Report { return Report{State: Unread, Why: why} }

// unsettled is an answer of why the home could not be settled.
func unsettled(why string) Report { return Report{State: Unsettled, Why: why} }

// Encode is r as one line of the protocol, its newline included. HTML's characters are
// not escaped, so a name's encoding is bounded by twice its length.
func Encode(r Report) ([]byte, error) {
	if err := r.Check(); err != nil {
		return nil, err
	}

	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(r); err != nil {
		return nil, fmt.Errorf("guestcheckout: encode a report: %w", err)
	}

	if b.Len() > maxAnswer {
		return nil, fmt.Errorf("guestcheckout: a report of %d bytes, more than %d", b.Len(), maxAnswer)
	}

	return b.Bytes(), nil
}

// reportMembers are a report's members, as its JSON names them.
var reportMembers = map[string]bool{
	"state": true, "uncommitted": true, "uncommitted_more": true, "unpushed": true, "unpushed_more": true,
	"why": true, "branch": true, "holders": true, "holders_more": true, "ended": true, "ended_more": true,
	"request": true,
}

// ReadReport reads one answer from r: one line of at most maxAnswer bytes, one JSON
// object naming only a report's members, each once and exactly as they are spelled (the
// decoder would match one in another case, and keep the last of two), that Check accepts.
// Anything else is ErrMalformed, and its words quote nothing the guest wrote. The caller
// bounds the time.
func ReadReport(r io.Reader) (Report, error) {
	return readReport(bufio.NewReader(r))
}

// readReport is ReadReport from a reader of bytes.
func readReport(r io.ByteReader) (Report, error) {
	line, err := readLine(r, maxAnswer)
	if err != nil {
		return Report{}, err
	}

	if !exactMembers(line, reportMembers) {
		return Report{}, fmt.Errorf("%w: it names a member it does not have, or one twice", ErrMalformed)
	}

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()

	var rep Report
	if err := dec.Decode(&rep); err != nil {
		return Report{}, fmt.Errorf("%w: it is not one JSON report", ErrMalformed)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Report{}, fmt.Errorf("%w: it holds more than one JSON value", ErrMalformed)
	}

	if err := rep.Check(); err != nil {
		return Report{}, err
	}

	return rep, nil
}

// exactMembers reports whether line is a JSON object whose members are each one of members,
// spelled exactly, once, and none of them null.
func exactMembers(line []byte, members map[string]bool) bool {
	dec := json.NewDecoder(bytes.NewReader(line))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] || !members[key] {
			return false
		}

		seen[key] = true

		// NO null: it decodes as the member's zero, which would read as a known zero. NOR A START'S
		// IDENTITY NAMED EMPTY (#1462), which would read as none named.
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) ||
			key == "request" && bytes.Equal(bytes.TrimSpace(value), []byte(`""`)) {
			return false
		}

		// EACH HOLDER HELD TO THE SAME: its own members, each once, exactly, none null.
		if key == "holders" && !exactHolders(value) {
			return false
		}
	}

	return true
}

// holderMembers are a holder's members, as its JSON names them.
var holderMembers = map[string]bool{"pid": true, "user": true, "command": true, "path": true}

// exactHolders reports whether raw is a JSON array of objects each naming only a holder's
// members, spelled exactly, once, and none of them null.
func exactHolders(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return false
	}

	for dec.More() {
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return false
		}

		seen := map[string]bool{}

		for dec.More() {
			tok, err := dec.Token()

			key, ok := tok.(string)
			if err != nil || !ok || seen[key] || !holderMembers[key] {
				return false
			}

			seen[key] = true

			var value json.RawMessage
			if err := dec.Decode(&value); err != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return false
			}
		}

		if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
			return false
		}
	}

	_, err := dec.Token()

	return err == nil
}

// readLine reads one line of at most limit bytes, without its newline.
func readLine(r io.ByteReader, limit int) ([]byte, error) {
	var line []byte

	for len(line) <= limit {
		b, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("guestcheckout: read a line: %w", err)
		}

		if b == '\n' {
			return line, nil
		}

		line = append(line, b)
	}

	return nil, fmt.Errorf("%w: a line longer than %d bytes", ErrMalformed, limit)
}

// Ask writes request and reads the guest's answer. The caller bounds the time, and
// holds stream open for as long as a freeze is to last.
//
// READ A BYTE AT A TIME, never ahead: whatever the guest writes after its answer stays on
// the connection, where StillHeld finds it, rather than in a buffer nothing reads.
func Ask(stream io.ReadWriter, request string) (Report, error) {
	switch request {
	case RequestReport, RequestFreeze, RequestHold, RequestSettle, RequestSync, RequestResumeAgent,
		RequestStartAgent, RequestRestartAgent:
	default:
		return Report{}, fmt.Errorf("guestcheckout: %q is not a request", request)
	}

	if _, err := io.WriteString(stream, request+"\n"); err != nil {
		return Report{}, fmt.Errorf("guestcheckout: write %q: %w", request, err)
	}

	return readReport(unbuffered{stream})
}

// Suspend asks the guest on stream to prepare for attempt's capture (RequestSuspend),
// ending the holders of its owner's home rather than refusing for them when endHolders, and
// reads its answer. saysEnded asks a refusal to say what it ended (RequestSaysEnded), only beside
// endHolders. The caller bounds the time: a suspend takes at most SuspendBound.
func Suspend(stream io.ReadWriter, attempt string, endHolders, saysEnded bool) (Report, error) {
	line := RequestSuspend + " " + attempt
	if endHolders {
		line += " " + RequestEndHolders

		if saysEnded {
			line += " " + RequestSaysEnded
		}
	}

	return askBarrier(stream, line, attempt)
}

// Wake asks the guest on stream to release attempt's restored suspension at the node's time
// at (RequestWake), and reads its answer. The caller bounds the time: a wake takes at most
// WakeBound.
func Wake(stream io.ReadWriter, attempt string, at time.Time) (Report, error) {
	return askBarrier(stream, RequestWake+" "+attempt+" "+strconv.FormatInt(at.UnixNano(), 10), attempt)
}

// Unsuspend asks the guest on stream to release attempt's aborted suspend at the node's time
// at (RequestUnsuspend), mounting its home again first, and reads its answer. The caller
// bounds the time: an unsuspend takes at most WakeBound.
func Unsuspend(stream io.ReadWriter, attempt string, at time.Time) (Report, error) {
	return askBarrier(stream, RequestUnsuspend+" "+attempt+" "+strconv.FormatInt(at.UnixNano(), 10), attempt)
}

// askBarrier writes one barrier request, refused here unless it is one the guest reads, and
// reads its answer.
func askBarrier(stream io.ReadWriter, line, attempt string) (Report, error) {
	if !isAttempt(attempt) {
		return Report{}, fmt.Errorf("guestcheckout: %q is not an attempt", attempt)
	}

	if _, ok := parseBarrierRequest(line); !ok {
		return Report{}, errors.New("guestcheckout: a barrier request this guest would not read")
	}

	if _, err := io.WriteString(stream, line+"\n"); err != nil {
		return Report{}, fmt.Errorf("guestcheckout: write a barrier request: %w", err)
	}

	return readReport(unbuffered{stream})
}

// unbuffered reads one byte at a time from r, and nothing more.
type unbuffered struct{ r io.Reader }

func (u unbuffered) ReadByte() (byte, error) {
	var b [1]byte

	for {
		n, err := u.r.Read(b[:])
		if n == 1 {
			return b[0], nil
		}

		if err != nil {
			return 0, err
		}
	}
}

// StillHeld reports whether conn, the connection a freeze was answered on, is still open
// with nothing more written on it: a read that waits out probe. Its close, anything the
// guest wrote, or a connection that cannot be given a deadline is not a freeze held.
//
// A SECOND LINE, NEVER THE PROOF: the guest closes the connection before every thaw it
// makes before its bound, but its close reaches the host on the transport's own time, so
// what proves a freeze held is that it was answered within StopWithin, before any bound
// the guest keeps.
func StillHeld(conn io.Reader, probe time.Duration) bool {
	d, ok := conn.(interface{ SetReadDeadline(t time.Time) error })
	if !ok || d.SetReadDeadline(time.Now().Add(probe)) != nil {
		return false
	}

	var b [1]byte

	n, err := conn.Read(b[:])

	return n == 0 && errors.Is(err, os.ErrDeadlineExceeded)
}

// confirmHold is the one byte a hold's asker may write without ending it: the guest answers
// it with Held while, and only while, it still holds the checkout.
const confirmHold = '?'

// ConfirmHeld asks the guest holding a hold on stream whether it still holds it, and
// answers true only on its Held, read by by. The guest answers only while it holds, and
// never once it has begun to let go, so an answer read after a snapshot was taken proves
// the hold held when the snapshot was; silence, a close or anything else does not.
func ConfirmHeld(stream io.ReadWriter, by time.Time) bool {
	d, ok := stream.(interface{ SetDeadline(t time.Time) error })
	if !ok || !time.Now().Before(by) || d.SetDeadline(by) != nil {
		return false
	}

	if _, err := stream.Write([]byte{confirmHold}); err != nil {
		return false
	}

	rep, err := readReport(unbuffered{stream})

	return err == nil && rep.State == Held
}

// Checkout is what the service reports and freezes: the guest's checkout, or a test's.
type Checkout interface {
	// Report is what the checkout holds, within ctx: an unread report for anything it
	// cannot tell, never an error.
	Report(ctx context.Context) Report
	// Freeze holds every write to the checkout, and answers what lets them go again,
	// which is safe to call more than once and from any goroutine.
	Freeze() (thaw func(), err error)
}

// Agent is the workspace's coding agent and what its guest keeps of the owner's home, which
// a node settles before it stops the VM (#1316).
type Agent interface {
	// End asks the agent to end and waits, within ctx, until it has.
	End(ctx context.Context) error
	// Sync writes back, within ctx, what the guest holds of the owner's home and of the
	// checkout.
	Sync(ctx context.Context) error
	// Start starts the agent again, within ctx, on the conversation it ran.
	Start(ctx context.Context) error
	// StartOwed says the last settle's end found an agent running, so its start is owed:
	// false where it found none, or no settle ended it (#514).
	StartOwed() (bool, error)
	// OweStart marks the agent's start owed again, so a Start whose taking of the settle's
	// marker was all that happened before its service restarted still starts it (#514).
	OweStart() error
}

// SettledMarker is the file a settle leaves while its VMM is being stopped (#1316): the
// coding agent's start refuses to start while it is there and its deadline has not passed,
// so a start queued at the guest's boot never runs after a settle answered, and a
// resume-agent removes it first. It holds its deadline, in Unix seconds: past it, no stop
// is under way for that settle, and the agent may start, by hand or by its unit. A settle
// that found no agent running writes "idle" after it, so a refused removal starts nothing
// its settle did not end.
const SettledMarker = "/run/billet/agent-settled"

// SettledFor is how long a settle's marker holds: the settle, the freeze's own bound, and a
// margin for the node's stop.
const SettledFor = SettleBound + FreezeBound + 30*time.Second

// SettledUntil is the deadline a settle's marker at path holds, and whether one is there
// and still holds at now: a marker that holds no deadline holds until SettledFor past its
// modification.
//
// A marker that is absent holds nothing; one that cannot be looked up or read (a directory
// at its path among them) is an error, which a start refuses by and the supervisor waits on,
// could-not-tell never being taken as absent nor as lapsed (#1463).
func SettledUntil(path string, now time.Time) (time.Time, bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	} else if err != nil {
		return time.Time{}, false, fmt.Errorf("guestcheckout: look up the settle's marker: %w", err)
	}

	until := info.ModTime().Add(SettledFor)

	raw, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("guestcheckout: read the settle's marker: %w", err)
	}

	if fields := strings.Fields(string(raw)); len(fields) > 0 {
		if secs, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			until = time.Unix(secs, 0)
		}
	}

	return until, now.Before(until), nil
}

// ErrNotEnded is an agent's Start that started nothing, since no settle ended it.
var ErrNotEnded = errors.New("guestcheckout: no settle ended the coding agent")

// ErrHandedOver is an agent's Start whose agent ended as it started, which its supervisor starts
// again (#1463): not started, and owing nothing, since the supervisor's restart is its own.
var ErrHandedOver = errors.New("guestcheckout: the coding agent ended as it started, and its supervisor starts it")

// The bounds of settling the home (#1316), from the request's reading to the answer: the
// asker's own bound is SettleBound and a little more.
const (
	// AgentEndBound is how long the agent is given to end on its own once asked.
	AgentEndBound = 4 * time.Second
	// SyncBound is how long the home's and the checkout's sync may take.
	SyncBound = 4 * time.Second
	// SettleBound is the most a settle takes, its agent's end and its sync.
	SettleBound = AgentEndBound + SyncBound
	// AgentStartBound is how long the agent's start again may take: its unit's stop (its
	// TimeoutStopSec, 5 s), and its start, which answers only once its session has stayed up
	// for ten seconds, a conversation begun under an id the home holds resumed once, each
	// start of Claude Code measured at 7 to 9 s on a home (agentStartBound is a minute).
	AgentStartBound = 2 * time.Minute
)

// Server answers the requests one checkout is asked: a report at any time, and one
// freeze at a time.
type Server struct {
	Checkout Checkout
	// Agent is what a settle, a sync and a resume-agent act on; nil answers each
	// Unsettled.
	Agent Agent
	// Barrier is a suspension's barrier (#514): what a suspend, a wake and an unsuspend act
	// on, and what a settle, a sync and a resume-agent are refused by while it holds the
	// guest. Nil answers a suspend, a wake and an unsuspend Unsettled, and refuses nothing
	// else.
	Barrier *Barrier
	// Starter is what an owner's start acts on (#1462); nil answers it Unsettled, no agent.
	Starter Starter
	// Publisher is what a head and a push act on (#1321); nil refuses each.
	Publisher Publisher
	// FreezeBound and GitBound default to the package's.
	FreezeBound time.Duration
	GitBound    time.Duration
	// Thawed, when set, is told each freeze has been let go, for a test.
	Thawed func()
	// Log, when set, is told what the service cannot say to its asker.
	Log *slog.Logger

	freezing sync.Mutex
	// pushing holds the one push at a time.
	pushing sync.Mutex
	// barrier is held by one suspend, wake, unsuspend, settle, sync or resume-agent at a
	// time, from its first step to its answer, and TRIED, never waited for: a request that
	// finds it held is refused busy at once, never queued behind a step that may outlive its
	// asker.
	barrier sync.Mutex

	// starts holds the one start of the agent at a time, an owner's or a refused removal's
	// (takeSlot), and started the owners' starts still carried out after their answers.
	startsOnce sync.Once
	starts     chan struct{}
	started    sync.WaitGroup
}

// gitBound is how long one git read the service asks may take.
func (s *Server) gitBound() time.Duration {
	if s.GitBound > 0 {
		return s.GitBound
	}

	return GitBound
}

// requestBound is how long a connection may take to say what it asks.
const requestBound = 5 * time.Second

// deadliner is a stream that can be given deadlines: a vsock connection, a pipe.
type deadliner interface {
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
}

// Answer answers one connection: it reads the request, and answers it. A freeze is let
// go on every path out of here: an answer that is not "saved", a failed write, the
// connection closing or sending anything, or FreezeBound passing, and the connection is
// closed before it is.
//
// NOT BY ctx ENDING ONCE "saved" IS ANSWERED: the node may be stopping the VM on that
// answer, so a service asked to stop goes on holding the freeze until the node lets go or
// the bound passes, both of which the node knows of. ctx ends a report git is still
// running, which answers unread and lets the freeze go.
func (s *Server) Answer(ctx context.Context, stream io.ReadWriter) error {
	freezeBound, gitBound := s.FreezeBound, s.GitBound
	if freezeBound <= 0 {
		freezeBound = FreezeBound
	}

	if gitBound <= 0 {
		gitBound = GitBound
	}

	d, bounded := stream.(deadliner)
	if bounded {
		if err := d.SetReadDeadline(time.Now().Add(requestBound)); err != nil {
			return fmt.Errorf("guestcheckout: bound the request: %w", err)
		}
	}

	r := bufio.NewReader(stream)

	// A PUBLISH'S LINE NAMES A BRANCH AND A REPOSITORY, past every other request's bound.
	line, err := readLine(r, maxPublishRequest)
	if err != nil {
		return err
	}

	if publishLine(string(line)) {
		return s.publish(ctx, stream, d, string(line))
	}

	// A TASK'S PROMPT FOLLOWS ITS LINE (#1623), read whole within the request's bound, or no task.
	if taskLine(string(line)) {
		task, ok := parseTask(string(line), r)
		if !ok {
			return s.write(stream, d, unread(WhyRequest))
		}

		return s.carryStart(ctx, stream, d, StartAsk{Restart: task.Interrupt, Task: &task})
	}

	if len(line) > maxRequest {
		return s.write(stream, d, unread(WhyRequest))
	}

	switch string(line) {
	case RequestReport:
		report, cancel := context.WithTimeout(ctx, gitBound)
		defer cancel()

		return s.write(stream, d, s.Checkout.Report(report))
	case RequestFreeze, RequestHold:
		// NEVER BESIDE A SUSPENSION'S BARRIER (#514): a freeze of the checkout held across its
		// sync would hold that sync in the kernel. Held for the whole of the freeze, so no
		// barrier step begins while one is held.
		unlock, refusal, ok := s.outsideBarrierHeld(unread(WhyBusy), unread(WhyBarrier))
		if !ok {
			return s.write(stream, d, refusal)
		}
		defer unlock()

		if string(line) == RequestFreeze {
			return s.freeze(ctx, stream, r, d, freezeBound, gitBound)
		}

		return s.hold(stream, r, d, freezeBound)
	case RequestSettle:
		return s.write(stream, d, s.outsideBarrier(func() Report { return s.settle(ctx) }))
	case RequestSync:
		return s.write(stream, d, s.outsideBarrier(func() Report { return s.sync(ctx) }))
	case RequestResumeAgent:
		return s.write(stream, d, s.outsideBarrier(func() Report { return s.resumeAgent(ctx) }))
	case RequestStartAgent, RequestRestartAgent:
		return s.carryStart(ctx, stream, d, StartAsk{Restart: string(line) == RequestRestartAgent})
	}

	// A START THAT NAMES A NEW CONVERSATION (#1526), its id after the start's word.
	if ask, ok := parseStartLine(string(line)); ok {
		return s.carryStart(ctx, stream, d, ask)
	}

	// A SUSPEND, A WAKE AND AN UNSUSPEND CARRY THEIR ATTEMPT, and nothing else but a
	// suspend's end-holders or a wake's time: anything else is none of them.
	req, ok := parseBarrierRequest(string(line))
	if !ok {
		return s.write(stream, d, unread(WhyRequest))
	}

	// WHEN IT WAS READ, by the monotonic clock, so a wake's node time is advanced by what
	// passed here before it is compared or set.
	req.received = time.Now()

	return s.write(stream, d, s.barrierAnswer(ctx, req))
}

// barrierRequest is one suspend, wake or unsuspend, as its line says it.
type barrierRequest struct {
	kind       string
	attempt    string
	endHolders bool
	// saysEnded asks a holders refusal to say what it ended (RequestSaysEnded, #1685).
	saysEnded bool
	at        time.Time
	received  time.Time
}

// parseBarrierRequest reads line as a suspend, a wake or an unsuspend: its word, an
// attempt of 32 lowercase hex characters, and a suspend's optional RequestEndHolders or a
// wake's or unsuspend's node time in Unix nanoseconds, written as FormatInt writes it.
func parseBarrierRequest(line string) (barrierRequest, bool) {
	fields := strings.Split(line, " ")
	if len(fields) < 2 || !isAttempt(fields[1]) {
		return barrierRequest{}, false
	}

	req := barrierRequest{kind: fields[0], attempt: fields[1]}

	switch req.kind {
	case RequestSuspend:
		switch {
		case len(fields) == 2:
		case len(fields) == 3 && fields[2] == RequestEndHolders:
			req.endHolders = true
		case len(fields) == 4 && fields[2] == RequestEndHolders && fields[3] == RequestSaysEnded:
			req.endHolders, req.saysEnded = true, true
		default:
			return barrierRequest{}, false
		}
	case RequestWake, RequestUnsuspend:
		if len(fields) != 3 {
			return barrierRequest{}, false
		}

		nanos, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || nanos <= 0 || strconv.FormatInt(nanos, 10) != fields[2] {
			return barrierRequest{}, false
		}

		req.at = time.Unix(0, nanos)
	default:
		return barrierRequest{}, false
	}

	return req, true
}

// isAttempt says s is an attempt's id: 32 lowercase hex characters, a generation's.
func isAttempt(s string) bool {
	if len(s) != 32 {
		return false
	}

	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

// freeze answers a freeze, and holds it until the connection ends or its bound passes.
func (s *Server) freeze(ctx context.Context, stream io.ReadWriter, r *bufio.Reader, d deadliner,
	freezeBound, gitBound time.Duration,
) error {
	if !s.freezing.TryLock() {
		return s.write(stream, d, unread(WhyBusy))
	}
	defer s.freezing.Unlock()

	thawCheckout, err := s.Checkout.Freeze()
	if err != nil {
		return errors.Join(fmt.Errorf("guestcheckout: freeze the checkout: %w", err),
			s.write(stream, d, unread(WhyFreeze)))
	}

	frozenAt := time.Now()

	var once sync.Once

	// thawed is closed once the freeze is let go, whatever let it go.
	thawed := make(chan struct{})

	// THE CONNECTION IS CLOSED BEFORE EVERY THAW, whatever lets the freeze go (its bound,
	// the service stopping, the asker): a node holding it reads its close as the freeze let
	// go, and signals no VMM after it, so a write that lands after a thaw is never one a
	// removal it allowed could lose.
	closer, closes := stream.(io.Closer)

	thaw := func() {
		once.Do(func() {
			if closes {
				if err := closer.Close(); err != nil && s.Log != nil {
					s.Log.Warn("could not close a freeze's connection before letting it go", "error", err)
				}
			}

			thawCheckout()
			close(thawed)

			if s.Thawed != nil {
				s.Thawed()
			}
		})
	}
	defer thaw()

	// LET GO AT ITS BOUND, WHATEVER THIS GOROUTINE IS DOING: a git that wrote to the
	// frozen checkout waits uninterruptibly until it is thawed (measured 2026-12-01, a
	// write's process ignored SIGTERM until the thaw), so neither its kill nor its wait
	// may be what lets the freeze go.
	timer := time.AfterFunc(freezeBound, thaw)
	defer timer.Stop()

	report, cancel := context.WithTimeout(ctx, gitBound)
	rep := s.Checkout.Report(report)

	cancel()

	// THE HOLD'S DEADLINE IS SET BEFORE "saved" IS SAID: once the asker has it, it may be
	// pausing the VM on it, and the request's own deadline, still standing, would end the
	// wait early. One that cannot be set is no hold, and is answered so.
	if rep.State == Saved && d != nil {
		if err := d.SetReadDeadline(frozenAt.Add(freezeBound)); err != nil {
			return errors.Join(fmt.Errorf("guestcheckout: bound the freeze: %w", err), s.write(stream, d,
				unread(WhyFreeze)))
		}
	}

	if err := s.write(stream, d, rep); err != nil || rep.State != Saved {
		return err
	}

	// HELD UNTIL THE ASKER LETS GO: it writes anything, or closes the connection (or its VMM
	// is gone, which closes it), or the bound passes. ONLY THOSE: a read that ended any
	// other way says nothing of the asker, and the bound's timer alone lets it go then.
	_, err = r.ReadByte()

	switch {
	case err == nil:
		if s.Log != nil {
			s.Log.Info("the asker wrote while holding a freeze; letting it go")
		}
	case errors.Is(err, io.EOF), errors.Is(err, os.ErrDeadlineExceeded), errors.Is(err, io.ErrClosedPipe),
		errors.Is(err, os.ErrClosed), errors.Is(err, net.ErrClosed):
		// THE ASKER CLOSED IT, the bound passed, or the bound's own timer closed it. A reset,
		// or anything else, says nothing of the asker, and waits for the bound.
	default:
		<-thawed
	}

	return nil
}

// hold answers a hold (#1150): it holds every write to the checkout, answers Held, and keeps
// the checkout held until the connection ends in any way or freezeBound passes, whichever
// is first, and never past freezeBound whatever the asker does.
//
// A DROPPED CONNECTION LETS A HOLD GO AT ONCE, unlike a freeze's: a freeze may have a
// destroy bound to it, whose stop can outlive the node's connection, so a freeze ended by
// anything but its asker's close or its bound waits for the bound. Nothing is bound to a
// hold but the view its asker takes while it holds the connection, and an asker that is
// gone takes none.
func (s *Server) hold(stream io.ReadWriter, r *bufio.Reader, d deadliner, freezeBound time.Duration) error {
	if !s.freezing.TryLock() {
		return s.write(stream, d, unread(WhyBusy))
	}
	defer s.freezing.Unlock()

	thawCheckout, err := s.Checkout.Freeze()
	if err != nil {
		return errors.Join(fmt.Errorf("guestcheckout: hold the checkout: %w", err),
			s.write(stream, d, unread(WhyFreeze)))
	}

	frozenAt := time.Now()

	// letting is held across a confirmation's answer and the whole of a thaw, so no Held is
	// written once a thaw has begun: a confirmation answered proves the hold still held.
	var (
		letting sync.Mutex
		let     bool
	)

	// THE CONNECTION IS CLOSED BEFORE EVERY THAW, as a freeze's is: an asker holding it reads
	// its close as the hold let go, and takes no view after it.
	closer, closes := stream.(io.Closer)

	thaw := func() {
		letting.Lock()
		defer letting.Unlock()

		if let {
			return
		}

		let = true

		if closes {
			if err := closer.Close(); err != nil && s.Log != nil {
				s.Log.Warn("could not close a hold's connection before letting it go", "error", err)
			}
		}

		thawCheckout()

		if s.Thawed != nil {
			s.Thawed()
		}
	}
	defer thaw()

	// LET GO AT ITS BOUND, WHATEVER THIS GOROUTINE IS DOING.
	timer := time.AfterFunc(freezeBound, thaw)
	defer timer.Stop()

	if d != nil {
		if err := d.SetReadDeadline(frozenAt.Add(freezeBound)); err != nil {
			return errors.Join(fmt.Errorf("guestcheckout: bound the hold: %w", err), s.write(stream, d,
				unread(WhyFreeze)))
		}
	}

	if err := s.write(stream, d, Report{State: Held}); err != nil {
		return err
	}

	// HELD UNTIL THE CONNECTION ENDS IN ANY WAY: anything the asker writes but a
	// confirmation, its close, a reset, the bound's deadline or its timer. A confirmation is
	// answered Held only while nothing has begun to let the hold go.
	for {
		b, err := r.ReadByte()
		if err != nil {
			return nil
		}

		if b != confirmHold {
			if s.Log != nil {
				s.Log.Info("the asker wrote while holding the checkout; letting it go")
			}

			return nil
		}

		letting.Lock()

		if let {
			letting.Unlock()

			return nil
		}

		err = s.write(stream, d, Report{State: Held})
		letting.Unlock()

		if err != nil {
			return err
		}
	}
}

// settle ends the agent and syncs the home and the checkout, each within its own bound: the
// sync follows whatever became of the end, since what was written before it still counts,
// and the answer is Settled only when both were done.
func (s *Server) settle(ctx context.Context) Report {
	if s.Agent == nil {
		return unsettled(WhyNoAgent)
	}

	endCtx, cancel := context.WithTimeout(ctx, AgentEndBound)
	ended := s.Agent.End(endCtx)

	cancel()

	if synced := s.sync(ctx); synced.State != Synced {
		return synced
	}

	if ended != nil {
		s.logf("the coding agent did not end within its bound before its home was synced", ended)

		return unsettled(WhyAgent)
	}

	return Report{State: Settled}
}

// sync syncs the home and the checkout within SyncBound.
func (s *Server) sync(ctx context.Context) Report {
	if s.Agent == nil {
		return unsettled(WhyNoAgent)
	}

	syncCtx, cancel := context.WithTimeout(ctx, SyncBound)
	defer cancel()

	if err := s.Agent.Sync(syncCtx); err != nil {
		s.logf("the home and the checkout could not be synced", err)

		return unsettled(WhySync)
	}

	return Report{State: Synced}
}

// resumeAgent starts the agent again within AgentStartBound.
func (s *Server) resumeAgent(ctx context.Context) Report {
	if s.Agent == nil {
		return unsettled(WhyNoAgent)
	}

	startCtx, cancel := context.WithTimeout(ctx, AgentStartBound)
	defer cancel()

	// AFTER ANY OWNER'S START UNDER WAY, AND NONE BESIDE IT (#1462): an owner's ticket written
	// once this start has taken the settle's marker would otherwise be the one its reload acts
	// on. Waited for within this start's own bound.
	release, err := s.takeSlot(startCtx)
	if err != nil {
		s.logf("an owner's start of the coding agent held its start past a refused removal's bound", err)

		return unsettled(WhyAgent)
	}
	defer release()

	if err := s.Agent.Start(startCtx); errors.Is(err, ErrNotEnded) {
		// NOTHING ENDED, NOTHING STARTED: its node says neither.
		return unsettled(WhyNoAgent)
	} else if err != nil {
		s.logf("the coding agent could not be started again", err)

		return unsettled(WhyAgent)
	}

	return Report{State: Restarted}
}

// logf tells the service's log what its asker is not told.
func (s *Server) logf(msg string, err error) {
	if s.Log != nil {
		s.Log.Warn(msg, "error", err)
	}
}

// write writes one answer, bounded when the stream can be.
func (s *Server) write(stream io.Writer, d deadliner, rep Report) error {
	line, err := Encode(rep)
	if err != nil {
		// A REPORT THIS PACKAGE WOULD NOT WRITE is answered as git's failure.
		var failed error

		line, failed = Encode(unread(WhyGit))
		if failed != nil {
			return errors.Join(err, failed)
		}
	}

	if d != nil {
		if err := d.SetWriteDeadline(time.Now().Add(requestBound)); err != nil {
			return fmt.Errorf("guestcheckout: bound the answer: %w", err)
		}
	}

	if _, err := stream.Write(line); err != nil {
		return fmt.Errorf("guestcheckout: write the answer: %w", err)
	}

	return nil
}
