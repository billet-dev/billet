package awsinstance

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
)

// A STOP IS SIGNED AND READ AS EC2 ANSWERS IT, asked of an instance that does not exist, so
// nothing is stopped: EC2 answers a well-formed id it does not hold InvalidInstanceID.NotFound
// (measured 2026-12-19), which only a request it authenticated reaches.
//
// SKIPPED WITHOUT A REGION. Set BILLET_EC2STOP_TEST_REGION with credentials in the
// environment that may call ec2:StopInstances.
func TestRealEC2RefusesAStopOfAnInstanceItDoesNotHold(t *testing.T) {
	region := os.Getenv("BILLET_EC2STOP_TEST_REGION")
	if region == "" {
		t.Skip("set BILLET_EC2STOP_TEST_REGION")
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)

	_, err := New(region, "", awscreds.Default(), nil).Stop(ctx, "i-0f3a9c2b7d1e4a5b6")

	var apiErr *APIError
	if !errors.Is(err, ErrNotFound) || !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("a stop of an instance that does not exist: %v, want a 400 %v", err, ErrNotFound)
	}
}
