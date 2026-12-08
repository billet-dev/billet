package awsmicrovm

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/awscreds"
)

// THE REFUSAL AND THE LISTING ARE ASKED OF LAMBDA, since a fake answers what its author
// read and the service answers what it does: a refusal's code in a header, not in its
// body (measured 2026-12-08), and a listing's paging and items. It only reads, so it
// spends nothing.
//
// SKIPPED WITHOUT A REGION. Set BILLET_MICROVM_TEST_REGION with credentials in the
// environment that may call lambda:GetMicrovm and lambda:ListMicrovms; set
// BILLET_MICROVM_TEST_IMAGE and BILLET_MICROVM_TEST_VERSION to list an image version
// too.
func TestRealLambdaAnswersInTheShapeTheClientReads(t *testing.T) {
	region := os.Getenv("BILLET_MICROVM_TEST_REGION")
	if region == "" {
		t.Skip("set BILLET_MICROVM_TEST_REGION")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	c := New(region, "", awscreds.Default(), nil)

	_, err := c.Get(ctx, "microvm-00000000-0000-0000-0000-000000000000")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("a MicroVM that does not exist: %v, want %v", err, ErrNotFound)
	}

	image, version := os.Getenv("BILLET_MICROVM_TEST_IMAGE"), os.Getenv("BILLET_MICROVM_TEST_VERSION")
	if image == "" || version == "" {
		return
	}

	all, err := c.List(ctx, image, version)
	if err != nil {
		t.Fatalf("list %s %s: %v", image, version, err)
	}

	for _, m := range all {
		got, err := c.Get(ctx, m.ID)
		if err != nil {
			t.Fatalf("get %s, which was listed: %v", m.ID, err)
		}

		if got.ImageARN != m.ImageARN || got.ImageVersion != m.ImageVersion || !got.StartedAt.Equal(m.StartedAt) {
			t.Errorf("listed %+v, read %+v", m, got)
		}

		t.Logf("%s %s endpoint=%s started=%s terminated=%s reason=%q", got.ID, got.State, got.Endpoint,
			got.StartedAt.Format(time.RFC3339), got.TerminatedAt.Format(time.RFC3339), got.StateReason)
	}

	t.Logf("%d MicroVMs of %s %s", len(all), image, version)
}
