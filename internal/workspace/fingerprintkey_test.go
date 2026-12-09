package workspace

import "testing"

// A GOLDEN'S FINGERPRINTS ARE KEYED BY ITS IMAGE ONLY WHERE THAT IS PINNED (#1781): an alias, or a
// bare name, moves, so each golden of one is keyed by its own snapshot too.
func TestAGoldensFingerprintKey(t *testing.T) {
	t.Parallel()

	for image, want := range map[string]string{
		"ubuntu-2404-x64@g20261206": "ubuntu-2404-x64@g20261206",
		"ubuntu-2404-x64@verified":  "ubuntu-2404-x64@verified#gold-1",
		"ubuntu-2404-x64":           "ubuntu-2404-x64#gold-1",
		"ubuntu-2404-x64@":          "ubuntu-2404-x64@#gold-1",
	} {
		g := Golden{Image: image, Snapshot: "gold-1"}
		if got := g.FingerprintKey(); got != want {
			t.Errorf("%q: keyed %q, want %q", image, got, want)
		}

		if pinned := g.PinnedImage(); pinned != (want == image) {
			t.Errorf("%q: pinned %t", image, pinned)
		}
	}
}
