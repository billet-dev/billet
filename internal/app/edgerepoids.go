package app

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

// The host choices read a repository's GitHub id through the deployment's workspaces App (#519), from
// the installation's own request budget, which creates and repository tokens' renewals spend too. A
// repository's id is kept for repositoryIDKept, shared by everyone who asks, and the reads that reach
// GitHub are bounded deployment-wide by repositoryIDReads an hour, well inside an installation's.
const (
	repositoryIDKept  = 5 * time.Minute
	repositoryIDReads = 300
)

// refuseRepositoryIDsSpent is the host choices refused once the hour's reads of GitHub are spent.
var refuseRepositoryIDsSpent = &api.Refusal{Status: http.StatusTooManyRequests, Code: api.CodeTooManyRequests,
	Message: "the host choices have asked GitHub as often as they may this hour; try again later"}

// repositoryIDs keeps repositories' GitHub ids for the host choices, and counts the reads that reach
// GitHub. The zero value is ready.
type repositoryIDs struct {
	mu    sync.Mutex
	ids   map[string]keptRepositoryID
	reads []time.Time
}

type keptRepositoryID struct {
	id int64
	at time.Time
}

// of is repository's GitHub id: one read within repositoryIDKept, or one resolve reads now, within
// the hour's budget. Only an id read is kept; a refusal or could-not-tell is asked again.
func (r *repositoryIDs) of(ctx context.Context, repository string, now time.Time,
	resolve func(context.Context, string) (int64, error),
) (int64, error) {
	key := strings.ToLower(repository)

	r.mu.Lock()
	if k, ok := r.ids[key]; ok && now.Sub(k.at) >= 0 && now.Sub(k.at) < repositoryIDKept {
		r.mu.Unlock()

		return k.id, nil
	}

	kept := r.reads[:0]
	for _, at := range r.reads {
		if now.Sub(at) < time.Hour {
			kept = append(kept, at)
		}
	}
	r.reads = kept
	if len(r.reads) >= repositoryIDReads {
		r.mu.Unlock()

		return 0, refuseRepositoryIDsSpent
	}
	r.reads = append(r.reads, now)
	r.mu.Unlock()

	id, err := resolve(ctx, repository)
	if err != nil {
		return 0, err
	}

	r.mu.Lock()
	if r.ids == nil {
		r.ids = map[string]keptRepositoryID{}
	}
	r.ids[key] = keptRepositoryID{id: id, at: now}
	r.mu.Unlock()

	return id, nil
}
