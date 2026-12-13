package ws

import (
	"fmt"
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
		return []string{"unknown: " + agentWhyWords(s.Why)}
	}

	var words string

	switch s.State {
	case "not_started":
		words = "not started: its start has not begun, or its guest image records no stack"
	case "starting":
		words = "starting"
		if s.Began != "" {
			words += " since " + s.Began + " (the guest's clock)"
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
			waiting = append(waiting, name+" "+state)
		}
	}

	slices.Sort(waiting)

	if len(waiting) > 0 {
		lines = append(lines, "services not healthy: "+strings.Join(waiting, ", "))
	}

	if len(s.Undeclared) > 0 {
		lines = append(lines, "containers no service declares: "+strings.Join(s.Undeclared, ", "))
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
		how = append(how, "result "+st.Result)
	}

	if st.Exit != "" {
		how = append(how, st.Exit)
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
