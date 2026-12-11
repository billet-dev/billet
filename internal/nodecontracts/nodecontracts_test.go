package nodecontracts

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// A PROOF STANDS ONLY FOR ITS OWN DEPLOYMENT, WITHIN ITS AGE (#1710): what was written reads back
// whole; another deployment's, one too old, one dated ahead, one of another format, one with a
// field this format lacks or anything after it, and one past its bound are each not a proof.
func TestAProofStandsOnlyForItsDeploymentWithinItsAge(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	doc := Document{Deployment: "dep-1", Epoch: 3, Read: now.Add(-time.Minute), Nodes: []Node{
		{Name: "metal-1", Provider: "firecracker", Contract: "7", Live: true},
	}}

	var buf bytes.Buffer
	if err := Write(&buf, doc); err != nil {
		t.Fatal(err)
	}

	written := buf.String()

	got, err := Read(strings.NewReader(written), "dep-1", now)
	if err != nil || len(got.Nodes) != 1 || got.Nodes[0] != doc.Nodes[0] || !got.Read.Equal(doc.Read) {
		t.Fatalf("Read = %+v, %v; want what was written", got, err)
	}

	for name, c := range map[string]struct {
		body       string
		deployment string
		now        time.Time
	}{
		"another deployment's":  {written, "dep-2", now},
		"no deployment here":    {written, "", now},
		"too old":               {written, "dep-1", now.Add(MaxAge)},
		"dated ahead":           {written, "dep-1", now.Add(-time.Minute - MaxAhead - time.Second)},
		"no epoch":              {strings.Replace(written, `"epoch": 3`, `"epoch": 0`, 1), "dep-1", now},
		"another format":        {strings.Replace(written, Format, "billet-node-contracts/2", 1), "dep-1", now},
		"a field it lacks":      {strings.Replace(written, `"nodes"`, `"extra": 1, "nodes"`, 1), "dep-1", now},
		"something after it":    {written + "{}", "dep-1", now},
		"past its bound":        {written + strings.Repeat(" ", MaxBytes), "dep-1", now},
		"a node without a name": {strings.Replace(written, `"metal-1"`, `""`, 1), "dep-1", now},
	} {
		if _, err := Read(strings.NewReader(c.body), c.deployment, c.now); !errors.Is(err, ErrNotAProof) {
			t.Errorf("%s: Read = %v, want ErrNotAProof", name, err)
		}
	}
}
