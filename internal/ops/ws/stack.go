package ws

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// describeStack is what became of a workspace's application's stack as `billet ws show` words it
// (#518): its state, the services not healthy, how long its start took, and for a start command
// that did not bring its stack up, how it ended and the last of what it wrote, quoted, the guest's
// word.
func describeStack(s apiwire.StackState) []string {
	if s.Read != apiwire.StackRead {
		// A NODE TOO OLD for the stack's stream may ask its agent's state: said of the stack.
		if s.Why == apiwire.AgentWhyNodeTooOld {
			return []string{"unknown: its node's billet does not ask a stack's state; an operator upgrades the node"}
		}

		return []string{"unknown: " + agentWhyWords(s.Why)}
	}

	var words string

	switch s.State {
	case "not_started":
		words = "not started: its start has not begun, or its guest image records no stack"
	case "starting":
		words = "starting"
		if s.Began != "" {
			words += " since " + stackPlain(s.Began) + " (the guest's clock)"
		}
	case "healthy":
		words = "healthy"
	case "unhealthy":
		words = "unhealthy: a service will not be healthy; the workspace runs on"
	case "failed":
		words = "failed: its start did not bring it up; the workspace runs on"
	case "timed_out":
		words = "timed out before every service was healthy; the workspace runs on"
	default:
		words = "said " + strconv.Quote(s.State)
	}

	if s.Seconds > 0 && s.State != "starting" {
		words += fmt.Sprintf(" (%.0fs)", s.Seconds)
	}

	words += ", as its guest reports it"

	lines := []string{words}

	// THE SERVICES NOT HEALTHY, by name, in order.
	var waiting []string

	for name, state := range s.Services {
		if state != "healthy" {
			waiting = append(waiting, stackPlain(name)+" "+stackPlain(state))
		}
	}

	slices.Sort(waiting)

	if len(waiting) > 0 {
		lines = append(lines, "services not healthy: "+strings.Join(waiting, ", "))
	}

	if len(s.Undeclared) > 0 {
		names := make([]string, 0, len(s.Undeclared))
		for _, name := range s.Undeclared {
			names = append(names, stackPlain(name))
		}

		lines = append(lines, "containers no service declares: "+strings.Join(names, ", "))
	}

	if st := s.Start; st != nil {
		lines = append(lines, stackStartWords(*st))

		for _, line := range st.Output {
			lines = append(lines, "  | "+strconv.Quote(line))
		}
	}

	return lines
}

// stackStartWords is how a stack's start command ended, as its guest said it.
func stackStartWords(st apiwire.StackStart) string {
	var how []string

	switch {
	case st.Running:
		how = append(how, "still running, left running")
	case st.Stopped:
		how = append(how, "stopped at its bound")
	case st.StopUnproved:
		how = append(how, "asked to stop at its bound, and not proved stopped")
	}

	if st.Result != "" {
		how = append(how, "result "+stackPlain(st.Result))
	}

	if st.Exit != "" {
		how = append(how, stackPlain(st.Exit))
	}

	words := "its start command"
	if len(how) > 0 {
		words += ": " + strings.Join(how, ", ")
	}

	if len(st.Output) > 0 {
		words += "; its last lines, as its guest's journal holds them:"
	}

	return words
}

// stackWord is a word the guest's grammar for a stack's record allows: a service's or a
// container's name, a state, a result, an exit, a time.
var stackWord = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:+ -]{0,127}$`)

// stackPlain is a word of a stack's record as printed: as it is within stackWord, quoted otherwise, so
// whatever a server answered prints nothing bare.
func stackPlain(word string) string {
	if stackWord.MatchString(word) {
		return word
	}

	return strconv.Quote(word)
}
