package guestgolden

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/goldenspec"
)

// SpecPath is where an application's build records the declaration its golden was built
// from, canonical (#518): a workspace restored from the golden starts its stack from this,
// never from its own checkout's declaration, which the owner's ref may have changed.
const SpecPath = "/var/lib/billet/golden-application.json"

// StatusPath is where a workspace's start writes what became of its stack: the guest's own
// word, which shows and decides nothing.
const StatusPath = "/run/billet/stack.json"

// The states a workspace's stack is said to be in, and a service in it.
const (
	StackHealthy   = "healthy"
	StackUnhealthy = "unhealthy"
	StackFailed    = "failed"
	StackTimedOut  = "timed_out"
	StackStarting  = "starting"
)

// StackStatus is what became of a workspace's stack: its state, each declared service's,
// and every container of the project no service declares.
type StackStatus struct {
	State      string            `json:"state"`
	Services   map[string]string `json:"services,omitempty"`
	Undeclared []string          `json:"undeclared,omitempty"`
	// Seconds is how long the start took, from its beginning to what it says, and Began when it
	// began (RFC 3339, the guest's clock), so a starting record a start that died left is told from
	// one under way.
	Seconds float64 `json:"seconds"`
	Began   string  `json:"began,omitempty"`
	// Start is what became of start.argv's unit, for a stack that did not come up healthy: the
	// guest's word.
	Start *StartOutcome `json:"start,omitempty"`
}

// StartOutcome is what became of start.argv's unit (#518): systemd's result for it and how its
// main process ended, empty where it could not be told, whether the start stopped it at its
// bound, and the last lines it wrote, as its journal holds them, bounded.
type StartOutcome struct {
	Result  string `json:"result,omitempty"`
	Exit    string `json:"exit,omitempty"`
	Stopped bool   `json:"stopped,omitempty"`
	// StopUnproved is a stop the start asked of a unit that could not then be proved stopped.
	StopUnproved bool `json:"stop_unproved,omitempty"`
	// Running is a unit the start left running at its bound: one that made a checkout service,
	// which may be the workspace's application.
	Running bool     `json:"running,omitempty"`
	Output  []string `json:"output,omitempty"`
}

// The bounds of a start's output in its record: the lines, each line's bytes, and all of them.
const (
	maxStartLines    = 20
	maxStartLineSize = 512
	maxStartOutput   = 4096
)

// StartUnit is start.argv's unit as a workspace's start runs it (#518).
type StartUnit interface {
	// Ended says whether the unit has ended and how, or answers an error where it could not
	// tell, which is never that it ended.
	Ended(ctx context.Context) (UnitEnd, bool, error)
	// Output is the last lines the unit wrote, as its journal holds them: the guest's word.
	Output(ctx context.Context) []string
	// Stop ends the unit, every process of it, and answers how it ended, or an error unless it is
	// proved stopped.
	Stop(ctx context.Context) (UnitEnd, error)
	// Release lets go of an ended unit's record, which systemd keeps for a failed one.
	Release(ctx context.Context)
}

// UnitEnd is how a unit ended: systemd's result and its main process's exit, each empty where
// systemd no longer says.
type UnitEnd struct {
	Result, Exit string
}

// stopBound bounds what is asked of a unit once the start's own bound has run out.
const stopBound = 30 * time.Second

// StartDocker is what a workspace's start asks of its guest's dockerd.
type StartDocker interface {
	// UpServices starts the named services, and none they depend on.
	UpServices(ctx context.Context, services []string) error
	// Containers is every container dockerd holds: an error is could-not-tell, never none.
	Containers(ctx context.Context) ([]Container, error)
}

// StartSteps is what starting a workspace's stack does in its guest, each a function so a
// test runs it without one.
type StartSteps struct {
	// Docker is the guest's dockerd, as compose names the declared project in checkout.
	Docker func(compose goldenspec.Compose, checkout string) StartDocker
	// Run starts the declaration's start.argv in checkout as the workspace's account, and
	// does not wait for it: what it starts runs on in the workspace. With watch its unit is
	// kept once it ends, for the start to read and release; without, systemd lets it go.
	Run func(ctx context.Context, argv []string, checkout string, watch bool) (StartUnit, error)
	// Probe asks one http or tcp check of the guest's loopback once.
	Probe func(ctx context.Context, h goldenspec.Health) bool
	// Write writes the status where the guest's word is kept.
	Write func(StackStatus) error
	// Now and Poll are the clock and how often the stack is looked at; zero is time.Now and
	// a second.
	Now  func() time.Time
	Poll time.Duration
}

