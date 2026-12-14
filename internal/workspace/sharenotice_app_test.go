package workspace

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// THE APP SAYS THE SHARE NOTICE WORD FOR WORD (ADR-051, #519): the owner acknowledges it in the app before
// a collaborator share, so its text there, one JSON string the app imports, is ShareNotice's, decoded
// strictly: one object holding the notice and nothing else.
func TestTheAppSaysTheShareNoticeWordForWord(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("../../app/src/workspaces/sharenotice.json")
	if err != nil {
		t.Fatal(err)
	}

	var said struct {
		Notice string `json:"notice"`
	}
	dec := json.NewDecoder(bytes.NewReader(src))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&said); err != nil || dec.More() {
		t.Fatalf("the app's notice is not one object holding the notice alone: %v", err)
	}

	if said.Notice != ShareNotice {
		t.Errorf("the app says\n%q\nand the API\n%q", said.Notice, ShareNotice)
	}
}
