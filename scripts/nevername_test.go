package scripts_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// neverNamed are the words the reference deployment is known by (its business, its domains and
// its GitHub organization), base64-encoded so that this file does not name it either. Matched
// case-insensitively anywhere in a tracked file.
var neverNamed = []string{
	"U3BlbmRpZnk=",                 // the business
	"U3BlbmRpZnktTW9uZXk=",         // its GitHub organization
	"c3BlbmRpZnkubW9uZXk=",         // its web and mail domain
	"c3BlbmRpZnkuaW8=",             // and its others
	"c3BlbmRpZnkuYXBw",             //
	"c3BlbmRpZnltYWMuYXBw",         //
	"c3BlbmRpZnkuY29t",             //
	"c3BlbmRpZnkuYmlsbGV0LnJ1bg==", // its workspaces' previews
}

// THE REFERENCE DEPLOYMENT IS NEVER NAMED IN THIS REPOSITORY: not its business, its domains nor
// its GitHub organization, in any tracked file; it is "the reference deployment". A file that
// names it fails here by its path, and the word is never printed.
func TestTheReferenceDeploymentIsNeverNamed(t *testing.T) {
	t.Parallel()

	if len(neverNamed) == 0 {
		t.Fatal("no word is held: the test would pass whatever the tree held")
	}

	words := make([][]byte, 0, len(neverNamed))
	for i, encoded := range neverNamed {
		word, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(word) < 4 {
			t.Fatalf("word %d is not a base64 word of four letters or more", i)
		}

		words = append(words, bytes.ToLower(word))
	}

	root := filepath.Join("..")
	tracked := trackedFiles(t, root)

	if len(tracked) < 1000 {
		t.Fatalf("read %d tracked files; the walk no longer sees the repository", len(tracked))
	}

	var named []string

	for name := range tracked {
		path := filepath.Join(root, filepath.FromSlash(name))

		// A LINK IS READ AS ITS TARGET, which is tracked and read itself.
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("examine %s: %v", name, err)
		}

		if !info.Mode().IsRegular() {
			continue
		}

		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}

		lower := bytes.ToLower(body)
		if slices.ContainsFunc(words, func(w []byte) bool { return bytes.Contains(lower, w) }) {
			named = append(named, name)
		}
	}

	slices.Sort(named)

	for _, name := range named {
		t.Errorf("%s names the reference deployment; call it \"the reference deployment\"", name)
	}
}
