package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/releasesource"
)

// A STATEMENT IS DATED AFTER THE ONE IT REPLACES, or not made.
func TestAStatementIsDatedAfterTheOneItReplaces(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		after string
		want  time.Time
	}{
		"an earlier one":   {statementAt(now.Add(-time.Hour)), now},
		"the same instant": {statementAt(now), now.Add(time.Second)},
		"a clock ahead":    {statementAt(now.Add(3 * time.Minute)), now.Add(3*time.Minute + time.Second)},
		"too far ahead":    {statementAt(now.Add(releasesource.ChannelClockSkew)), time.Time{}},
		"no date":          {`{"tag":"v0.1.0"}`, time.Time{}},
		"not a statement":  {"<html>", time.Time{}},
	} {
		path := filepath.Join(t.TempDir(), "stable.json")
		if err := os.WriteFile(path, []byte(tc.after), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}

		if got, err := dated(path, now); !got.Equal(tc.want) || (err != nil) != tc.want.IsZero() {
			t.Errorf("%s: dated %s, %v, want %s", name, got, err, tc.want)
		}
	}

	if got, err := dated("", now); err != nil || !got.Equal(now) {
		t.Errorf("a first statement is dated %s, %v", got, err)
	}

	if _, err := dated(filepath.Join(t.TempDir(), "none"), now); err == nil {
		t.Error("one that cannot be read was taken for none")
	}
}

func statementAt(at time.Time) string {
	return fmt.Sprintf(`{"published_at":%q}`, at.Format(time.RFC3339Nano))
}
