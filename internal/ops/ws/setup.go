package ws

import (
	"fmt"
	"strconv"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// describeSetup is what became of a workspace's repository's setup as `billet ws show` says
// it (#1588): the guest's word, said to be its, in words of billet's own for every value of
// the closed sets, and anything outside them quoted, never printed bare.
func describeSetup(s apiwire.SetupState) string {
	if s.Read != apiwire.SetupRead {
		return "unknown: " + agentWhyWords(s.Why)
	}

	var words string

	switch s.State {
	case "not_asked":
		words = "none was asked of its guest"
	case "none_declared":
		words = "its repository declares none (.billet/golden.yaml), so setting it up is yours or its agent's"
	case "running":
		words = "running"
	case "ran":
		words = "ran: its declared stack is healthy, its warm-up finished and its start started"
	case "failed":
		words = "failed, " + setupReasonWords(s.Reason)
		if s.Step != "" {
			words += " at " + strconv.Quote(s.Step)
		}

		words += "; the workspace runs on, and the warm-up's output is in its guest's journal"
	default:
		words = "said " + strconv.Quote(string(s.State))
	}

	if s.Commit != "" {
		words += fmt.Sprintf(" (at commit %s", s.Commit)
		if s.Seconds > 0 {
			words += fmt.Sprintf(", %.0fs", s.Seconds)
		}

		words += ")"
	}

	return words + ", as its guest reports it"
}

func setupReasonWords(reason apiwire.SetupReason) string {
	switch reason {
	case "declaration_refused":
		return "its .billet/golden.yaml is one billet refuses"
	case "checkout_unread":
		return "its checkout's commit or declaration could not be read"
	case "stack_failed":
		return "its compose stack could not be started"
	case "stack_unhealthy":
		return "a declared service never became healthy"
	case "warm_up_failed":
		return "its warm-up exited other than 0"
	case "start_failed":
		return "its start could not be started"
	case "timed_out":
		return "a step ran past its declared timeout"
	case "not_started":
		return "its guest could not start it"
	case "stopped":
		return "its guest stopped it before it ended"
	default:
		return "for a reason it said as " + strconv.Quote(string(reason))
	}
}
