package guestbrowser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"
)

// StartStep is one step of a launch's start: how long it took, and what the whole guest read
// meanwhile, which tells a step slow at loading from one slow at computing. A counter is nil where
// the guest's kernel could not be read, never zero.
//
// WHAT THE GUEST'S KERNEL SEES: memory a restored snapshot's host loads underneath it is in neither
// counter, and shows as time alone.
type StartStep struct {
	Millis int64 `json:"ms"`
	// MajorFaults are the page faults that waited for a disk.
	MajorFaults *int64 `json:"major_faults,omitempty"`
	// ReadKiB is what was read from the guest's block devices.
	ReadKiB *int64 `json:"read_kib,omitempty"`
}

// StartSteps are a launch's start, step by step in their order, for a log alone: the guest's word,
// which nothing decides from.
type StartSteps struct {
	// Admit is the checks before anything is made: the programs' paths, the fonts, the policy.
	Admit StartStep `json:"admit"`
	// Prepare is the launch's directories, and its profile restored.
	Prepare StartStep `json:"prepare"`
	// Display is the virtual display, started and answering; no time of note in a headless launch.
	Display StartStep `json:"display"`
	// Answer is Chrome from its start to its first answer over its pipe.
	Answer StartStep `json:"answer"`
	// Port is from there to its DevTools port found and proved.
	Port StartStep `json:"port"`
	// Page is from there to the verification page loaded and the identity verified.
	Page StartStep `json:"page"`
}

// Each names s's steps, in their order.
func (s *StartSteps) Each(do func(name string, step StartStep)) {
	do("admit", s.Admit)
	do("prepare", s.Prepare)
	do("display", s.Display)
	do("answer", s.Answer)
	do("port", s.Port)
	do("page", s.Page)
}

// The bounds a step's numbers are held to on the node's side.
const (
	maxStepMillis  = int64(time.Hour / time.Millisecond)
	maxStepCounter = int64(1) << 40
)

// valid says every number of s is one a start could have.
func (s *StartSteps) valid() bool {
	ok := true
	counter := func(n *int64) bool { return n == nil || (*n >= 0 && *n <= maxStepCounter) }

	s.Each(func(_ string, step StartStep) {
		ok = ok && step.Millis >= 0 && step.Millis <= maxStepMillis && counter(step.MajorFaults) && counter(step.ReadKiB)
	})

	return ok
}

// vmstatPath is the kernel's counters over the whole guest, which any account may read: a
// process's own are its account's alone, and Chrome's is not the engine's.
const vmstatPath = "/proc/vmstat"

// readVMStat reads path's major faults and the KiB read from block devices, false where either
// cannot be told.
func readVMStat(path string) (int64, int64, bool) {
	// A PLAIN OPEN: the kernel's own file, which regularfile refuses as no ordinary filesystem's.
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}

	var (
		faults, readKiB    int64
		sawFaults, sawRead bool
	)

	lines := bufio.NewScanner(bytes.NewReader(data))
	for lines.Scan() {
		name, value, _ := bytes.Cut(lines.Bytes(), []byte{' '})

		var into *int64

		switch string(name) {
		case "pgmajfault":
			into, sawFaults = &faults, true
		case "pgpgin":
			into, sawRead = &readKiB, true
		default:
			continue
		}

		if *into, err = strconv.ParseInt(string(value), 10, 64); err != nil || *into < 0 {
			return 0, 0, false
		}
	}

	return faults, readKiB, lines.Err() == nil && sawFaults && sawRead
}

// stepClock measures a start's steps, each from the end of the one before it.
type stepClock struct {
	vmstat  string
	at      time.Time
	faults  int64
	readKiB int64
	known   bool
}

func newStepClock(vmstat string) *stepClock {
	c := &stepClock{vmstat: vmstat, at: time.Now()}
	c.faults, c.readKiB, c.known = readVMStat(vmstat)

	return c
}

// mark ends step here, and begins the next.
func (c *stepClock) mark(step *StartStep) {
	now := time.Now()
	faults, readKiB, known := readVMStat(c.vmstat)

	*step = StartStep{Millis: now.Sub(c.at).Milliseconds()}

	if c.known && known && faults >= c.faults && readKiB >= c.readKiB {
		f, r := faults-c.faults, readKiB-c.readKiB
		step.MajorFaults, step.ReadKiB = &f, &r
	}

	c.at, c.faults, c.readKiB, c.known = now, faults, readKiB, known
}

// answerSteps answers how the running launch the request names started, step by step; the request
// carries nothing else.
func answerSteps(req controlRequest, b Browsers) controlReply {
	if len(req.Identity) != 0 || req.Profile != 0 || req.Save || req.Learn || req.probing() || req.Hosts != nil ||
		req.RecordHosts || !launchShape.MatchString(req.Launch) {
		return refused(ErrRequestInvalid)
	}

	steps, err := b.Steps(req.Launch)
	if err != nil {
		return refused(err)
	}

	said, err := json.Marshal(steps)
	if err != nil {
		return refused(ErrInternal)
	}

	return controlReply{OK: true, Steps: said}
}

// StepsOf asks the engine on conn how launch, its running one, started, step by step. An engine
// older than the request refuses it, which is ErrEngineTooOld; anything the node cannot read, a
// number no start could have among it, is ErrUnknown, and nothing of what the guest wrote is
// quoted.
func StepsOf(ctx context.Context, conn net.Conn, launch string) (StartSteps, error) {
	unbind, err := bound(ctx, conn, requestBound)
	if err != nil {
		return StartSteps{}, err
	}
	defer unbind()

	if err := sendRequest(conn, controlRequest{Op: opSteps, Launch: launch}); err != nil {
		return StartSteps{}, err
	}

	br := bufio.NewReader(conn)

	r, err := readReply(br, expect{refusals: stepsRefusals, members: []string{"ok", "steps"}})

	switch {
	case errors.Is(err, ErrRequestInvalid):
		return StartSteps{}, fmt.Errorf("%w: %w", ErrEngineTooOld, err)
	case err != nil:
		return StartSteps{}, err
	}

	steps, ok := decodeSteps(r.Steps)
	if !ok || !endsHere(br, false) {
		return StartSteps{}, ErrUnknown
	}

	return steps, nil
}

// decodeSteps reads said strictly: every step by its name with its time, and no other, each number
// one a start could have. A STEP LEFT OUT IS COULD-NOT-TELL, never one that took no time.
func decodeSteps(said json.RawMessage) (StartSteps, bool) {
	var (
		steps StartSteps
		named map[string]struct {
			Millis      *int64 `json:"ms"`
			MajorFaults *int64 `json:"major_faults"`
			ReadKiB     *int64 `json:"read_kib"`
		}
		names []string
	)

	if decodeStrict(said, &named) != nil || decodeStrict(said, &steps) != nil {
		return StartSteps{}, false
	}

	steps.Each(func(name string, _ StartStep) { names = append(names, name) })

	for _, name := range names {
		if named[name].Millis == nil {
			return StartSteps{}, false
		}
	}

	return steps, len(named) == len(names) && steps.valid()
}
