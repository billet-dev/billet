package ws

import (
	"bytes"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/api/apiwire"
)

// A GUEST'S HOLDER NAMES REACH A TERMINAL ESCAPED WHERE THEY CARRY A BIDIRECTIONAL CONTROL (#1686),
// and as they are otherwise: a right-to-left override never reorders the line it is printed on.
func TestAHoldersBidirectionalControlIsEscapedOnTheTerminal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	printHolders(&out, "ended", &apiwire.WorkspaceHolders{Named: []apiwire.WorkspaceHolder{
		{PID: 42, User: "runner\u2066", Command: "sleep", Path: "/var/lib/billet/home/my notes"},
		{PID: 43, User: "runner", Command: "bash", Path: "/var/lib/billet/home"},
	}})

	got := out.String()
	if strings.ContainsAny(got, "\u202e\u2066\u2067\u2068\u2069\u200e\u200f") {
		t.Fatalf("a bidirectional control reached the terminal raw:\n%q", got)
	}

	for _, want := range []string{"\"runner\\u2066\"", "/var/lib/billet/home/my notes",
		"pid 43, runner, bash, /var/lib/billet/home"} {
		if !strings.Contains(got, want) {
			t.Errorf("the holders printed\n%s\nwant %s in it", got, want)
		}
	}
}
