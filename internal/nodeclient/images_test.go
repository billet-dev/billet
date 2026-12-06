package nodeclient

import (
	"slices"
	"testing"
)

// WHAT A NODE SAYS OF ITS GUEST IMAGES ONLY GROWS (#1544): its first reading is a gain,
// held or not, since it says what was unsaid; an image held once stays said; and only an
// image not held before is a gain after that.
func TestWhatANodeSaysOfItsImagesOnlyGrows(t *testing.T) {
	t.Parallel()
	var g guestImages
	if held, known := g.get(); held != nil || known {
		t.Fatalf("before any reading: %v, %v; want nothing, unknown", held, known)
	}
	if !g.missing([]string{"x"}) || !g.missing(nil) {
		t.Fatal("a node that never read its store is missing what it was asked, and nothing")
	}
	if !g.gain(nil) {
		t.Fatal("the first reading, of none held, is not a gain")
	}
	if held, known := g.get(); len(held) != 0 || !known {
		t.Fatalf("after reading none held: %v, %v; want none, known", held, known)
	}
	if !g.missing([]string{"x"}) || g.missing(nil) {
		t.Fatal("missing is wrong after reading none held")
	}
	if !g.gain([]string{"x"}) || g.gain([]string{"x"}) {
		t.Fatal("an image held for the first time is a gain, and again is none")
	}
	if g.gain(nil) {
		t.Fatal("a later reading of none held is a gain")
	}
	if held, _ := g.get(); !slices.Equal(held, []string{"x"}) {
		t.Fatalf("a reading of none held took back what was said: %v", held)
	}
	if !g.gain([]string{"y", "x"}) {
		t.Fatal("a second image held is not a gain")
	}
	if held, _ := g.get(); !slices.Equal(held, []string{"x", "y"}) || g.missing([]string{"y", "x"}) {
		t.Fatalf("held %v; want both, sorted, and none missing", held)
	}
}
