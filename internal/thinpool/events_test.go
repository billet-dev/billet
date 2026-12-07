package thinpool

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// A POOL'S EVENTS ARE ITS DEVICE'S NUMBER AND COUNT, read by name in one dmsetup call, and
// anything else it answers is an error, never a count of 0.
func TestAPoolsEventsAreItsDeviceAndCount(t *testing.T) {
	t.Parallel()

	var asked []string

	answer := "252:2:6\n"
	pool, err := New("billet-roots", "/dev/meta", "/dev/data", func(_ context.Context, bin string, args ...string) ([]byte, error) {
		asked = append([]string{bin}, args...)

		return []byte(answer), nil
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := pool.Events(t.Context())
	if err != nil || got != (Events{Device: "252:2", Count: 6}) {
		t.Fatalf("Events = %+v, %v", got, err)
	}

	if want := []string{"dmsetup", "info", "-c", "--noheadings", "--separator", ":", "-o", "major,minor,events",
		"billet-roots"}; !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}

	for _, bad := range []string{"", "252:2\n", "252:2:x\n", "x:2:6\n", "252:2:6:1\n", "252:2:-1\n"} {
		answer = bad
		if got, err := pool.Events(t.Context()); err == nil {
			t.Errorf("an answer of %q read as %+v", bad, got)
		}
	}

	failing, err := New("billet-roots", "/dev/meta", "/dev/data", func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("Device does not exist")
	})
	if err != nil {
		t.Fatal(err)
	}

	if got, err := failing.Events(t.Context()); err == nil {
		t.Errorf("a failed read answered %+v", got)
	}
}

// A LINE OF THE KERNEL'S LOG IS A CHANGE ONLY OF ITS OWN POOL'S DEVICE, as kernel 7.0 words
// them (measured 2026-12-07): the low-water mark, a switch back to write, and a switch to
// any other mode, one billet has not seen among them, which is losing.
func TestALineOfTheKernelsLogIsAChangeOfItsOwnPool(t *testing.T) {
	t.Parallel()

	for line, want := range map[string]Change{
		"device-mapper: thin: 252:2: reached low water mark for data device: sending event.":          ChangeLowWater,
		"device-mapper: thin: 252:2: reached low water mark for metadata device: sending event.":      ChangeLowWater,
		"device-mapper: thin: 252:2: switching pool to out-of-data-space (error IO) mode":             ChangeLosing,
		"device-mapper: thin: 252:2: switching pool to out-of-data-space (queue IO) mode":             ChangeLosing,
		"device-mapper: thin: 252:2: switching pool to read-only mode":                                ChangeLosing,
		"device-mapper: thin: 252:2: switching pool to fail mode":                                     ChangeLosing,
		"device-mapper: thin: 252:2: switching pool to a mode not yet written":                        ChangeLosing,
		"device-mapper: thin: 252:2: switching pool to write mode":                                    ChangeWrite,
		"device-mapper: thin: 252:2: metadata operation 'dm_pool_commit_metadata' failed: error = -5": ChangeNone,
		"device-mapper: thin: 252:20: switching pool to fail mode":                                    ChangeNone,
		"device-mapper: thin: 252:7: switching pool to out-of-data-space (error IO) mode":             ChangeNone,
		"Buffer I/O error on dev dm-0, logical block 0, async page read":                              ChangeNone,
		"switching pool to fail mode":                                                                 ChangeNone,
	} {
		if got := ChangeOf(line, "252:2"); got != want {
			t.Errorf("ChangeOf(%q) = %d, want %d", line, got, want)
		}
	}
}
