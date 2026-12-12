package guest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/guestmicrovm"
)

// inMicroVMImageEnv, set, says this test binary runs inside a built MicroVM browser image, as root
// in a privileged container of its own (internal/microvmimage's real test starts it there).
const inMicroVMImageEnv = "BILLET_TEST_IN_MICROVM_IMAGE"

// A MICROVM IMAGE'S VALIDATION STARTS ITS REAL CHROME ONCE AND LEAVES NOTHING OF IT: inside the
// built image, the session over the image's own layout, its billet, its accounts, its Chrome and
// its Xvfb validates: the engine started for a validation, a launch of Chrome with the default
// identity learned and stopped, then the session ended whole, its subtree removed and the
// browser's directory emptied. The kernel's log setting is a file of the test's own, since a
// privileged container's /proc/sys is its host's.
func TestTheImagesSessionValidatesRealChrome(t *testing.T) {
	if os.Getenv(inMicroVMImageEnv) == "" {
		t.Skipf("run inside a built MicroVM image, as internal/microvmimage's real test does (%s)", inMicroVMImageEnv)
	}

	layout := defaultMicroVMLayout
	layout.DmesgRestrict = filepath.Join(t.TempDir(), "dmesg_restrict")

	if err := os.WriteFile(layout.DmesgRestrict, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	limits, err := agentLimits("/proc/meminfo")
	if err != nil {
		t.Fatal(err)
	}

	bridge, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	engineLog, err := os.CreateTemp(t.TempDir(), "engine")
	if err != nil {
		t.Fatal(err)
	}

	s, err := newMicroVMSession(layout, "/usr/libexec/billet/billet", limits, bridge, engineLog,
		slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		t.Fatal(err)
	}

	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	began := time.Now()

	if err := s.Validate(ctx, guestmicrovm.Validation{MachineID: hex.EncodeToString(id)}); err != nil {
		log, _ := os.ReadFile(engineLog.Name()) //nolint:errcheck // what could be read
		t.Fatalf("the image's validation: %v\nthe engine said:\n%s", err, log)
	}

	t.Logf("the validation took %s", time.Since(began).Round(time.Millisecond))

	if entries, err := os.ReadDir(layout.BrowserDir); err != nil || len(entries) != 0 {
		t.Errorf("the browser's directory after the validation: %d entries, %v", len(entries), err)
	}

	if _, err := os.Stat(filepath.Join(layout.CgroupMount, layout.Subtree)); !os.IsNotExist(err) {
		t.Errorf("the engine's subtree after the validation: %v", err)
	}
}
