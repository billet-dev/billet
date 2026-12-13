package guestbrowser

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// AN ENGINE'S START WRITES ITS LIST INTO CHROME'S POLICY (#1031): the launch's own install, not
// policyFor's alone, and a list that is not one is refused before anything is written.
func TestAStartsListIsWrittenIntoItsPolicy(t *testing.T) {
	e, marker, _ := testEngine(t)

	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	digest, err := FontDigest([]string{})
	if err != nil {
		t.Fatal(err)
	}

	id := validIdentity()
	id.Fonts = digest

	if _, err := e.Start(t.Context(), id, false, []string{"*"}, false, nil); !errors.Is(err, ErrRequestInvalid) {
		t.Errorf("a start held to a star = %v, want refused", err)
	}

	if entries, err := os.ReadDir(e.cfg.PolicyDir); err != nil || len(entries) != 0 {
		t.Fatalf("a refused list installed a policy: %v, %v", entries, err)
	}

	// WHATEVER BECOMES OF THE LAUNCH AFTER IT (its browser here is a tripwire), its policy is written.
	_, startErr := e.Start(t.Context(), id, false, []string{"www.amazon.com", "amazon.com"}, false, nil)

	got, err := os.ReadFile(filepath.Join(e.cfg.PolicyDir, policyFile))
	if err != nil {
		t.Fatalf("no policy after a start held to a list (it answered %v): %v", startErr, err)
	}

	want, _, err := policyFor([]string{"www.amazon.com", "amazon.com"})
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		t.Errorf("the start wrote %s, want its list's policy %s", got, want)
	}
}
