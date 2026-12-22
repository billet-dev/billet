package guest

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/microvmbridge"
)

// prefetchEngine is an engine whose Chrome starts and stops, and answers passkeys as it is told.
type prefetchEngine struct {
	passkeys guestbrowser.PasskeyAnswer
	err      error
	// asked is each operation and the launch it named, in order.
	asked []string
}

const prefetchLaunch = "0123456789abcdef0123456789abcdef"

func (e *prefetchEngine) Start(_ context.Context, id guestbrowser.Identity, _ bool, _ []string, _ bool, _ io.Reader,
) (guestbrowser.Started, error) {
	e.asked = append(e.asked, "start")

	id.Chrome = "160.0.1.2"
	id.UserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/160.0.0.0 Safari/537.36"
	id.CPUs, id.DeviceMemory = 4, 8
	id.WebGLRenderer = "ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device), SwiftShader driver)"
	id.Fonts = "sha256:" + strings.Repeat("ab", 32)

	return guestbrowser.Started{Product: "Chrome/160.0.1.2", Launch: prefetchLaunch, Identity: id}, nil
}

func (e *prefetchEngine) Stop(_ context.Context, launch string, _ bool) (*guestbrowser.Saved, error) {
	e.asked = append(e.asked, "stop "+launch)

	return nil, nil
}

func (e *prefetchEngine) Passkeys(_ context.Context, launch string) (guestbrowser.PasskeyAnswer, error) {
	e.asked = append(e.asked, "passkeys "+launch)

	return e.passkeys, e.err
}

func (e *prefetchEngine) Status() guestbrowser.Report { return guestbrowser.Report{} }

func (e *prefetchEngine) Probe(context.Context, string, guestbrowser.Probe) (guestbrowser.ProbeAnswer, error) {
	return guestbrowser.ProbeAnswer{}, guestbrowser.ErrNotRunning
}

func (e *prefetchEngine) Hosts(context.Context, string) (guestbrowser.RecordedHosts, error) {
	return guestbrowser.RecordedHosts{}, guestbrowser.ErrNotRunning
}

func (e *prefetchEngine) LaunchMode() guestbrowser.LaunchMode { return guestbrowser.LaunchesInLeaves }

// AN IMAGE'S VALIDATION PASSES ONLY A CHROME PROVED TO REFUSE PASSKEYS (#2452): one that does not, and
// one that could not be asked, each fail it, saying which and the Chrome, and each is stopped.
func TestAnImagesValidationPassesOnlyAChromeThatRefusesPasskeys(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		engine prefetchEngine
		want   string
	}{
		"refused":           {engine: prefetchEngine{passkeys: guestbrowser.PasskeysRefused}},
		"not refused":       {prefetchEngine{passkeys: guestbrowser.PasskeysNotRefused}, "Chrome/160.0.1.2 does not refuse"},
		"could not be read": {prefetchEngine{err: errors.New("no page")}, "could not tell whether"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A SHORT PATH, since a socket's is bounded.
			sockets, err := os.MkdirTemp("", "pf") //nolint:usetesting // a test's own directory names the test, past a socket path's bound
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() { _ = os.RemoveAll(sockets) })

			l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix",
				filepath.Join(sockets, string(microvmbridge.StreamControl)))
			if err != nil {
				t.Fatal(err)
			}

			engine, served := tc.engine, make(chan struct{})
			ctx, cancel := context.WithCancel(t.Context())

			go func() {
				defer close(served)

				_ = guestbrowser.ServeControl(ctx, l, &engine, slog.New(slog.DiscardHandler)) //nolint:errcheck // it ends with the test
			}()

			err = (&microvmSession{layout: microvmLayout{Sockets: sockets}}).prefetch(t.Context())

			cancel()
			<-served

			switch {
			case tc.want == "" && err != nil:
				t.Errorf("the validation failed: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("the validation answered %v, want it to say %q", err, tc.want)
			}

			if want := []string{"start", "passkeys " + prefetchLaunch, "stop " + prefetchLaunch}; !slices.Equal(engine.asked, want) {
				t.Errorf("the engine was asked %q, want %q", engine.asked, want)
			}
		})
	}
}
