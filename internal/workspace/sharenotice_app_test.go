package workspace

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// THE APP SAYS THE SHARE NOTICE WORD FOR WORD (ADR-051, #519): the owner acknowledges it in the app before
// a collaborator share, so its text there is ShareNotice's, read from the app's source.
func TestTheAppSaysTheShareNoticeWordForWord(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("../../app/src/workspaces/sharenotice.ts")
	if err != nil {
		t.Fatal(err)
	}

	// The constant is a concatenation of double-quoted string literals after `shareNotice =`, the last
	// thing the file declares; a semicolon inside a literal is the notice's own.
	body := string(src)
	at := strings.Index(body, "export const shareNotice =")
	if at < 0 {
		t.Fatal("the app's source declares no shareNotice")
	}
	body = body[at:]

	var said strings.Builder
	for _, lit := range regexp.MustCompile(`"(?:[^"\\]|\\.)*"`).FindAllString(body, -1) {
		s, err := strconv.Unquote(lit)
		if err != nil {
			t.Fatalf("%s: %v", lit, err)
		}
		said.WriteString(s)
	}

	if said.String() != ShareNotice {
		t.Errorf("the app says\n%q\nand the API\n%q", said.String(), ShareNotice)
	}
}
