//go:build linux

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/agentauth"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/realsandbox"
	"github.com/billet-dev/billet/internal/store/ceph"
)

// settleWithin is how long a real workspace test's cleanup keeps asking for each of a
// checkout's removal, a home key's revoke and a home's removal, on time of its own rather than
// what the cleanup's earlier steps left; settleRetryAfter is the pause between two asks.
const (
	settleWithin     = 3 * time.Minute
	settleRetryAfter = 5 * time.Second
)

// settleContext is settleWithin of a cleanup step's own, from the test's values but not its
// end, which comes before any cleanup runs.
func settleContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()

	return context.WithTimeout(context.WithoutCancel(t.Context()), settleWithin)
}

// settleComputes is a real workspace test's cleanup of what it launched (#1663): each
// compute destroyed; the checkout volumes[i] beside computes[i] removed from the cache pool
// by its exact name once that compute's VMM is proved gone, whatever its home key's revoke
// answers, since the pool is the deployment's own and the key is the homes cluster's; and
// then each home key a compute was given revoked, a revoke that fails asked again within
// its own bound. Whatever it leaves it fails the test with, by name. It returns
// the computes whose keys are proved revoked, from which a caller decides whether a home
// may go. p must be built for the deployment that launched the computes: Find answers a
// jail of another deployment's as not found.
func (env realWorkspaceHost) settleComputes(t *testing.T, ctx context.Context, p provider.Provider,
	homes *ceph.Homes, computes, volumes []string, owners map[string]agentauth.Owner,
) map[string]bool {
	t.Helper()

	if len(volumes) != len(computes) {
		t.Errorf("cleanup: %d checkouts %v beside %d computes %v; none is removed, since which compute "+
			"uses which cannot be told", len(volumes), volumes, len(computes), computes)

		volumes = nil
	}

	gone := map[string]bool{}

	for _, c := range computes {
		if p != nil {
			if _, err := p.Destroy(ctx, provider.InstanceName(c)); err != nil {
				t.Logf("cleanup: destroy %s: %v", c, err)
			}

			_, found, err := p.Find(ctx, provider.InstanceName(c))
			gone[c] = err == nil && !found
		}

		env.purgeTrashed(t, ctx, provider.InstanceName(c))
	}

	// A CHECKOUT ONCE EVERY COMPUTE BESIDE ITS NAME IS PROVED GONE, before any revoke: what is
	// left in the deployment's pool is what must not be.
	usedBy := map[string][]string{}
	for i, v := range volumes {
		usedBy[v] = append(usedBy[v], computes[i])
	}

	for _, v := range volumes {
		users, seen := usedBy[v]
		if !seen {
			continue
		}

		delete(usedBy, v)

		if live := slices.DeleteFunc(slices.Clone(users), func(c string) bool { return gone[c] }); len(live) > 0 {
			t.Errorf("cleanup: the checkout %s/%s is left: its computes %v are not proved gone",
				env.ceph.CachePool, v, live)

			continue
		}

		env.removeVolume(t, v)
	}

	revoked := map[string]bool{}

	for _, c := range computes {
		o, given := owners[c]
		if !given || homes == nil {
			continue
		}

		if !gone[c] {
			t.Errorf("cleanup: %s's key to the home %s is left: its compute is not proved gone", c, homes.Name(o))

			continue
		}

		revoked[c] = revokeWithin(t, homes, o, c)
	}

	return revoked
}

// revokeWithin revokes compute's key to owner's home, asking again after any failure until
// it is proved revoked or settleWithin passes, and fails the test naming the key if it
// never is.
func revokeWithin(t *testing.T, homes *ceph.Homes, owner agentauth.Owner, compute string) bool {
	t.Helper()

	ctx, cancel := settleContext(t)
	defer cancel()

	for attempt := 1; ; attempt++ {
		err := homes.Revoke(ctx, owner, compute)
		if err == nil {
			if attempt > 1 {
				t.Logf("cleanup: %s's key revoked at attempt %d", compute, attempt)
			}

			return true
		}

		t.Logf("cleanup: revoke %s's key, attempt %d: %v", compute, attempt, err)

		if !pause(ctx, settleRetryAfter) {
			t.Errorf("cleanup: %s's key to the home %s is left (client.%s): %v", compute,
				homes.Name(owner), homes.Entity(homes.Name(owner), compute), err)

			return false
		}
	}
}

// removeVolume removes the checkout volume from the cache pool and its trash by its exact
// name, and asks again until the pool and its trash are read without it or
// settleWithin passes; it fails the test naming the volume if it is still there or
// could not be read. Its time is its own, never what the cleanup's earlier steps left: it
// is reached only once the volume's VMM is proved gone, and a checkout left in the
// deployment's pool is what the cleanup exists to prevent.
func (env realWorkspaceHost) removeVolume(t *testing.T, volume string) {
	t.Helper()

	ctx, cancel := settleContext(t)
	defer cancel()

	for {
		// LOGGED ONLY, since what is left is what the listing below says.
		if err := errors.Join(env.tidied(ctx, "rm", env.ceph.CachePool+"/"+volume), env.trashPurged(ctx, volume)); err != nil {
			t.Logf("cleanup: the checkout %s was not removed yet: %v", volume, err)
		}

		held, err := env.cacheHolds(ctx, volume)
		if err == nil && !held {
			return
		}

		if !pause(ctx, settleRetryAfter) {
			if err != nil {
				t.Errorf("cleanup: could not tell whether the checkout %s/%s is left: %v", env.ceph.CachePool,
					volume, err)
			} else {
				t.Errorf("cleanup: the checkout %s/%s is left: the cache pool or its trash still lists it",
					env.ceph.CachePool, volume)
			}

			return
		}
	}
}

// cacheHolds reports whether the cache pool or its trash lists name, read as the test's
// client; an error is could-not-tell. The trash is read whole (--all): an rm that failed
// midway leaves its image there as REMOVING, which a plain listing does not show.
func (env realWorkspaceHost) cacheHolds(ctx context.Context, name string) (bool, error) {
	var images []string
	if err := env.rbdRead(ctx, &images, "ls", env.ceph.CachePool); err != nil {
		return false, err
	}

	var trashed []struct{ ID, Name string }
	if err := env.rbdRead(ctx, &trashed, "trash", "ls", "--all", env.ceph.CachePool); err != nil {
		return false, err
	}

	return slices.Contains(images, name) || slices.ContainsFunc(trashed, func(e struct{ ID, Name string }) bool {
		return e.Name == name
	}), nil
}

// rbdRead runs rbd's args as the test's client on ctx and decodes its JSON into into.
func (env realWorkspaceHost) rbdRead(ctx context.Context, into any, args ...string) error {
	full := append(append(realsandbox.CephArgs(env.ceph), "--format", "json"), args...)

	out, err := exec.CommandContext(ctx, env.sandbox.OwnRBD(), full...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("rbd %v: %w (%s)", args, err, exit.Stderr[max(0, len(exit.Stderr)-200):])
		}

		return fmt.Errorf("rbd %v: %w", args, err)
	}

	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("decode rbd %v: %w", args, err)
	}

	return nil
}

// pause waits d, reporting false if ctx ends first.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
