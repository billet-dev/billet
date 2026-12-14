package app

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/guestagentstate"
)

// THE API'S WORDS FOR AN AGENT ARE ITS GUEST'S OWN (#1328): the reader hands a guest's word to the API as it
// read it, so each closed member the document names holds exactly the values the guest's answer is read
// with. One the guest may say that the document does not would fail the API's own check of its answer; one
// the document names that no guest says is a word no client will see.
func TestTheAgentsWordsInTheAPIAreTheGuestsOwn(t *testing.T) {
	t.Parallel()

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
	state, ok := doc.Components.Schemas["apiwire.AgentState"]
	if !ok {
		t.Fatal("the document has no agent state")
	}

	members := guestagentstate.Members()
	if len(members) == 0 {
		t.Fatal("the guest names no closed member")
	}
	for member, guest := range members {
		named := slices.Sorted(slices.Values(state.Properties[member].Enum))
		if !slices.Equal(named, guest) {
			t.Errorf("the API names %s as %v; the guest's answer is read with %v", member, named, guest)
		}
	}

	// AND EVERY CLOSED MEMBER THE DOCUMENT NAMES IS THE GUEST'S, but billet's own words for how it read it.
	billets := map[string]bool{"read": true, "why": true, "reported_by": true}
	for member, p := range state.Properties {
		if _, guests := members[member]; len(p.Enum) > 0 && !billets[member] && !guests {
			t.Errorf("the API names %s as %v, which no guest's answer is read with", member, p.Enum)
		}
	}
}
