package loopdev

import (
	"errors"
	"testing"
)

// THE KERNEL'S DEVICE NUMBER, READ BACK: new_encode_dev's major in bits 8 to 19 and minor in
// bits 0 to 7 and 20 up; a regular file's backing has none.
func TestADeviceNumberIsReadBackAsTheKernelEncodesIt(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		dev  uint64
		want string
	}{
		{0xFC01, "252:1"},
		{(300 & 0xff) | (252 << 8) | ((300 &^ 0xff) << 12), "252:300"},
		{(7 << 8) | 6, "7:6"},
		{0, NoBacking},
	} {
		if got := decodeDev(c.dev); got != c.want {
			t.Errorf("decodeDev(%#x) = %q, want %q", c.dev, got, c.want)
		}
	}
}

// A LOOP IS LET GO ONLY WHILE ITS STATUS NAMES IT OVER THE DEVICE ASKED OF (#1837): one over
// another device, over nothing, or whose status could not be read is never cleared, and a clear
// the kernel refused is an error, never a loop let go.
func TestALoopIsLetGoOnlyWhileItsStatusNamesTheDevice(t *testing.T) {
	t.Parallel()

	unread := errors.New("fixture: status unread")
	refused := errors.New("fixture: clear refused")

	for _, c := range []struct {
		name     string
		backing  string
		bound    bool
		readErr  error
		clearErr error
		cleared  bool
		detached bool
		err      error
	}{
		{name: "over the device", backing: "252:7", bound: true, cleared: true, detached: true},
		{name: "over another device", backing: "252:8", bound: true},
		{name: "over a regular file", backing: NoBacking, bound: true},
		{name: "over nothing", bound: false},
		{name: "unread", readErr: unread, err: unread},
		{name: "refused", backing: "252:7", bound: true, clearErr: refused, cleared: true, err: refused},
	} {
		cleared := false
		detached, err := detachOn(func() (string, bool, error) { return c.backing, c.bound, c.readErr },
			func() error { cleared = true; return c.clearErr }, "252:7")

		if cleared != c.cleared || detached != c.detached || !errors.Is(err, c.err) || (c.err == nil) != (err == nil) {
			t.Errorf("%s: cleared %t, answered %t, %v; want cleared %t, answered %t, %v", c.name, cleared, detached,
				err, c.cleared, c.detached, c.err)
		}
	}
}
