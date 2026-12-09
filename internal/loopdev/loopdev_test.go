package loopdev

import "testing"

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