// Start starts a workspace's checkout services from the golden's declaration (#518): its
// start.argv as the workspace's account, or compose's up of the checkout services and none
// they depend on, then waits, within start.timeout, for every declared service to be
// healthy as the declaration judges it, and writes what became of it. It never retries,
// and what it says is the guest's word: a stack that failed or never came up leaves the
// workspace as it is, its shell and its agent included, and names the services that did
// not.
func Start(ctx context.Context, spec goldenspec.Spec, checkout string, s StartSteps) StackStatus {
	began := s.clock()
	stamp := began.UTC().Format(time.RFC3339)

	// STARTING IS SAID FIRST, so a reader tells a start under way from one that never began.
	if s.Write != nil {
		_ = s.Write(StackStatus{State: StackStarting, Began: stamp}) //nolint:errcheck // what could not be written says nothing; the end is written again
	}

	status := s.start(ctx, spec, checkout)
	status.Seconds = s.clock().Sub(began).Seconds()
	status.Began = stamp

	if s.Write != nil {
		_ = s.Write(status) //nolint:errcheck // nothing reads what could not be written, and nothing waits on it
	}

	return status
}

func (s StartSteps) start(ctx context.Context, spec goldenspec.Spec, checkout string) StackStatus {
	// A DECLARATION OF COMMANDS ALONE (#1588) has no stack to wait for: its start.argv is
	// started, and that it started is all there is to say.
	if spec.Stackless() {
		return s.startCommands(ctx, spec, checkout)
	}

	if s.Docker == nil || s.Run == nil || s.Probe == nil {
		return StackStatus{State: StackFailed}
	}

	d := s.Docker(spec.Compose, checkout)
	if d == nil {
		return StackStatus{State: StackFailed}
	}

	ctx, cancel := context.WithTimeout(ctx, spec.Start.Timeout)
	defer cancel()

	var (
		err  error
		unit StartUnit
	)

	if len(spec.Start.Argv) > 0 {
		unit, err = s.Run(ctx, spec.Start.Argv, checkout, true)
	} else if services := spec.CheckoutServices(); len(services) > 0 {
		err = d.UpServices(ctx, services)
	}

	// THE LAST LOOK THAT SAW, which a deadline's status names: what the stack was when the
	// start's own bound ran out, never a look made past it.
	last := StackStatus{}

	if err != nil {
		if ctx.Err() != nil {
			last.State = StackTimedOut

			return last
		}

		var seen StackStatus

		if containers, err := d.Containers(ctx); err == nil {
			seen = s.statusOf(ctx, spec, containers)
		}

		// A LOOK THAT RAN PAST THE START'S BOUND says the bound, and names nothing it saw.
		if ctx.Err() != nil {
			return StackStatus{State: StackTimedOut}
		}

		seen.State = StackFailed

		return seen
	}

	// THE UNIT THAT RAN START.ARGV (#518), once it is seen to have ended, and how.
	watch := unitWatch{unit: unit}

	for {
		// THE UNIT FIRST, THEN THE STACK: a look made after the unit was seen ended says whether
		// it left the stack up.
		watch.look(ctx)

		if containers, err := d.Containers(ctx); err == nil {
			// ONE OBSERVATION decides both the stack's state and each service's: every check is
			// asked once, so the two never disagree.
			status := s.statusOf(ctx, spec, containers)

			// A LOOK THAT RAN PAST THE START'S BOUND decides nothing: the bound is what is
			// said, with the last look made within it.
			if ctx.Err() != nil {
				last.State = StackTimedOut

				return watch.timedOut(ctx, last)
			}

			last = status
			watch.made = anyCheckoutServiceMade(spec, containers)

			switch {
			case status.State != "":
				return watch.settled(ctx, status)
			case everyHealthy(status):
				status.State = StackHealthy

				watch.release(ctx)

				return status
			case watch.ended && checkoutServiceUnmade(spec, containers):
				// A START THAT ENDED, WHATEVER ITS RESULT, WITH A CHECKOUT SERVICE IT NEVER MADE
				// will never bring it up: said at once, never waited out to the bound.
				status.State = StackFailed

				return watch.settled(ctx, status)
			}
		}

		pause := time.NewTimer(s.poll())

		select {
		case <-ctx.Done():
			pause.Stop()

			last.State = StackTimedOut

			return watch.timedOut(ctx, last)
		case <-pause.C:
		}
	}
}

