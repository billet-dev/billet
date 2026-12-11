package awsmicrovm

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
)

// THE REFUSAL AND THE LISTING ARE ASKED OF LAMBDA, since a fake answers what its author
// read and the service answers what it does: a refusal's code in a header, not in its
// body (measured 2026-12-08), and a listing's items. They only read, so they spend
// nothing.
//
// SKIPPED WITHOUT A REGION. Set BILLET_MICROVM_TEST_REGION with credentials in the
// environment that may call lambda:GetMicrovm and lambda:ListMicrovms, and for the
// listing BILLET_MICROVM_TEST_IMAGE (an image's ARN) and BILLET_MICROVM_TEST_VERSION, a
// version some MicroVM ran.
func realClient(t *testing.T) (*Client, context.Context) {
	t.Helper()

	region := os.Getenv("BILLET_MICROVM_TEST_REGION")
	if region == "" {
		t.Skip("set BILLET_MICROVM_TEST_REGION")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	return New(region, "", awscreds.Default(), nil), ctx
}

func TestRealLambdaRefusesAMicroVMItDoesNotHold(t *testing.T) {
	c, ctx := realClient(t)

	_, err := c.Get(ctx, "microvm-00000000-0000-0000-0000-000000000000")

	var apiErr *APIError
	if !errors.Is(err, ErrNotFound) || !errors.As(err, &apiErr) || apiErr.Status != 404 {
		t.Fatalf("a MicroVM that does not exist: %v, want a 404 %v", err, ErrNotFound)
	}
}

func TestRealLambdaListsAnImageVersionAsItReadsEach(t *testing.T) {
	c, ctx := realClient(t)

	image, version := os.Getenv("BILLET_MICROVM_TEST_IMAGE"), os.Getenv("BILLET_MICROVM_TEST_VERSION")
	if image == "" || version == "" {
		t.Skip("set BILLET_MICROVM_TEST_IMAGE and BILLET_MICROVM_TEST_VERSION")
	}

	all, err := c.List(ctx, image, version)
	if err != nil {
		t.Fatalf("list %s %s: %v", image, version, err)
	}

	if len(all) == 0 {
		t.Fatalf("%s %s listed no MicroVM: name a version one ran", image, version)
	}

	started := 0

	var oldest time.Time

	// AT MOST TWENTY are read one by one, so a version many MicroVMs ran fits the bound.
	for _, m := range all[:min(len(all), 20)] {
		if !m.StartedAt.IsZero() {
			started++
		}

		got, err := c.Get(ctx, m.ID)
		if err != nil {
			t.Fatalf("get %s, which was listed: %v", m.ID, err)
		}

		if got.ImageARN != image || got.ImageVersion != version ||
			!got.StartedAt.Equal(m.StartedAt) {
			t.Errorf("listed %+v, read %+v", m, got)
		}

		// HOW LONG LAMBDA LISTS A TERMINATED MICROVM is not measured; its read says, from its
		// end, which a listing's item does not carry.
		if got.State == StateTerminated && !got.TerminatedAt.IsZero() &&
			(oldest.IsZero() || got.TerminatedAt.Before(oldest)) {
			oldest = got.TerminatedAt
		}

		t.Logf("%s %s endpoint=%s started=%s terminated=%s reason=%q", got.ID, got.State, got.Endpoint,
			got.StartedAt.Format(time.RFC3339), got.TerminatedAt.Format(time.RFC3339), got.StateReason)
	}

	if oldest.IsZero() {
		t.Logf("no TERMINATED MicroVM read has its end")
	} else {
		t.Logf("the oldest TERMINATED MicroVM listed and read ended %s (%s ago)", oldest.Format(time.RFC3339),
			time.Since(oldest).Round(time.Minute))
	}

	// A TIME THAT READS AS NONE everywhere is a timestamp's shape changed, not MicroVMs
	// that never started: the version named is one MicroVMs ran.
	if started == 0 {
		t.Errorf("no MicroVM of %s %s read a start", image, version)
	}

	t.Logf("%d MicroVMs of %s %s", len(all), image, version)
}
