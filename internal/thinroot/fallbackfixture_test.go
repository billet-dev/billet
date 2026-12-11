package thinroot

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// fallbackFixtures is the host role's fixture directory for the record of launches made
// in the store, which its Ceph health alert reads (#1497).
var fallbackFixtures = filepath.Join("..", "..", "ansible_collections", "billet_dev", "billet", "tests", "fixtures",
	"root-pool-fallback")

// THE HOST ROLE'S ALERT READS THE RECORD AS THE NODE WRITES IT: each fixture is the record
// recordFallback writes for a run of launches, at a steered clock, with endFallback where
// a launch on the pool ended an episode, and the committed file is compared with it on
// every run (BILLET_UPDATE_FIXTURES=1 rewrites them). The role's scenario reads nothing
// written by hand.
func TestTheFallbackFixturesAreTheNodesRecords(t *testing.T) {
	t.Parallel()

	at := func(s string) time.Time {
		t.Helper()

		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}

		return v
	}

	// A launch made in the store at a time for a reason; a reason of "" is a launch the
	// pool took, which ends the episode (endFallback).
	type launch struct {
		at     string
		reason string
	}

	const ended = ""

	episodes := map[string][]launch{
		// The first launch the pool could not take.
		"first": {{"2026-12-07T10:00:00Z", FallbackFull}},
		// The same episode three launches on, its reason the last one's.
		"episode": {
			{"2026-12-07T10:00:00Z", FallbackFull},
			{"2026-12-07T10:05:00.25Z", FallbackFull},
			{"2026-12-07T11:30:00Z", FallbackUnavailable},
		},
		// Another episode, begun within a day of the first, once a launch the pool took
		// ended it.
		"soon": {
			{"2026-12-07T10:00:00Z", FallbackFull},
			{"2026-12-07T12:59:00Z", ended},
			{"2026-12-07T13:00:00Z", FallbackFull},
		},
		// Another, more than a day after the first.
		"next": {
			{"2026-12-07T10:00:00Z", FallbackFull},
			{"2026-12-08T11:00:00Z", ended},
			{"2026-12-08T12:00:00.123456789Z", FallbackUnreadable},
		},
		// And another, more than a day after that.
		"later": {
			{"2026-12-08T12:00:00.123456789Z", FallbackUnreadable},
			{"2026-12-10T08:00:00Z", ended},
			{"2026-12-10T09:00:00Z", FallbackFull},
		},
	}

	var names []string

	for name, launches := range episodes {
		names = append(names, name+".json")

		var clock time.Time

		d := &Disk{dir: t.TempDir(), now: func() time.Time { return clock }}

		count, since := 0, ""

		for _, l := range launches {
			clock = at(l.at)

			if l.reason == ended {
				if err := d.endFallback(); err != nil {
					t.Fatal(err)
				}

				count, since = 0, ""

				continue
			}

			if err := d.recordFallback(l.reason); err != nil {
				t.Fatal(err)
			}

			count++
			if since == "" {
				since = l.at
			}
		}

		f, ok, err := ReadFallback(d.dir)
		if err != nil || !ok || f.Count != count || !f.Since.Equal(at(since)) {
			t.Fatalf("%s: the node reads back %+v, %t, %v; want %d since %s", name, f, ok, err, count, since)
		}

		written, err := os.ReadFile(fallbackPath(d.dir))
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(fallbackFixtures, name+".json")

		if os.Getenv("BILLET_UPDATE_FIXTURES") == "1" {
			if err := os.MkdirAll(fallbackFixtures, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(path, written, 0o644); err != nil {
				t.Fatal(err)
			}

			continue
		}

		committed, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (BILLET_UPDATE_FIXTURES=1 writes the fixtures)", name, err)
		}

		if !bytes.Equal(committed, written) {
			t.Errorf("%s: the fixture differs from the node's record:\n--- fixture\n%s\n--- node\n%s", name, committed,
				written)
		}
	}

	if os.Getenv("BILLET_UPDATE_FIXTURES") == "1" {
		return
	}

	entries, err := os.ReadDir(fallbackFixtures)
	if err != nil {
		t.Fatal(err)
	}

	var committed []string
	for _, e := range entries {
		committed = append(committed, e.Name())
	}

	slices.Sort(names)

	if !slices.Equal(committed, names) {
		t.Errorf("the committed fixtures are %v, the node writes %v", committed, names)
	}
}
