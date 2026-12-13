package guest

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// --FRESH-BOOT SERVES A FRESH ENGINE, with the image's paths and its own account, and goes with none
// of a MicroVM's flags: a fresh engine started with one serves nothing.
func TestAFreshContainersEngineIsStartedWhole(t *testing.T) {
	var served []guestbrowser.Config

	serveFreshEngine = func(_ context.Context, cfg guestbrowser.Config) error {
		served = append(served, cfg)

		return nil
	}

	t.Cleanup(func() { serveFreshEngine = guestbrowser.ServeFresh })

	run := func(args ...string) error {
		var out bytes.Buffer

		env := cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Getenv: func(string) string { return "" }}

		return browser(t.Context(), env, args)
	}

	if err := run("serve", "--fresh-boot"); err != nil {
		t.Fatalf("--fresh-boot: %v", err)
	}

	if len(served) != 1 || served[0].Chrome != defaultBrowserChrome || served[0].Xvfb != defaultBrowserXvfb ||
		served[0].User != defaultBrowserUser || served[0].State != defaultBrowserState || served[0].Launches != "" ||
		served[0].Log == nil {
		t.Fatalf("--fresh-boot served %+v, want one fresh engine on the image's paths", served)
	}

	// ITS LOG IS THE COMMAND'S STANDARD ERROR.
	var said bytes.Buffer

	env := cli.Env{Stdin: strings.NewReader(""), Stdout: &said, Stderr: &said, Getenv: func(string) string { return "" }}
	if err := browser(t.Context(), env, []string{"serve", "--fresh-boot"}); err != nil {
		t.Fatal(err)
	}

	served[len(served)-1].Log.Info("the engine's word")

	if !strings.Contains(said.String(), "the engine's word") {
		t.Errorf("the engine's log went elsewhere than the command's standard error: %q", said.String())
	}

	served = served[:1]

	if err := run("serve", "--fresh-boot", "--proxy", "http://172.18.0.1:8412"); err != nil ||
		served[len(served)-1].Proxy != "http://172.18.0.1:8412" {
		t.Errorf("--fresh-boot --proxy served %+v, %v; want the engine given its proxy", served[len(served)-1], err)
	}

	for _, bad := range []string{"172.18.0.1:8412", "http://gateway:8412", "https://172.18.0.1:8412", "http://172.18.0.1:0",
		"http://172.18.0.1"} {
		if err := run("serve", "--fresh-boot", "--proxy", bad); !errors.Is(err, errFreshFlags) {
			t.Errorf("--proxy %s: %v, want refused", bad, err)
		}
	}

	if err := run("serve", "--proxy", "http://172.18.0.1:8412"); !errors.Is(err, errFreshFlags) {
		t.Errorf("--proxy without --fresh-boot: %v, want refused", err)
	}

	served = served[:1]

	for _, flag := range [][]string{
		{"--microvm"}, {"--narrowed"}, {"--launches", "/sys/fs/cgroup/x"}, {"--browser-dir", "/var/lib/x"},
		{"--devtools-port", "1"}, {"--egress-port", "1"}, {"--egress-socket", "/run/x"}, {"--microvm=false"},
	} {
		if err := run(append([]string{"serve", "--fresh-boot"}, flag...)...); !errors.Is(err, errFreshFlags) {
			t.Errorf("--fresh-boot %q: %v, want errFreshFlags", flag, err)
		}
	}

	if len(served) != 1 {
		t.Errorf("a refused fresh engine was served: %d served", len(served))
	}
}
