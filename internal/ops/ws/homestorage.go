package ws

import "github.com/billet-dev/billet/internal/api/apiwire"

// describeHomeStorage is what an owner is told of their home's storage (#1158), and nothing for a
// home that answers or one whose guest could not say: the agent's line says why a guest could not
// be asked.
func describeHomeStorage(s *apiwire.HomeStorageState) string {
	if s == nil || s.Read != apiwire.HomeStorageRead {
		return ""
	}

	switch s.State {
	case apiwire.HomeStorageNotAnswering:
		return "Your home storage isn't answering. Work that needs it is paused and will go on when it's back. " +
			"(as its guest reports it, since " + s.At + ")"
	case apiwire.HomeStorageReconnected:
		return "Your home storage reconnected at " + s.At + ". The last few seconds of work may be missing. If the " +
			"agent reports file errors, restart it. If it asks you to sign in, do that. (as its guest reports it; " +
			"`billet ws agent start <workspace> --restart` restarts the agent)"
	default:
		return ""
	}
}
