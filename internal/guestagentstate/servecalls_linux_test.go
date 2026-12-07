//go:build linux

package guestagentstate

import (
	"os"
	"strings"
	"testing"
)

// SERVE ASKS fromHost OF EVERY CONNECTION AND CLOSES ONE IT REFUSES BEFORE ANY REPLY:
// fromHost is tested on its own, and its one caller, the loop ServeWith runs and Serve
// calls (#1588), is held to it here, where a unit test cannot reach a vsock peer.
func TestServeRefusesAnyoneButTheHostBeforeItReplies(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("serve_linux.go")
	if err != nil {
		t.Fatal(err)
	}

	_, serve, found := strings.Cut(string(raw), "\nfunc Serve(")
	if !found {
		t.Fatal("serve_linux.go has no Serve")
	}

	if serve, _, _ = strings.Cut(serve, "\n}\n"); !strings.Contains(serve, "return ServeWith(ctx, listener, ") {
		t.Fatalf("Serve does not serve through ServeWith:\n%s", serve)
	}

	_, body, found := strings.Cut(string(raw), "\nfunc ServeWith(")
	if !found {
		t.Fatal("serve_linux.go has no ServeWith")
	}

	body, _, _ = strings.Cut(body, "\n}\n")

	refused, reply := strings.Index(body, "if !fromHost(peer) {"), strings.Index(body, "ReplyWith(ctx, stream, readers)")
	if refused < 0 || reply < 0 || refused > reply {
		t.Fatalf("Serve does not refuse a peer that is not the host before it replies (%d, %d)", refused, reply)
	}

	if branch := body[refused:reply]; !strings.Contains(branch, "unix.Close(conn)") ||
		!strings.Contains(branch, "continue") {
		t.Errorf("Serve's refusal of a peer that is not the host does not close it and go on:\n%s", branch)
	}
}
