package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/api"
)

// A REPOSITORY'S GITHUB ID IS KEPT A FEW MINUTES FOR EVERYONE, AND THE READS THAT REACH GITHUB ARE
// BOUNDED AN HOUR (#519): the host choices spend the installation's budget that creates and token
// renewals spend too, so they ask GitHub at most so often, then answer 429; a read that failed is
// kept for nothing.
func TestTheHostChoicesAskGitHubWithinABudget(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	reads := 0
	resolve := func(_ context.Context, repository string) (int64, error) {
		reads++
		if repository == "acme/down" {
			return 0, errors.New("GitHub did not answer")
		}

		return 7777, nil
	}

	var ids repositoryIDs
	if id, err := ids.of(t.Context(), "acme/web", at, resolve); err != nil || id != 7777 || reads != 1 {
		t.Fatalf("a first read: %d, %v, %d reads", id, err, reads)
	}
	if id, err := ids.of(t.Context(), "ACME/web", at.Add(4*time.Minute), resolve); err != nil || id != 7777 || reads != 1 {
		t.Errorf("within the minutes kept: %d, %v, %d reads; want it kept", id, err, reads)
	}
	if _, err := ids.of(t.Context(), "acme/web", at.Add(5*time.Minute), resolve); err != nil || reads != 2 {
		t.Errorf("past the minutes kept: %v, %d reads; want it read again", err, reads)
	}
	if _, err := ids.of(t.Context(), "acme/down", at, resolve); err == nil {
		t.Error("a read GitHub did not answer was answered")
	}
	if _, err := ids.of(t.Context(), "acme/down", at, resolve); err == nil || reads != 4 {
		t.Errorf("a read that failed, asked again: %v, %d reads; want it read again", err, reads)
	}

	// THE HOUR'S BUDGET, spent by reads of repositories none of which is kept yet.
	var spent repositoryIDs
	for i := range repositoryIDReads {
		if _, err := spent.of(t.Context(), fmt.Sprintf("acme/r%d", i), at, resolve); err != nil {
			t.Fatalf("read %d of the budget: %v", i, err)
		}
	}
	before := reads
	_, err := spent.of(t.Context(), "acme/one-more", at.Add(59*time.Minute), resolve)
	if r, ok := errors.AsType[*api.Refusal](err); !ok || r.Status != http.StatusTooManyRequests || reads != before {
		t.Errorf("past the hour's budget: %v, %d reads; want 429 and GitHub not asked", err, reads-before)
	}
	if _, err := spent.of(t.Context(), "acme/one-more", at.Add(time.Hour), resolve); err != nil || reads != before+1 {
		t.Errorf("an hour on: %v, %d reads; want it read", err, reads-before)
	}
}

// ambiguousAccess is a deployment whose configuration names two workspaces Apps that could answer.
type ambiguousAccess struct{ grantedAccess }

func (ambiguousAccess) ResolveRepository(context.Context, string) (int64, error) {
	return 0, fmt.Errorf("%w: %w: two targets", ErrNoWorkspacesApp, ErrWorkspacesAppAmbiguous)
}

// TWO WORKSPACES APPS THAT COULD ANSWER ARE COULD-NOT-TELL, never a repository with no golden.
func TestTheHostChoicesOfAnAmbiguousAppAreCouldNotTell(t *testing.T) {
	t.Parallel()

	_, a, _ := controllerOver(t)
	e := edgeOver(t, a, ambiguousAccess{})

	_, err := e.HostChoices(t.Context(), api.WorkspaceOwner{Login: "octocat", ID: provedOctocat.User}, "acme/web", "",
		false)
	if !errors.Is(err, ErrWorkspacesAppAmbiguous) || errors.Is(err, api.ErrNoGoldenToChoose) {
		t.Errorf("an ambiguous App: %v; want it said as could-not-tell", err)
	}
}
