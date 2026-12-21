package ceph

import (
	"errors"
	"testing"
)

// A GENERATION'S SIZE IS READ FROM THE IMAGE POOL, AS THE STORE PROVISIONED IT (#516 stage 4c): what a golden
// build's root, cloned from it, holds before it is grown. A reference naming no generation is refused before
// anything is asked, and one the pool does not hold is said gone, so an alias is resolved again.
func TestAGenerationsSizeIsReadFromTheImagePool(t *testing.T) {
	t.Parallel()

	f := newGoldenFake()
	f.answer["info"] = byImage(map[string]string{
		"billet-images/ubuntu-2404-x64@g20261206": `{"size":8589934592}`,
		// THE IMAGE ITSELF HAS A SIZE TOO, which a reference naming no generation must never be answered.
		"billet-images/ubuntu-2404-x64": `{"size":4294967296}`,
	})

	c := goldenFakeClient(t, f)

	if got, err := c.GenerationBytes(t.Context(), "ubuntu-2404-x64@g20261206"); err != nil || got != 8<<30 {
		t.Errorf("GenerationBytes = %d, %v; want 8 GiB", got, err)
	}

	for _, unnamed := range []string{"ubuntu-2404-x64", ""} {
		if got, err := c.GenerationBytes(t.Context(), unnamed); err == nil {
			t.Errorf("GenerationBytes(%q) = %d, want a refusal: it names no generation", unnamed, got)
		}
	}

	_, err := c.GenerationBytes(t.Context(), "ubuntu-2404-x64@g20261205")
	if !errors.Is(err, ErrNoSuchImage) || !c.GenerationGone(err) {
		t.Errorf("a generation the pool does not hold answered %v, want it gone, as a clone of it says", err)
	}
}
