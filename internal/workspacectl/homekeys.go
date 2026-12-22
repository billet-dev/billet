package workspacectl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/nodeapi"
)

// HomeKeyLister is Homes whose store lists the keys it holds (#1279), so one a restored ledger
// forgot is found and owed its revocation.
type HomeKeyLister interface {
	HomeRevoker
	// HomeName is the name this deployment gives owner's home: what proves a listed home is its own.
	HomeName(owner nodeapi.HomeOwner) string
	// HomesListed is every home the store lists, whosever each is, and whose it says they are;
	// ErrAnotherDeployment where it says another's.
	HomesListed(ctx context.Context) (ListedHomes, error)
	// ClaimHomes is HomesListed once the store was told its homes are this deployment's, which it is, just after
	// ready allows it, only where no deployment has said so and every home there is one proved says is ours.
	ClaimHomes(ctx context.Context, proved func(home string) bool, ready func(context.Context) error) (ListedHomes, error)
	// HomeKeys is every key the store lists of the home named name. ErrHomeKeysUnlistable is a store
	// that lets this control plane list none.
	HomeKeys(ctx context.Context, name string) (HomeKeys, error)
}

// ListedHomes is a homes' store's one listing.
type ListedHomes struct {
	// Place is where they were listed, in Where's terms.
	Place string
	// Ours says the store says its homes are this deployment's.
	Ours  bool
	Names []string
}

// ErrAnotherDeployment is a homes' store another deployment said is its own, where nothing is given, removed or
// swept (#2436).
var ErrAnotherDeployment = errors.New("workspacectl: another deployment keeps its homes in this deployment's store")

// HomeKeys is one home's keys as its store lists them.
type HomeKeys struct {
	// Place is where they were listed, in Where's terms.
	Place string
	// Keys are those named as this control plane names one, and Foreign the names of the rest, which
	// nothing here revokes.
	Keys    []alloc.HomeKey
	Foreign []string
}

// ErrHomeKeysUnlistable is a store that refuses this control plane the listing of a home's keys.
var ErrHomeKeysUnlistable = errors.New("workspacectl: the homes' store does not let their keys be listed")

const (
	// homeKeysEvery is how often the homes' keys are listed. A ledger forgets a key only by a restore,
	// which a controller starts after, and its first pass begins a sweep.
	homeKeysEvery = time.Hour
	// homeKeysAgain is when a sweep that could not read something begins again.
	homeKeysAgain = 5 * time.Minute
	// homeKeysBudget bounds what a pass spends on the sweep, its ledger's reads and writes too, by the
	// wall clock, homeKeysBound one home, and homeKeysFailures how many homes a pass may fail to list
	// before it asks no more. homeKeysAtOnce bounds the keys one ledger
	// transaction judges and records, few enough that a slow ledger commits some every sweep.
	homeKeysBudget   = 20 * time.Second
	homeKeysBound    = 10 * time.Second
	homeKeysFailures = 2
	homeKeysAtOnce   = 8
)

// homeKeySweep is a sweep of the homes' keys, carried across passes.
type homeKeySweep struct {
	// next is when a sweep begins, and names the homes this one has yet to list.
	next  time.Time
	names []string
	// place is where they were listed, and where each one's keys must be.
	place string
	// owners are the owners whose homes are proved this deployment's, by their homes' names.
	owners map[string]alloc.HomeOwner
	// unread, unproved, unprovedKeys, uncertain and foreign are what this sweep could not settle.
	unread, unproved, unprovedKeys, uncertain, foreign int
}

// sweepHomeKeys records owed every key the homes' store lists that the ledger forgot (#1279), for
// revokeHomes to revoke. ONLY IN A HOME PROVED THIS DEPLOYMENT'S, by being named as one of the
// ledger's own owners' is: a name says nothing of whose any other home is, and another
// deployment's keys would read here as forgotten ones while its workspaces run. Those, and a key
// whose compute is charged, are counted and left.
func (c *Controller) sweepHomeKeys(ctx context.Context) error {
	l, ok := c.homes.(HomeKeyLister)
	if !ok {
		return nil
	}

	s := &c.homeKeys
	began := c.now()

	ctx, cancel := context.WithTimeout(ctx, homeKeysBudget)
	defer cancel()

	if len(s.names) == 0 {
		if c.now().Before(s.next) {
			return nil
		}

		// SAID LATER WHATEVER BECOMES OF THIS ONE, so a store that fails is not asked every pass.
		*s = homeKeySweep{next: c.now().Add(homeKeysAgain)}

		if err := c.beginHomeKeys(ctx, l, s); err != nil {
			return err
		}
	} else if err := c.homesStillOurs(ctx, l, s); err != nil {
		// WHAT IS LEFT OF A SWEEP BEGUN BEFORE another deployment's marker, or at another store, is not swept.
		*s = homeKeySweep{next: c.now().Add(homeKeysAgain)}

		return fmt.Errorf("no more homes' keys were swept: %w", err)
	}

	var errs []error

	// A HOME IS ASKED ONLY WITH ITS WHOLE ALLOWANCE LEFT, and waits for the next pass otherwise: one begun on what
	// others left would fail there on every sweep, and its keys never be judged.
	for len(s.names) > 0 && len(errs) < homeKeysFailures && homeKeysBudget-c.since(began) >= homeKeysBound {
		name := s.names[0]
		s.names = s.names[1:]

		err := c.sweepHome(ctx, l, s, name)

		switch {
		case errors.Is(err, ErrHomeKeysUnlistable):
			// NO OTHER HOME WOULD ANSWER EITHER, until an operator adds the caps.
			*s = homeKeySweep{next: c.now().Add(homeKeysEvery)}

			return fmt.Errorf("whether a restored ledger forgot any home's key cannot be told, since they cannot be "+
				"listed; `billet check` says which caps to add: %w", err)
		case err != nil:
			s.unread++

			errs = append(errs, fmt.Errorf("whether the ledger forgot a key of the home %s could not be told: %w", name,
				err))
		}
	}

	if len(s.names) == 0 {
		c.endHomeKeys(s)
	}

	return errors.Join(errs...)
}

