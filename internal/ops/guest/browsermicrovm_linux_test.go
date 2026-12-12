package guest

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/cli"
)

func wordPipe(t *testing.T, word string) *os.File {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = r.Close() })

	if _, err := w.WriteString(word); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return r
}

// THE AGENT'S START WORD IS ONE OF THE TWO IT WRITES, whole, and nothing else: an engine
// started otherwise serves nothing, and its refusal quotes nothing it read.
func TestTheAgentsStartWordIsOneItWrites(t *testing.T) {
	t.Parallel()

	digest := strings.Repeat("ab", 32)

	// EACH AS WHAT IT IS: a validation's word alone asks a validation's longer first start.
	for ok, validating := range map[string]bool{"session " + digest + "\n": false, "validate\n": true} {
		if got, err := readStartWord(dupFD(t, wordPipe(t, ok))); err != nil || got != validating {
			t.Errorf("%q: a validation %t, %v; want %t", ok, got, err, validating)
		}
	}

	for why, word := range map[string]string{
		"nothing":                  "",
		"no newline":               "validate",
		"a digest too short":       "session " + digest[:62] + "\n",
		"a digest in capitals":     "session " + strings.ToUpper(digest) + "\n",
		"another word":             "serve\n",
		"something after it":       "validate\nvalidate\n",
		"past its bound":           "validate\n" + strings.Repeat("x", maxStartWord),
		"a secret-looking mistake": "session " + digest + " extra\n",
	} {
		_, err := readStartWord(dupFD(t, wordPipe(t, word)))
		if !errors.Is(err, errNoStartWord) {
			t.Errorf("%s: %v, want errNoStartWord", why, err)

			continue
		}

		if strings.Contains(err.Error(), "ab") || strings.Contains(err.Error(), "serve\n") {
			t.Errorf("%s: the refusal %q quotes what it read", why, err)
		}
	}

	// A DESCRIPTOR THAT IS NO PIPE, a file holding the very word, is refused unread.
	file := filepath.Join(t.TempDir(), "word")
	if err := os.WriteFile(file, []byte("validate\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if _, err := readStartWord(dupFD(t, f)); !errors.Is(err, errNoStartWord) || !strings.Contains(err.Error(), "no pipe") {
		t.Errorf("a file for a pipe: %v, want errNoStartWord", err)
	}
}

// --NARROWED AND --LAUNCHES GO WITH --MICROVM, which names --launches: a narrowed stage or a
// MicroVM's engine started any other way serves nothing.
func TestAMicroVMsEngineIsStartedWhole(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"serve", "--narrowed"},
		{"serve", "--microvm"},
		{"serve", "--narrowed", "--launches", "/sys/fs/cgroup/x"},
	} {
		var out bytes.Buffer

		env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}
		if err := browser(t.Context(), env, args); err == nil {
			t.Errorf("%q was served", args)
		}
	}
}

// handOver is a listener of network's at a descriptor of its own, as the agent would hand it: a
// duplicate that handedListeners owns and closes, so no descriptor of this test's is closed twice
// (and a number another test reuses closed under it).
func handOver(t *testing.T, network string) uintptr {
	t.Helper()

	addr := "127.0.0.1:0"
	if network == "unix" {
		addr = filepath.Join(t.TempDir(), "l")
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), network, addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() })

	fl, ok := l.(interface{ File() (*os.File, error) })
	if !ok {
		t.Fatalf("a %s listener is a %T", network, l)
	}

	f, err := fl.File()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	return dupFD(t, f)
}

// dupFD is a duplicate of f's descriptor, the caller's to close.
func dupFD(t *testing.T, f *os.File) uintptr {
	t.Helper()

	d, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	return uintptr(d)
}

// THE ENGINE SERVES ONLY ON UNIX LISTENERS: four are taken, and a TCP listener in any place is
// refused, as is a descriptor that is no listener at all.
func TestTheEngineServesOnlyOnHandedUnixListeners(t *testing.T) {
	t.Parallel()

	var ok [4]uintptr
	for i := range ok {
		ok[i] = handOver(t, "unix")
	}

	ls, err := handedListeners(ok)
	if err != nil {
		t.Fatalf("four Unix listeners: %v", err)
	}

	for _, l := range []net.Listener{ls.Control, ls.CDP, ls.View, ls.Input} {
		_ = l.Close()
	}

	tcp := [4]uintptr{handOver(t, "unix"), handOver(t, "unix"), handOver(t, "tcp"), handOver(t, "unix")}
	if _, err := handedListeners(tcp); err == nil || !strings.Contains(err.Error(), "not a Unix listener") {
		t.Errorf("a TCP listener among them: %v", err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })

	pipe := [4]uintptr{handOver(t, "unix"), dupFD(t, r), handOver(t, "unix"), handOver(t, "unix")}
	if _, err := handedListeners(pipe); err == nil || !strings.Contains(err.Error(), "no socket") {
		t.Errorf("a pipe among them: %v", err)
	}

	// A UNIX SOCKET OF ANOTHER KIND, and one that does not listen.
	gram, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "unixgram", filepath.Join(t.TempDir(), "g"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = gram.Close() })

	gc, isUnix := gram.(*net.UnixConn)
	if !isUnix {
		t.Fatalf("a unixgram socket is a %T", gram)
	}

	gf, err := gc.File()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = gf.Close() })

	if _, err := handedListeners([4]uintptr{dupFD(t, gf), handOver(t, "unix"), handOver(t, "unix"), handOver(t, "unix")}); err == nil ||
		!strings.Contains(err.Error(), fmt.Sprintf("type %d", unix.SOCK_DGRAM)) {
		t.Errorf("a datagram socket among them: %v", err)
	}

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = unix.Close(pair[1]) })

	if _, err := handedListeners([4]uintptr{handOver(t, "unix"), handOver(t, "unix"), handOver(t, "unix"), uintptr(pair[0])}); err == nil ||
		!strings.Contains(err.Error(), "does not listen") {
		t.Errorf("a socket that does not listen among them: %v", err)
	}
}
