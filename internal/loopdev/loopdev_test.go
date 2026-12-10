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

// A LOOP IS LET GO ONLY WHILE ITS STATUS IS WHAT ITS CALLER PROVED (#1837, #1845): one over another
// device, over nothing, or whose status could not be read is never cleared; a loop over a regular
// file is never over a device, not even `0:0`, and is let go by its file's device and inode alone;
// and a clear the kernel refused is an error, never a loop let go.
func TestALoopIsLetGoOnlyWhileItsStatusIsWhatWasProved(t *testing.T) {
	t.Parallel()

	unread := errors.New("fixture: status unread")
	refused := errors.New("fixture: clear refused")
	dm7, dm8 := uint64(252<<8|7), uint64(252<<8|8)
	file := Status{Device: 66305, Inode: 15508419}

	for _, c := range []struct {
		name     string
		status   Status
		bound    bool
		readErr  error
		clearErr error
		match    func(Status) bool
		cleared  bool
		detached bool
		err      error
	}{
		{name: "over the device", status: Status{RDevice: dm7}, bound: true, match: overDevice("252:7"),
			cleared: true, detached: true},
		{name: "over another device", status: Status{RDevice: dm8}, bound: true, match: overDevice("252:7")},
		{name: "over a regular file", status: file, bound: true, match: overDevice("252:7")},
		{name: "over a regular file, asked of 0:0", status: file, bound: true, match: overDevice(NoBacking)},
		{name: "over nothing", bound: false, match: overDevice("252:7")},
		// BOUND TO NOTHING IS NEVER MATCHED, whatever the read carried beside it.
		{name: "over nothing, a status beside it", status: Status{RDevice: dm7}, bound: false, match: overDevice("252:7")},
		{name: "unread", readErr: unread, match: overDevice("252:7"), err: unread},
		{name: "refused", status: Status{RDevice: dm7}, bound: true, clearErr: refused, match: overDevice("252:7"),
			cleared: true, err: refused},
		{name: "over the file", status: file, bound: true,
			match: func(s Status) bool { return s.IsFile(66305, 15508419) }, cleared: true, detached: true},
		{name: "over another file", status: file, bound: true,
			match: func(s Status) bool { return s.IsFile(66305, 15508420) }},
		{name: "over a device whose numbers read as the file's", status: Status{RDevice: dm7, Device: 66305,
			Inode: 15508419}, bound: true, match: func(s Status) bool { return s.IsFile(66305, 15508419) }},
	} {
		cleared := false
		detached, err := detachOn(func() (Status, bool, error) { return c.status, c.bound, c.readErr },
			func() error { cleared = true; return c.clearErr }, c.match)

		if cleared != c.cleared || detached != c.detached || !errors.Is(err, c.err) || (c.err == nil) != (err == nil) {
			t.Errorf("%s: cleared %t, answered %t, %v; want cleared %t, answered %t, %v", c.name, cleared, detached,
				err, c.cleared, c.detached, c.err)
		}
	}
}
