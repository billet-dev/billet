package awsscheduler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/awscreds"
)

// A WAKE'S LIFE IS ASKED OF SCHEDULER, since a fake answers what its author read and the
// service answers what it does: a create read back as the wake, an update read back as the
// new one, a second create of the name refused, a delete, and the schedule then not found to
// a read and to a second delete. Its time is a year out and its instance one that does not
// exist, so nothing fires and nothing is started; the schedule is deleted whatever happens.
//
// SKIPPED WITHOUT A ROLE. Set BILLET_SCHEDULER_TEST_REGION and BILLET_SCHEDULER_TEST_ROLE, a
// role Scheduler may assume (Scheduler refuses a create naming one it may not, measured
// 2026-12-19), with credentials in the environment that may call IAMActions on schedules
// named billet-test-* in the default group and iam:PassRole on that role.
func TestRealSchedulerKeepsAWakeAsAsked(t *testing.T) {
	region, role := os.Getenv("BILLET_SCHEDULER_TEST_REGION"), os.Getenv("BILLET_SCHEDULER_TEST_ROLE")
	if region == "" || role == "" {
		t.Skip("set BILLET_SCHEDULER_TEST_REGION and BILLET_SCHEDULER_TEST_ROLE")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	c := New(region, "", awscreds.Default(), nil)

	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)

	w := Wake{
		Name: "billet-test-" + hex.EncodeToString(suffix), At: time.Now().UTC().AddDate(1, 0, 0),
		Instance: "i-0f3a9c2b7d1e4a5b6", RoleARN: role, Retries: 3, MaxAge: time.Hour,
	}

	t.Logf("schedule %s", w.Name)

	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		defer ccancel()

		if err := c.Delete(cctx, w.Name, ""); err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("clean up %s: %v", w.Name, err)
		}
	})

	if _, err := c.Create(ctx, w); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if s, err := c.Get(ctx, w.Name, ""); err != nil || !s.Is(w) {
		t.Fatalf("the created wake read back differing in %v, %v", differs(s, w), err)
	}

	if _, err := c.Create(ctx, w); !errors.Is(err, ErrConflict) {
		t.Errorf("a second create of the name: %v, want %v", err, ErrConflict)
	}

	moved := w
	moved.At = w.At.Add(time.Hour)
	moved.Retries = 5

	if err := c.Update(ctx, moved); err != nil {
		t.Fatalf("Update: %v", err)
	}

	s, err := c.Get(ctx, w.Name, "")
	if err != nil || !s.Is(moved) || s.Is(w) {
		t.Fatalf("the updated wake read back differing in %v, %v", differs(s, moved), err)
	}

	if err := c.Delete(ctx, w.Name, ""); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := c.Get(ctx, w.Name, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("a deleted wake read back: %v, want %v", err, ErrNotFound)
	}

	if err := c.Delete(ctx, w.Name, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second delete: %v, want %v", err, ErrNotFound)
	}
}

// differs names the fields of s that are not w's, never their values: what Scheduler answered
// is not quoted, a mismatched input least of all.
func differs(s Schedule, w Wake) []string {
	var out []string

	for name, same := range map[string]bool{
		"name": s.Name == w.Name, "group": s.Group == w.group(), "expression": s.Expression == w.expression(),
		"timezone": s.Timezone == "UTC", "state": s.State == "ENABLED", "kms key": s.KMSKey == "",
		"after completion": s.ActionAfterCompletion == "DELETE", "flexible mode": s.FlexibleMode == "OFF",
		"flexible window": s.FlexibleWindow == nil, "target": s.TargetARN == StartInstancesTarget,
		"role": s.RoleARN == w.RoleARN, "input": s.Input == w.input(), "dead letter": s.DeadLetterARN == w.DeadLetterARN,
		"retries": s.Retries == w.Retries, "age": s.MaxAge == w.MaxAge,
	} {
		if !same {
			out = append(out, name)
		}
	}

	return out
}
