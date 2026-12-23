package ws

import (
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// AN OWNER IS TOLD OF A HOME THAT STOPPED ANSWERING AND OF ONE THAT CAME BACK (#1158), as the
// guest's word, and of no other.
func TestAnOwnerIsToldWhatTheirHomesStorageDid(t *testing.T) {
	t.Parallel()

	const when = "2026-12-23T15:02:54Z"

	for name, tc := range map[string]struct {
		state *apiwire.HomeStorageState
		want  []string
	}{
		"nothing said": {nil, nil},
		"unknown":      {&apiwire.HomeStorageState{Read: apiwire.HomeStorageUnknown, Why: apiwire.AgentWhyNoService}, nil},
		"answering": {&apiwire.HomeStorageState{Read: apiwire.HomeStorageRead,
			State: apiwire.HomeStorageAnswering}, nil},
		"not answering": {&apiwire.HomeStorageState{Read: apiwire.HomeStorageRead,
			State: apiwire.HomeStorageNotAnswering, At: when}, []string{"Your home storage isn't answering. " +
			"Work that needs it is paused and will go on when it's back.", when, "as its guest reports it"}},
		"reconnected": {&apiwire.HomeStorageState{Read: apiwire.HomeStorageRead,
			State: apiwire.HomeStorageReconnected, At: when}, []string{"Your home storage reconnected at " + when +
			". The last few seconds of work may be missing. If the agent reports file errors, restart it. If it asks " +
			"you to sign in, do that.", "as its guest reports it", "billet ws agent start <workspace> --restart"}},
	} {
		got := describeHomeStorage(tc.state)
		if tc.want == nil && got != "" {
			t.Errorf("%s: said %q, want nothing", name, got)
		}

		for _, want := range tc.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: said %q, want %q in it", name, got, want)
			}
		}
	}
}
