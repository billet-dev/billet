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
	// stopErr is how a stop fails, and gone is called as the engine is asked about passkeys.
	stopErr error
	gone    func()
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

	return nil, e.stopErr
}

func (e *prefetchEngine) Passkeys(_ context.Context, launch string) (guestbrowser.PasskeyAnswer, error) {
	e.asked = append(e.asked, "passkeys "+launch)

	if e.gone != nil {
		e.gone()
	}

	return e.passkeys, e.err
}

func (e *prefetchEngine) Status() guestbrowser.Report { return guestbrowser.Report{} }

func (e *prefetchEngine) Probe(context.Context, string, guestbrowser.Probe) (guestbrowser.ProbeAnswer, error) {
	return guestbrowser.ProbeAnswer{}, guestbrowser.ErrNotRunning
}

func (e *prefetchEngine) Hosts(context.Context, string) (guestbrowser.RecordedHosts, error) {
	return guestbrowser.RecordedHosts{}, guestbrowser.ErrNotRunning
}

func (e *prefetchEngine) Steps(string) (guestbrowser.StartSteps, error) {
	return guestbrowser.StartSteps{}, guestbrowser.ErrNotRunning
}

func (e *prefetchEngine) LaunchMode() guestbrowser.LaunchMode { return guestbrowser.LaunchesInLeaves }

// AN IMAGE'S VALIDATION PASSES ONLY A CHROME PROVED TO REFUSE PASSKEYS (#2452): one that does not, and
// one that could not be asked, each fail it, saying which and the Chrome, and each is stopped.
func TestAnImagesValidationPassesOnlyAChromeThatRefusesPasskeys(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		engine prefetchEngine
		want   string
		// leaves says the engine takes no more connections once asked about passkeys, and also what
		// else is said.
		leaves bool
		also   string
	}{
		"refused":           {engine: prefetchEngine{passkeys: guestbrowser.PasskeysRefused}},
		"not refused":       {engine: prefetchEngine{passkeys: guestbrowser.PasskeysNotRefused}, want: "Chrome/160.0.1.2 does not refuse"},
		"could not be read": {engine: prefetchEngine{err: errors.New("no page")}, want: "could not tell whether"},
		// WHY THE IMAGE FAILS IS NOT LOST to a stop that failed after it.
		"not refused, and not stopped": {
			engine: prefetchEngine{passkeys: guestbrowser.PasskeysNotRefused, stopErr: errors.New("stuck")},
			want:   "does not refuse", also: "stop the validation's Chrome",
		},
		"not refused, and gone": {
			engine: prefetchEngine{passkeys: guestbrowser.PasskeysNotRefused},
			want:   "does not refuse", also: "reach the engine to stop", leaves: true,
		},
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
			if tc.leaves {
				engine.gone = func() { _ = os.Remove(filepath.Join(sockets, string(microvmbridge.StreamControl))) }
			}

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
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.also)):
				t.Errorf("the validation answered %v, want it to say %q and %q", err, tc.want, tc.also)
			}

			want := []string{"start", "passkeys " + prefetchLaunch}
			if !tc.leaves {
				want = append(want, "stop "+prefetchLaunch)
			}

			if !slices.Equal(engine.asked, want) {
				t.Errorf("the engine was asked %q, want %q", engine.asked, want)
			}
		})
	}
}

func TestAnEngineThatCannotBeReachedIsNotAskedAboutPasskeys(t *testing.T) {
	t.Parallel()

	away := errors.New("away")

	err := (&microvmSession{}).passkeysRefused(t.Context(), func() (net.Conn, error) { return nil, away }, guestbrowser.Started{})
	if !errors.Is(err, away) || !strings.Contains(err.Error(), "ask about passkeys") {
		t.Errorf("an engine that cannot be reached answered %v", err)
	}
}
