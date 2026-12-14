package workspace

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// THE APP SAYS THE SHARE NOTICE WORD FOR WORD (ADR-051, #519): the owner acknowledges it in the app before
// a collaborator share, so its text there, one JSON string the app imports, is ShareNotice's: one string
// and nothing after it.
func TestTheAppSaysTheShareNoticeWordForWord(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("../../app/src/workspaces/sharenotice.json")
	if err != nil {
		t.Fatal(err)
	}

	var said string
	dec := json.NewDecoder(bytes.NewReader(src))
	if err := dec.Decode(&said); err != nil || dec.More() {
		t.Fatalf("the app's notice is not one JSON string alone: %v", err)
	}

	if said != ShareNotice {
		t.Errorf("the app says\n%q\nand the API\n%q", said, ShareNotice)
	}
}
