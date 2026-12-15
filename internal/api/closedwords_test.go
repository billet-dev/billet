package api_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/workspace"
)

// documentEnums is each schema's members' enums in the API's own document, by "schema.member".
func documentEnums(t *testing.T) map[string][]string {
	t.Helper()

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(api.Schema, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for name, schema := range doc.Components.Schemas {
		for member, p := range schema.Properties {
			if len(p.Enum) > 0 {
				out[name+"."+member] = slices.Sorted(slices.Values(p.Enum))
			}
		}
	}

	return out
}

// words is a closed set's values as plain strings, sorted, with extra beside them.
func words[T ~string](set []T, extra ...string) []string {
	out := slices.Clone(extra)
	for _, v := range set {
		out = append(out, string(v))
	}
	slices.Sort(out)

	return out
}

// THE API'S CLOSED MEMBERS ARE THEIR SOURCES' OWN SETS (#1328): each member the document names holds exactly
// the values of the closed set billet answers it from, both ways. A value the source may hold that the
// document does not name would fail the API's own check of its answer; one the document names that no source
// holds is a word no client will ever see.
func TestTheAPIsClosedMembersAreTheirSourcesSets(t *testing.T) {
	t.Parallel()

	enums := documentEnums(t)
	for member, source := range map[string][]string{
		// store_lost is the API's own word for a destroy that ended without discarding its checkout (#1085).
		"apiwire.WorkspaceResponse.state": words(workspace.States(), "store_lost"),
		// Empty is no clone asked, as for a fork.
		"apiwire.WorkspaceResponse.clone":       words(workspace.CloneStates(), ""),
		"apiwire.WaitingTask.state":             words(workspace.TaskRequestStates()),
		"apiwire.GoldenRequest.state":           words(workspace.GoldenRequestStates()),
		"apiwire.RepositoryGoldenRequest.state": words(workspace.GoldenRequestStates()),
		"api.ErrorBody.quota":                   words(append(application.QuotaNames(), schedule.QuotaNames()...)),
	} {
		if got := enums[member]; !slices.Equal(got, source) {
			t.Errorf("the API names %s as %v; its source's set is %v", member, got, source)
		}
	}

	// AND EVERY CLOSED MEMBER IS ONE: no answer's member the issue named is a plain string any longer.
	for _, member := range []string{"api.ErrorBody.code", "apiwire.HostChoice.state", "apiwire.SetupState.state",
		"apiwire.SetupState.reason"} {
		if len(enums[member]) == 0 {
			t.Errorf("the API names no values for %s", member)
		}
	}
}