// checkoutServiceUnmade says some checkout service the health judge waits for has no container of
// the project at all, as the judge counts a service's containers (judgeHealth): a service declared
// with no check is never waited for, so never unmade, and one whatever container it has is the
// judge's to say.
func checkoutServiceUnmade(spec goldenspec.Spec, containers []Container) bool {
	for _, name := range spec.CheckoutServices() {
		if spec.Services[name].Health.Kind == goldenspec.HealthNone {
			continue
		}

		if !slices.ContainsFunc(containers, func(c Container) bool {
			return c.Project == spec.Compose.Project && c.Service == name
		}) {
			return true
		}
	}

	return false
}

// unitWatch is start.argv's unit as the start watches it: none for a start of compose's.
type unitWatch struct {
	unit  StartUnit
	ended bool
	end   UnitEnd
	// made says the last look within the bound saw a container of some declared checkout
	// service: a start that made one is never stopped at the bound.
	made bool
}

// anyCheckoutServiceMade says some declared checkout service has a container of the project.
func anyCheckoutServiceMade(spec goldenspec.Spec, containers []Container) bool {
	for _, name := range spec.CheckoutServices() {
		if slices.ContainsFunc(containers, func(c Container) bool {
			return c.Project == spec.Compose.Project && c.Service == name
		}) {
			return true
		}
	}

	return false
}

// look asks the unit, until it is seen to have ended, whether it has. Could-not-tell is asked
// again at the next look, never taken for an end.
func (w *unitWatch) look(ctx context.Context) {
	if w.unit == nil || w.ended {
		return
	}

	if end, ended, err := w.unit.Ended(ctx); err == nil && ended {
		w.ended, w.end = true, end
	}
}

// settled is status with what became of the unit, once it ended; a unit still running is left
// running, what it started being the workspace's.
func (w *unitWatch) settled(ctx context.Context, status StackStatus) StackStatus {
	if w.unit == nil || !w.ended {
		return status
	}

	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
	defer cancel()

	status.Start = &StartOutcome{Result: w.end.Result, Exit: w.end.Exit, Output: BoundOutput(w.unit.Output(after))}
	w.unit.Release(after)

	return status
}

// timedOut is a stack its bound ran out on. A unit still running that made no declared checkout
// service is stuck before doing anything (a prompt, a lock) and is stopped; one that made some may
// be the workspace's application (`npm run dev`, an attached `docker compose up`, which stops its
// own containers on its stop) and is left running, said running with what it wrote so far.
func (w *unitWatch) timedOut(ctx context.Context, status StackStatus) StackStatus {
	if w.unit == nil {
		return status
	}

	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
	defer cancel()

	// A UNIT THAT ENDED BY ITSELF SINCE THE LAST LOOK is said as it ended, never as stopped.
	w.look(after)

	if !w.ended && w.made {
		status.Start = &StartOutcome{Running: true, Output: BoundOutput(w.unit.Output(after))}

		return status
	}

	stopped, unproved := false, false

	if !w.ended {
		if end, err := w.unit.Stop(after); err == nil {
			w.ended, w.end, stopped = true, end, true
		} else {
			unproved = true
		}
	}

	status = w.settledOrRunning(after, status)
	status.Start.Stopped, status.Start.StopUnproved = stopped, unproved

	return status
}

// settledOrRunning is settled for a unit that ended, and for one still running, what it wrote.
func (w *unitWatch) settledOrRunning(ctx context.Context, status StackStatus) StackStatus {
	if w.ended {
		return w.settled(ctx, status)
	}

	status.Start = &StartOutcome{Output: BoundOutput(w.unit.Output(ctx))}

	return status
}

// release lets go of an ended unit's record, once nothing of it is said.
func (w *unitWatch) release(ctx context.Context) {
	if w.unit == nil || !w.ended {
		return
	}

	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
	defer cancel()

	w.unit.Release(after)
}

// BoundOutput is lines as a start's record keeps them: the last maxStartLines, each valid UTF-8
// with no control character but a tab, each at most maxStartLineSize bytes, and the last of them
// within maxStartOutput bytes together.
func BoundOutput(lines []string) []string {
	if len(lines) > maxStartLines {
		lines = lines[len(lines)-maxStartLines:]
	}

	out := make([]string, 0, len(lines))
	total := 0

	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.Map(func(r rune) rune {
			// A TAB, AND NOTHING ELSE THAT IS NO PRINTED CHARACTER: a control, a format or bidi mark
			// that would reorder what is shown after it, a line or paragraph separator.
			if r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r >= 0xa0) && !unicode.Is(unicode.Cf, r) &&
				r != '\u2028' && r != '\u2029') {
				return r
			}

			return '\uFFFD'
		}, strings.ToValidUTF8(lines[i], "\uFFFD"))

		if len(line) > maxStartLineSize {
			line = strings.ToValidUTF8(line[:maxStartLineSize], "")
		}

		if total+len(line) > maxStartOutput {
			break
		}

		total += len(line)
		out = append(out, line)
	}

	slices.Reverse(out)

	return out
}

