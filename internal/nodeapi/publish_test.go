package nodeapi

import (
	"encoding/json"
	"testing"
)

// A RUN'S PUBLISH'S STREAM KIND, ITS FIELDS AND ITS REFUSAL ARE PUBLISHED BYTES (#1321): a node at
// VersionPublish reads these opens as written, and a plane reads its refusal by its code, so the
// literals are pinned here, not only the constants both ends share.
func TestThePublishStreamIsPinned(t *testing.T) {
	t.Parallel()

	for payload, want := range map[string]StreamOpen{
		`{"kind":"workspace-publish","compute":"c1","branch":"billet/fix","push":true}`: {
			Kind: StreamWorkspacePublish, Compute: "c1", Branch: "billet/fix", Push: true},
		`{"kind":"workspace-publish","compute":"c1","branch":"billet/fix"}`: {
			Kind: StreamWorkspacePublish, Compute: "c1", Branch: "billet/fix"},
	} {
		var open StreamOpen
		if err := json.Unmarshal([]byte(payload), &open); err != nil {
			t.Fatal(err)
		}

		if open.Kind != want.Kind || open.Compute != want.Compute || open.Branch != want.Branch || open.Push != want.Push {
			t.Errorf("the open %s decodes as %+v", payload, open)
		}

		out, err := json.Marshal(want)
		if err != nil || string(out) != payload {
			t.Errorf("a publish's open encodes as %s (%v), want %s", out, err, payload)
		}
	}

	if StreamClass(StreamWorkspacePublish) != ChannelInteractive {
		t.Errorf("a publish is opened on the %s channel, want interactive", StreamClass(StreamWorkspacePublish))
	}

	if StreamGoldenTooOld != "golden_too_old" {
		t.Errorf("a golden too old to publish is refused %q", StreamGoldenTooOld)
	}
}
