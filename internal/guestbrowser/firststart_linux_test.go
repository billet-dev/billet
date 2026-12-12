package guestbrowser

import (
	"testing"
	"time"
)

// A LAUNCH'S CHROME IS GIVEN THE ENGINE'S OWN BOUNDS, OR ITS FIRST START WHERE THAT IS LONGER: a
// validation's, on pages not yet fetched, is given longer; a shorter one never cuts the engine's.
func TestALaunchsFirstStartIsNeverShorterThanTheEnginesOwn(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		first, bound, want time.Duration
	}{
		{0, versionBound, versionBound},
		{0, portFileBound, portFileBound},
		{3 * time.Minute, versionBound, 3 * time.Minute},
		{3 * time.Minute, portFileBound, 3 * time.Minute},
		{time.Second, versionBound, versionBound},
		{3 * time.Minute, setupBound, 3 * time.Minute},
		{3 * time.Minute, verifyBound, 3 * time.Minute},
		{3 * time.Minute, displayBound, 3 * time.Minute},
	} {
		e := &Engine{cfg: Config{FirstStart: c.first}}
		if got := e.firstStart(c.bound); got != c.want {
			t.Errorf("first start %s, bound %s: %s, want %s", c.first, c.bound, got, c.want)
		}
	}
}