// beginHomeKeys reads the owners that prove which homes are this deployment's, and lists the homes. NOTHING IS SWEPT
// WHERE ANOTHER DEPLOYMENT KEEPS ITS HOMES (#2436), or where that could not be told. This is also what marks a store
// whose homes were given before there were markers, once the ledger proves them all.
func (c *Controller) beginHomeKeys(ctx context.Context, l HomeKeyLister, s *homeKeySweep) error {
	ctx, cancel := context.WithTimeout(ctx, homeKeysBound)
	defer cancel()

	owners, err := c.alloc.HomeOwners(ctx)
	if err != nil {
		return err
	}

	ours := HomesOf(l, owners)

	listed, err := l.ClaimHomes(ctx, func(home string) bool {
		_, proved := ours[home]

		return proved
	}, c.alloc.HoldsClaim)
	if err != nil {
		return fmt.Errorf("whether the ledger forgot any home's key could not be told: %w", err)
	}

	s.names, s.place, s.owners = listed.Names, listed.Place, ours

	return nil
}

// homesStillOurs is nil while the store s was begun at is the one listed now, and no other deployment's.
func (c *Controller) homesStillOurs(ctx context.Context, l HomeKeyLister, s *homeKeySweep) error {
	ctx, cancel := context.WithTimeout(ctx, homeKeysBound)
	defer cancel()

	listed, err := l.HomesListed(ctx)
	if err == nil && listed.Place != s.place {
		err = fmt.Errorf("the homes are at %s now, and the sweep began at %s", listed.Place, s.place)
	}

	return err
}

// HomesOf is owners by the name l gives each one's home.
func HomesOf(l interface {
	HomeName(owner nodeapi.HomeOwner) string
}, owners []alloc.HomeOwner,
) map[string]alloc.HomeOwner {
	out := make(map[string]alloc.HomeOwner, len(owners))
	for _, o := range owners {
		out[l.HomeName(nodeapi.HomeOwner{Org: o.Org, User: o.User})] = o
	}

	return out
}

// sweepHome lists the home named name and records what the ledger forgot of it.
func (c *Controller) sweepHome(ctx context.Context, l HomeKeyLister, s *homeKeySweep, name string) error {
	ctx, cancel := context.WithTimeout(ctx, homeKeysBound)
	defer cancel()

	listed, err := l.HomeKeys(ctx, name)
	if err != nil {
		return err
	}

	s.foreign += len(listed.Foreign)

	if len(listed.Keys) == 0 {
		return nil
	}

	// NEVER A KEY OF ANOTHER STORE, which was not told these homes are ours.
	if listed.Place != s.place {
		return fmt.Errorf("its keys were listed at %s, and the homes at %s", listed.Place, s.place)
	}

	owner, ours := s.owners[name]
	if !ours {
		s.unproved++
		s.unprovedKeys += len(listed.Keys)

		return nil
	}

	// THE LEDGER AFTER THE LISTING, each batch judged in the transaction that records it, so a
	// home of many keys never holds the ledger's one writer for them all.
	for keys := range slices.Chunk(listed.Keys, homeKeysAtOnce) {
		judged, err := c.alloc.RecordForgottenHomeKeys(ctx, listed.Place, owner, keys)
		if err != nil {
			return err
		}

		s.uncertain += len(judged.Uncertain)

		for _, k := range judged.Forgotten {
			c.log.Warn("a home key the ledger had no record of is owed its revocation: a restored ledger forgot it",
				"compute", k.Compute, "home", name, "place", listed.Place)
		}
	}

	return nil
}

// endHomeKeys says what a whole sweep could not settle, and when the next begins.
func (c *Controller) endHomeKeys(s *homeKeySweep) {
	if s.unproved+s.uncertain+s.foreign > 0 {
		c.log.Warn("the homes' store lists keys that nothing here revokes; `billet check` names each",
			"homes_not_proved_ours", s.unproved, "their_keys", s.unprovedKeys,
			"keys_whose_computes_may_run", s.uncertain, "keys_made_outside_billet", s.foreign)
	}

	every := homeKeysEvery
	if s.unread > 0 {
		every = homeKeysAgain
	}

	*s = homeKeySweep{next: c.now().Add(every)}
}