// startCommands starts a stackless declaration's start.argv, within start.timeout: healthy
// once it started, or none to start; failed or timed out when it could not be.
func (s StartSteps) startCommands(ctx context.Context, spec goldenspec.Spec, checkout string) StackStatus {
	if len(spec.Start.Argv) == 0 {
		return StackStatus{State: StackHealthy}
	}

	if s.Run == nil {
		return StackStatus{State: StackFailed}
	}

	ctx, cancel := context.WithTimeout(ctx, spec.Start.Timeout)
	defer cancel()

	if _, err := s.Run(ctx, spec.Start.Argv, checkout, false); err != nil {
		if ctx.Err() != nil {
			return StackStatus{State: StackTimedOut}
		}

		return StackStatus{State: StackFailed}
	}

	return StackStatus{State: StackHealthy}
}

// everyHealthy reports whether every declared service is healthy in status.
func everyHealthy(status StackStatus) bool {
	for _, state := range status.Services {
		if state != StackHealthy {
			return false
		}
	}

	return true
}

func (s StartSteps) poll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}

	return stackPoll
}

// statusOf is each declared service's state, as the declaration judges it from containers
// and one ask of each check, and every container of the project no service declares; its
// State is unhealthy when a service is one that will never be healthy, else empty.
func (s StartSteps) statusOf(ctx context.Context, spec goldenspec.Spec, containers []Container) StackStatus {
	status := StackStatus{Services: map[string]string{}}
	probe := StackSteps{Probe: s.Probe}

	for _, name := range spec.ServiceNames() {
		healthy, why := judgeHealth(ctx, spec, []string{name}, time.Time{}, containers, probe)

		switch {
		case why != "":
			status.Services[name] = StackUnhealthy
			status.State = StackUnhealthy
		case healthy:
			status.Services[name] = StackHealthy
		default:
			status.Services[name] = StackStarting
		}
	}

	for i := range containers {
		c := &containers[i]
		if _, declared := spec.Services[c.Service]; c.Project == spec.Compose.Project && !declared {
			status.Undeclared = append(status.Undeclared, c.Service)
		}
	}

	slices.Sort(status.Undeclared)
	status.Undeclared = slices.Compact(status.Undeclared)

	return status
}

func (s StartSteps) clock() time.Time {
	if s.Now == nil {
		return time.Now()
	}

	return s.Now()
}

// WriteSpec records the declaration a golden was built from at path, canonical and root's
// alone, whole or not at all.
func WriteSpec(path string, spec goldenspec.Spec) error {
	raw, err := spec.Encode()
	if err != nil {
		return err
	}

	return install(path, 0o700, 0o600, raw)
}

// ReadSpec reads the declaration a golden was built from: a regular file at path, no link
// followed, root's and written by root alone, holding one canonical declaration.
func ReadSpec(path string) (goldenspec.Spec, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || st.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return goldenspec.Spec{}, errors.New("guestgolden: the golden's declaration is not a file root alone may write")
	}

	raw, err := io.ReadAll(io.LimitReader(f, goldenspec.MaxEncoded+1))
	if err != nil {
		return goldenspec.Spec{}, fmt.Errorf("guestgolden: read the golden's declaration: %w", err)
	}

	if len(raw) > goldenspec.MaxEncoded {
		return goldenspec.Spec{}, errors.New("guestgolden: the golden's declaration is past its bound")
	}

	return goldenspec.Decode(raw)
}

// WriteStatus writes a workspace's stack's status at path, whole, readable by the
// workspace's account: the guest's word, for it and its tools.
func WriteStatus(path string, status StackStatus) error {
	// NOTHING HTML-ESCAPED: a line of output holding <, > or & would otherwise grow six-fold past the
	// bound it was kept to.
	var raw bytes.Buffer

	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)

	if err := enc.Encode(status); err != nil {
		return err
	}

	return install(path, 0o755, 0o644, raw.Bytes())
}

// install writes raw at path with mode, its directory made with dirMode, whole or not at all.
func install(path string, dirMode, mode os.FileMode, raw []byte) error {
	dir := filepath.Dir(path)
	if err := (durablefile.Installer{}).MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("guestgolden: make %s: %w", dir, err)
	}

	_, err := durablefile.Installer{}.Install(dir, filepath.Base(path), mode, func(w io.Writer) error {
		_, err := w.Write(raw)

		return err
	})
	if err != nil {
		return fmt.Errorf("guestgolden: write %s: %w", path, err)
	}

	return nil
}
