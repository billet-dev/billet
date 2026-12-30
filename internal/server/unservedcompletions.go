package server

import "context"

// sayUnservedCompletions names each finished job whose completion is still owed under a tier this
// control plane does not serve, as a renamed one's is. Nothing is destroyed for it: only its tier's
// listener acts on it, and none runs.
func (s *Server) sayUnservedCompletions(ctx context.Context) {
	if s.completionStore == nil {
		return
	}

	owed, err := s.completionStore.OwedCompletions(ctx)
	if err != nil {
		s.log.Warn("could not read whether a finished job is still owed its end under a tier that is no longer "+
			"configured", "error", err)

		return
	}

	served := make(map[string]bool, len(s.tiers))
	for i := range s.tiers {
		served[s.tiers[i].Label] = true
	}
	for i := range owed {
		if served[owed[i].Tier] {
			continue
		}

		s.log.Warn("a finished job's completion is owed under a tier that is no longer configured, so nothing is "+
			"destroyed for it, and its lease stays charged until its host says its machine is gone or an "+
			"operator releases it", "tier", owed[i].Tier, "request", owed[i].RequestID, "job", owed[i].JobID,
			"lease", owed[i].LeaseID, "node", owed[i].LeaseNode, "to_release", releaseAdvice)
	}
}
