package guest

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/goldenspec"
)

// DOCKERD KEEPS ITS CONTAINERS ACROSS ITS RESTART, AND KEEPS WHAT THE IMAGE CONFIGURED (#518):
// live-restore is merged into the configuration, every other key kept, and one that cannot be
// read is refused, never replaced.
func TestLiveRestoreIsMergedIntoDockerdsConfiguration(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "daemon.json")
	if err := os.WriteFile(path, []byte(`{"storage-driver":"overlay2","dns":["172.17.0.1"],`+
		`"max-size":9007199254740993}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := liveRestore(path); err != nil {
		t.Fatalf("liveRestore: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	if got["live-restore"] != true || got["storage-driver"] != "overlay2" || got["dns"] == nil {
		t.Errorf("dockerd's configuration is %v, want live-restore beside every key it had", got)
	}

	// A NUMBER AS WRITTEN, never rounded through a float.
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Errorf("dockerd's configuration lost a number's digits: %s", raw)
	}

	absent := filepath.Join(t.TempDir(), "daemon.json")
	if err := liveRestore(absent); err != nil {
		t.Errorf("no configuration: liveRestore = %v, want one written", err)
	}

	for name, body := range map[string]string{
		"cut short":       `{"storage-driver":`,
		"null":            `null`,
		"an array":        `[]`,
		"two objects":     `{} {}`,
		"a stray brace":   `{"storage-driver":"overlay2"}}`,
		"a stray bracket": `{}]`,
		"empty":           ``,
		"blank":           " \n",
	} {
		broken := filepath.Join(t.TempDir(), "daemon.json")
		if err := os.WriteFile(broken, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := liveRestore(broken); err == nil {
			t.Errorf("%s: a configuration that is not one object was replaced", name)
		}

		if raw, err := os.ReadFile(broken); err != nil || string(raw) != body {
			t.Errorf("%s: the configuration now reads %q, %v, want it untouched", name, raw, err)
		}
	}

	// A CONFIGURATION THAT IS NO REGULAR FILE is never read, nor waited on.
	fifo := filepath.Join(t.TempDir(), "daemon.json")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := liveRestore(fifo); err == nil {
		t.Error("a configuration that is a FIFO was read")
	}
}

// A HEALTH CHECK REACHES THE GUEST'S LOOPBACK ALONE (#518): an http check is asked of
// 127.0.0.1 at its port and path, whatever host it named, passes on 2xx or 3xx, follows no
// redirect, and fails on anything else; a tcp check passes on a connection accepted.
func TestAHealthCheckReachesTheGuestsLoopbackAlone(t *testing.T) {
	t.Parallel()

	var redirected bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusNoContent)
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/elsewhere":
			redirected = true
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for url, want := range map[string]bool{
		"http://localhost:" + port + "/ok":    true,
		"http://127.0.0.1:" + port + "/moved": true,
		"http://127.0.0.1:" + port + "/fails": false,
		"http://127.0.0.1:1/ok":               false,
		// HELD TO THE DECLARATION'S GRAMMAR, whoever asks: a host off the loopback, or a
		// query, is never asked of it, though the loopback would answer it.
		"http://example.com:" + port + "/ok":   false,
		"http://127.0.0.1:" + port + "/ok?x=1": false,
	} {
		if got := probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthHTTP, URL: url}); got != want {
			t.Errorf("probe of %s = %t, want %t", url, got, want)
		}
	}

	if redirected {
		t.Error("a redirect was followed")
	}

	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}

	if !probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthTCP, Port: uint16(n)}) {
		t.Error("a tcp check on a listening port failed")
	}

	if probeLoopback(t.Context(), goldenspec.Health{Kind: goldenspec.HealthTCP, Port: 1}) {
		t.Error("a tcp check on a closed port passed")
	}

	for raw, want := range map[string][2]string{
		"http://localhost/healthz":      {"80", "/healthz"},
		"http://127.0.0.1:3000":         {"3000", "/"},
		"http://127.0.0.1:3000/a/b%20c": {"3000", "/a/b%20c"},
		"https://127.0.0.1/":            {"", ""},
	} {
		if port, path := loopbackTarget(raw); port != want[0] || path != want[1] {
			t.Errorf("loopbackTarget(%q) = %q %q, want %q %q", raw, port, path, want[0], want[1])
		}
	}
}

// A COMMAND THE STACK RUNS ENDS AT ITS BOUND, WHATEVER IT DOES (#518): one that ignores
// SIGTERM, with a child holding its standard output open, is killed with its whole group,
// and the build goes on within seconds of its bound.
func TestACommandTheStackRunsEndsAtItsBound(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	ran := make(chan error, 1)

	// THE PID WRITTEN BEFORE THE BOUND IS REACHED, renamed into place whole, so the bound
	// ends a command whose grandchild runs, however slowly the shell got there.
	go func() {
		_, err := runBounded(ctx, dir, nil, "/bin/sh", "-c",
			`trap "" TERM; sleep 300 & echo $! >grandchild.tmp && mv grandchild.tmp grandchild; wait`)
		ran <- err
	}()

	var raw []byte

	for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		var err error
		if raw, err = os.ReadFile(filepath.Join(dir, "grandchild")); err == nil {
			break
		}

		if time.Since(began) > 30*time.Second {
			t.Fatalf("the command never started its grandchild: %v", err)
		}
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}

	cancel()

	ended := time.Now()

	if err := <-ran; err == nil {
		t.Fatal("a command past its bound answered no error")
	}

	// AT ONCE, NOT AFTER THE WAIT'S OWN DELAY, which would end it without its group.
	if took := time.Since(ended); took > 3*time.Second {
		t.Errorf("a command past its bound held the build %s", took)
	}

	// AND ITS GROUP WITH IT: the child it started is gone too.
	gone := false

	for range 20 {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			gone = true

			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	if !gone {
		_ = syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // the test's own leftover

		t.Error("a command past its bound left the child it started running")
	}

	if out, err := runBounded(t.Context(), t.TempDir(), nil, "/bin/sh", "-c", "printf answered"); err != nil ||
		string(out) != "answered" {
		t.Errorf("a command within its bound answered %q, %v", out, err)
	}

	if _, err := runBounded(t.Context(), t.TempDir(), nil, "/bin/sh", "-c",
		`printf 'STDERR-MARKER' >&2; printf 'STDOUT-MARKER'; exit 3`); err == nil ||
		strings.Contains(err.Error(), "MARKER") {
		t.Errorf("a command that failed answered %v, want an error quoting nothing it wrote", err)
	}
}

// A WARM-UP RUNS AS A SERVICE OF ITS OWN, AND NOTHING IT STARTED OUTLIVES IT (#518): it is
// run by systemd-run as the workspace account, waited for, every process of its unit killed
// when its first ends, and the unit stopped and proved stopped whatever became of it; a unit
// that cannot be proved stopped is an error even beside a warm-up that succeeded.
func TestAWarmUpRunsAsAServiceOfItsOwn(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		state  string
		runErr error
		ok     bool
	}{
		"stopped":                     {state: "inactive\n", ok: true},
		"failed, and stopped":         {state: "failed\n", runErr: errors.New("exit status 2")},
		"still running":               {state: "active\n"},
		"stopping":                    {state: "deactivating\n"},
		"a state that cannot be read": {state: ""},
	} {
		var calls [][]string

		run := func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))

			switch {
			case name == "/usr/bin/systemd-run":
				return nil, c.runErr
			case len(args) > 0 && args[0] == "show" && c.state == "":
				return nil, errors.New("systemctl")
			case len(args) > 0 && args[0] == "show":
				return []byte(c.state), nil
			}

			return nil, nil
		}

		err := warmUp(t.Context(), run, []string{"make", "seed"}, "/work/acme/web", currentAccount(t),
			[]string{"BILLET_GOLDEN_BUILD=1"})
		if (err == nil) != c.ok {
			t.Errorf("%s: warmUp = %v, want ok %t", name, err, c.ok)
		}

		if len(calls) != 3 || calls[0][0] != "/usr/bin/systemd-run" ||
			!slices.Equal(calls[1][:2], []string{"/usr/bin/systemctl", "stop"}) {
			t.Fatalf("%s: the warm-up ran %q, want systemd-run, then its unit stopped and read", name, calls)
		}

		unit := ""

		for _, a := range calls[0] {
			if u, ok := strings.CutPrefix(a, "--unit="); ok {
				unit = u
			}
		}

		for _, want := range []string{"--wait", "--expand-environment=no", "--uid=" + currentAccount(t),
			"--working-directory=/work/acme/web",
			"--property=KillMode=control-group", "--setenv=BILLET_GOLDEN_BUILD=1", "--"} {
			if !slices.Contains(calls[0], want) {
				t.Errorf("%s: systemd-run was not given %q: %q", name, want, calls[0])
			}
		}

		if tail := calls[0][len(calls[0])-4:]; !slices.Equal(tail, []string{"/usr/bin/env", "--", "make", "seed"}) {
			t.Errorf("%s: the warm-up's command is %q, want env -- make seed", name, tail)
		}

		if unit == "" || calls[1][2] != unit || calls[2][len(calls[2])-1] != unit {
			t.Errorf("%s: the unit stopped and read is not the one run: %q", name, calls)
		}
	}
}

// currentAccount is this test's own account, which a warm-up may be run as.
func currentAccount(t *testing.T) string {
	t.Helper()

	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}

	return u.Username
}

// A DOCKERD THE BUILD STARTS MUST KEEP ITS CONTAINERS ACROSS ITS RESTART (#518): one that
// answers without live-restore is restarted once to take it, and refused if it still does
// not; a dockerd the build did not start (a test's) is only waited for.
func TestTheBuildsDockerdKeepsItsContainers(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		answers []string
		ok      bool
		calls   []string
	}{
		"on at once":            {answers: []string{"true"}, ok: true, calls: []string{"start", "info"}},
		"on after its restart":  {answers: []string{"false", "true"}, ok: true, calls: []string{"start", "info", "restart", "info"}},
		"off after its restart": {answers: []string{"false", "false"}, calls: []string{"start", "info", "restart", "info"}},
	} {
		dir := t.TempDir()
		log := filepath.Join(dir, "calls")
		answers := filepath.Join(dir, "answers")

		if err := os.WriteFile(answers, []byte(strings.Join(c.answers, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		docker := filepath.Join(dir, "docker")
		systemctl := filepath.Join(dir, "systemctl")

		// INFO ANSWERS EACH LINE OF answers IN TURN, its count kept beside them; past the last
		// it answers the last.
		count := filepath.Join(dir, "count")
		script := "#!/bin/sh\necho info >>'" + log + "'\n" +
			"n=$(cat '" + count + "' 2>/dev/null || echo 0); n=$((n + 1)); echo \"$n\" >'" + count + "'\n" +
			"line=$(sed -n \"${n}p\" '" + answers + "'); [ -n \"$line\" ] || line=$(tail -n1 '" + answers + "')\n" +
			"printf '%s\\n' \"$line\"\n"

		if err := forkSafeWriteFile(docker, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$1\" >>'"+log+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		d := &dockerCLI{bin: docker, systemctl: systemctl, checkout: dir,
			daemonJSON: filepath.Join(dir, "daemon.json"), startUnit: true}

		err := d.Start(t.Context())
		if (err == nil) != c.ok {
			t.Errorf("%s: Start = %v, want ok %t", name, err, c.ok)
		}

		raw, rerr := os.ReadFile(log)
		if rerr != nil {
			t.Fatal(rerr)
		}

		if got := strings.Fields(string(raw)); !slices.Equal(got, c.calls) {
			t.Errorf("%s: Start asked %q, want %q", name, got, c.calls)
		}
	}

	// A DOCKERD THE BUILD DID NOT START is waited for and never configured or restarted.
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")

	if err := forkSafeWriteFile(docker, []byte("#!/bin/sh\necho false\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := (&dockerCLI{bin: docker, checkout: dir}).Start(t.Context()); err != nil {
		t.Errorf("a dockerd the build did not start: Start = %v, want it only waited for", err)
	}

	// A WORKSPACE'S SETUP'S DOCKERD (#1588) is started as the image configures it and waited
	// for: never configured, never restarted, whatever it keeps across a restart.
	log := filepath.Join(dir, "calls")
	systemctl := filepath.Join(dir, "systemctl")

	if err := forkSafeWriteFile(systemctl, []byte("#!/bin/sh\necho \"$1\" >>'"+log+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	daemonJSON := filepath.Join(dir, "daemon.json")

	d := &dockerCLI{bin: docker, systemctl: systemctl, checkout: dir, daemonJSON: daemonJSON, startPlain: true}
	if err := d.Start(t.Context()); err != nil {
		t.Errorf("a setup's dockerd without live-restore: Start = %v, want it started and waited for", err)
	}

	if raw, err := os.ReadFile(log); err != nil || strings.Join(strings.Fields(string(raw)), " ") != "start" {
		t.Errorf("a setup's dockerd: systemctl was asked %q (%v), want start alone", raw, err)
	}

	if _, err := os.Stat(daemonJSON); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a setup's dockerd was configured: %v", err)
	}
}

// A WARM-UP NAMES A PROGRAM: an assignment as its first word would be taken by env for one
// and answered at once, so it is refused before anything runs.
func TestAWarmUpNamesAProgram(t *testing.T) {
	t.Parallel()

	for _, argv := range [][]string{nil, {""}, {"STAGE=seed"}, {"STAGE=seed", "make"}, {"-"}, {"-i", "make"}} {
		ran := false
		run := func(context.Context, string, ...string) ([]byte, error) { ran = true; return nil, nil }

		if err := warmUp(t.Context(), run, argv, "/work/acme/web", currentAccount(t), nil); err == nil || ran {
			t.Errorf("a warm-up of %q: warmUp = %v, ran %t, want it refused before anything ran", argv, err, ran)
		}
	}
}

// A BUILD'S CHECKOUT SERVICES' IMAGES ARE MADE, NEVER A CONTAINER OF THEIRS, AND ONLY ITS WARM
// SERVICES ARE STARTED, none they depend on: every image the project builds, then each image compose
// names for the checkout services and what they depend on, its env files unread, pulled by docker
// only where dockerd does not hold it and the project neither builds nor forbids pulling it, at the
// platform a service names, and proved there; and a list naming none is refused before compose is
// asked, since compose reads no service named as every one.
func TestABuildMakesCheckoutImagesAndStartsTheWarmServicesAlone(t *testing.T) {
	t.Parallel()

	const stack = `{"services":{"api":{"build":{"context":"x"}},"migrate":{"image":"app-api"},` +
		`"db":{"image":"postgres:16"},"pinned":{"image":"busybox:1.36","platform":"linux/arm64"}}}`

	pulled := "touch \"$dir/pulled-$key\"; exit 0"

	for name, c := range map[string]struct {
		config, held, pull string
		ok                 bool
		last               string
		never              string
	}{
		"every image made": {config: stack, held: "app-api", pull: pulled, ok: true},
		"a pull refused": {config: stack, held: "app-api", pull: "exit 1",
			last: "pull --quiet --platform linux/arm64 -- busybox:1.36"},
		"a pull that left it absent": {config: stack, held: "app-api", pull: "exit 0",
			last: "image inspect --format {{.Id}} -- busybox:1.36"},
		// WHAT THE PROJECT BUILDS IS NEVER PULLED, whatever a registry holds of its name.
		"a built image missing": {config: stack, pull: pulled, last: "image inspect --format {{.Id}} -- app-api",
			never: "-- app-api"},
		"an image forbidden a pull, missing": {config: `{"services":{"local":{"image":"acme/local","pull_policy":"never"}}}`,
			pull: pulled, last: "image inspect --format {{.Id}} -- acme/local", never: "pull"},
		"no image named":  {config: `{"services":{}}`, pull: "exit 1", last: "config --format json --no-env-resolution api migrate"},
		"a config unread": {config: `not json`, pull: "exit 1", last: "config --format json --no-env-resolution api migrate"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			docker := filepath.Join(dir, "docker")
			log := filepath.Join(dir, "calls")
			config := filepath.Join(dir, "config.json")

			if err := os.WriteFile(config, []byte(c.config), 0o600); err != nil {
				t.Fatal(err)
			}

			// DOCKERD HOLDS c.held, AND WHAT A PULL LEFT; the image is the last argument.
			script := "#!/bin/sh\ndir='" + dir + "'\necho \"$*\" >>'" + log + "'\n" +
				"case \"$*\" in *' config --format json '*) cat '" + config + "'; exit 0;; esac\n" +
				"eval last=\\${$#}\nkey=$(echo \"$last\" | tr '/:@' '___')\n" +
				"if [ \"$1\" = image ]; then [ \"$last\" = '" + c.held + "' ] && exit 0; " +
				"[ -f \"$dir/pulled-$key\" ] && exit 0; exit 1; fi\n" +
				"if [ \"$1\" = pull ]; then " + c.pull + "; fi\nexit 0\n"
			if err := forkSafeWriteFile(docker, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			d := &dockerCLI{bin: docker, checkout: dir, compose: goldenspec.Compose{Project: "app",
				Files: []string{"compose.yaml"}, EnvFile: filepath.Join(".billet", "compose.env"),
				Profiles: []string{"workspace"}}}

			err := d.Prepare(t.Context(), []string{"api", "migrate"})
			if (err == nil) != c.ok {
				t.Fatalf("Prepare = %v, want it to succeed %t", err, c.ok)
			}

			project := "compose --project-directory " + dir + " --project-name app --file " +
				filepath.Join(dir, "compose.yaml") + " --env-file " + filepath.Join(dir, ".billet", "compose.env") +
				" --profile workspace"

			calls := func() []string {
				raw, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}

				return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(raw), project+" ", "")), "\n")
			}

			if !c.ok {
				// IT STOPPED WHERE IT FAILED, and asked nothing after; and never pulled what it may not.
				got := calls()
				if last := got[len(got)-1]; last != c.last {
					t.Errorf("the last call was %q, want %q", last, c.last)
				}

				for _, call := range got {
					if c.never != "" && strings.HasPrefix(call, "pull") && strings.Contains(call, c.never) {
						t.Errorf("it pulled what the project makes or forbids pulling: %q", call)
					}
				}

				return
			}

			if err := d.UpServicesBuilt(t.Context(), []string{"db"}); err != nil {
				t.Fatalf("UpServicesBuilt = %v", err)
			}

			if err := d.Prepare(t.Context(), nil); err == nil {
				t.Error("a Prepare of no service was asked of compose")
			}

			if err := d.UpServicesBuilt(t.Context(), nil); err == nil {
				t.Error("an up of no service was asked of compose")
			}

			want := []string{
				"build",
				"config --format json --no-env-resolution api migrate",
				"image inspect --format {{.Id}} -- app-api",
				"image inspect --format {{.Id}} -- busybox:1.36",
				"pull --quiet --platform linux/arm64 -- busybox:1.36",
				"image inspect --format {{.Id}} -- busybox:1.36",
				"image inspect --format {{.Id}} -- postgres:16",
				"pull --quiet -- postgres:16",
				"image inspect --format {{.Id}} -- postgres:16",
				"up --detach --no-deps --build --quiet-pull db",
			}

			if got := calls(); !slices.Equal(got, want) {
				t.Errorf("docker was asked:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}
