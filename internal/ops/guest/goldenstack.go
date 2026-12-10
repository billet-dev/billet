package guest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/guestclone"
	"github.com/junioryono/billet/internal/guestgolden"
	"github.com/junioryono/billet/internal/regularfile"
)

// stackPath is the PATH every command the stack runs is given, from nothing.
const stackPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// maxStackOutput bounds what a command the stack runs may answer on its standard output.
const maxStackOutput = 16 << 20

// dockerDaemonJSON is dockerd's configuration in the guest image.
const dockerDaemonJSON = "/etc/docker/daemon.json"

// stackSteps are the steps that bring an application's stack up in its guest (#518):
// guestclone's offline checkout and empty, the guest's dockerd and the docker CLI, the
// warm-up as the workspace account, and probes on the guest's loopback.
func stackSteps(repository, commit string) guestgolden.StackSteps {
	return guestgolden.StackSteps{
		Checkout: func(ctx context.Context, checkout, commit string) error {
			return guestclone.CheckoutCommit(ctx, checkout, commit, guestclone.Options{})
		},
		Docker: func(compose goldenspec.Compose, checkout string) guestgolden.Docker {
			return &dockerCLI{bin: "/usr/bin/docker", compose: compose, checkout: checkout,
				daemonJSON: dockerDaemonJSON, startUnit: true}
		},
		Probe: probeLoopback,
		WarmUp: func(ctx context.Context, argv []string, checkout string) error {
			return warmUp(ctx, systemctlRun, argv, checkout, defaultSecretsUser, []string{
				"BILLET_GOLDEN_BUILD=1", "BILLET_CHECKOUT=" + checkout, "BILLET_REPOSITORY=" + repository,
				"BILLET_GOLDEN_COMMIT=" + commit,
			})
		},
		Empty:       guestclone.EmptyCheckout,
		Declaration: func(spec goldenspec.Spec) error { return guestgolden.WriteSpec(guestgolden.SpecPath, spec) },
		Record:      func(r guestgolden.StackRecord) error { return guestgolden.WriteStack(guestgolden.StackPath, r) },
		Diagnose:    diagnoseStack,
	}
}

// diagnoseTimeout bounds what a failed build asks of compose to say what its stack holds,
// whatever ended the build's own bound.
const diagnoseTimeout = 30 * time.Second

// diagnoseLogLines is how many of each container's last lines a failed build keeps: few, since
// what its hold answers is the transcript's last 8 KiB, which the step it failed at, what that
// step said (at most guestgolden.MaxStepSaid) and each container's state must fit in beside them.
const diagnoseLogLines = "15"

// diagnoseStack writes to the build's transcript what the compose project holds once a step
// after its start failed: every container compose knows, and each one's last lines.
func diagnoseStack(ctx context.Context, compose goldenspec.Compose, checkout string) {
	diagnoseWith(ctx, "/usr/bin/docker", compose, checkout)
}

// diagnoseWith is diagnoseStack asking the docker CLI at bin, on a bound of its own however the
// build's ended, which a build past its timeout most needs.
func diagnoseWith(ctx context.Context, bin string, compose goldenspec.Compose, checkout string) {
	t := guestgolden.TranscriptOf(ctx)
	if t == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diagnoseTimeout)
	defer cancel()

	d := &dockerCLI{bin: bin, compose: compose, checkout: checkout}

	// THE CONTAINERS' STATE LAST, after their lines, so their exit codes stay in what the hold answers.
	for _, ask := range [][]string{{"logs", "--no-color", "--timestamps", "--tail", diagnoseLogLines}, {"ps", "--all"}} {
		t.Step("docker compose %s", strings.Join(ask, " "))

		out, err := d.run(ctx, d.composeArgs(ask...)...)
		if err != nil {
			continue
		}

		_, _ = t.Write(out) //nolint:errcheck // a transcript never refuses a write
	}
}

// runBounded runs name with args in dir, as this process (root, in the guest), in an
// environment of env alone, in a process group of its own that ctx's end kills whole, and
// answers its standard output (to maxStackOutput). Its standard error goes to the build's
// transcript where ctx carries one (guestgolden.TranscriptOf), which is shown as the guest's
// own word, and nowhere else: what the repository's stack writes is never quoted in billet's
// own errors.
func runBounded(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + stackPath, "LC_ALL=C"}, env...)
	cmd.Stdin = nil
	cmd.Stderr = io.Discard

	transcript := guestgolden.TranscriptOf(ctx)
	if transcript != nil {
		cmd.Stderr = transcript
	}

	var stdout limitedBuffer

	cmd.Stdout = &stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}

		// THE WHOLE GROUP: compose, buildx and a warm-up's children are processes of their own.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// A GRANDCHILD HOLDING A PIPE never keeps Wait past this.
	cmd.WaitDelay = 5 * time.Second

	// THE PROGRAM BY NAME ALONE: its arguments may be the repository's words (a warm-up's
	// command, a compose project), and nothing of them is quoted.
	if err := cmd.Run(); err != nil {
		transcript.Ended("%s ended: %v", filepath.Base(name), err)

		return nil, fmt.Errorf("%s: %w", filepath.Base(name), err)
	}

	if stdout.over {
		return nil, fmt.Errorf("%s answered past its bound", filepath.Base(name))
	}

	return stdout.b.Bytes(), nil
}

// limitedBuffer keeps at most maxStackOutput bytes and says whether more came.
type limitedBuffer struct {
	b    bytes.Buffer
	over bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	room := maxStackOutput - w.b.Len()
	if room > 0 {
		w.b.Write(p[:min(len(p), room)])
	}

	if len(p) > max(room, 0) {
		w.over = true
	}

	return len(p), nil
}

// dockerCLI is guestgolden.Docker through the guest's docker CLI and its compose plugin, as
// root.
type dockerCLI struct {
	bin        string
	compose    goldenspec.Compose
	checkout   string
	daemonJSON string
	// startUnit configures and starts docker.service and requires live-restore of it; a
	// test's dockerd is already running, and is neither configured nor required to keep its
	// containers.
	startUnit bool
	// startPlain starts docker.service as the image configures it and waits for it to
	// answer, requiring nothing of it and restarting nothing: a workspace's setup (#1588),
	// whose dockerd its owner may already use and which no fork carries.
	startPlain bool
	// systemctl is systemctl's path; empty is the guest's.
	systemctl string
}

func (d *dockerCLI) systemctlBin() string {
	if d.systemctl == "" {
		return "/usr/bin/systemctl"
	}

	return d.systemctl
}

func (d *dockerCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	// THIS PROCESS'S OWN HOME, from the account database: the docker CLI loads no plugin,
	// compose among them, from a configuration it cannot read (measured on the shared host,
	// docker 29.9, 2026-12-04), and the agent's unit sets no $HOME.
	self, err := user.Current()
	if err != nil || self.HomeDir == "" {
		return nil, errors.New("find this process's home for docker")
	}

	home := self.HomeDir

	return runBounded(ctx, d.checkout, []string{"HOME=" + home}, d.bin, args...)
}

// composeArgs is `docker compose` for the declared project: its files and env file beneath
// the checkout, its profiles, the checkout its directory.
func (d *dockerCLI) composeArgs(args ...string) []string {
	out := []string{"compose", "--project-directory", d.checkout, "--project-name", d.compose.Project}

	for _, f := range d.compose.Files {
		out = append(out, "--file", filepath.Join(d.checkout, f))
	}

	if d.compose.EnvFile != "" {
		out = append(out, "--env-file", filepath.Join(d.checkout, d.compose.EnvFile))
	}

	for _, p := range d.compose.Profiles {
		out = append(out, "--profile", p)
	}

	return append(out, args...)
}

// Start configures dockerd to keep its containers across its own restart (live-restore),
// merged into what the image configures, starts it, and answers once dockerd answers with
// live-restore on: a dockerd that was already running is restarted once to take it.
func (d *dockerCLI) Start(ctx context.Context) error {
	if d.startUnit {
		if err := liveRestore(d.daemonJSON); err != nil {
			return err
		}

		if _, err := runBounded(ctx, "/", nil, d.systemctlBin(), "start", "docker.service"); err != nil {
			return err
		}
	} else if d.startPlain {
		if _, err := runBounded(ctx, "/", nil, d.systemctlBin(), "start", "docker.service"); err != nil {
			return err
		}
	}

	for restarted := false; ; restarted = true {
		on, err := d.awaitDockerd(ctx)
		if err != nil {
			return err
		}

		if on || !d.startUnit {
			return nil
		}

		if restarted {
			return errors.New("dockerd runs without live-restore, so a fork's restart of it would end every warm container")
		}

		if _, err := runBounded(ctx, "/", nil, d.systemctlBin(), "restart", "docker.service"); err != nil {
			return err
		}
	}
}

// awaitDockerd waits for dockerd to answer, and reports whether it keeps its containers
// across its restart.
func (d *dockerCLI) awaitDockerd(ctx context.Context) (bool, error) {
	for {
		if out, err := d.run(ctx, "info", "--format", "{{.LiveRestoreEnabled}}"); err == nil {
			return strings.TrimSpace(string(out)) == "true", nil
		}

		pause := time.NewTimer(time.Second)

		select {
		case <-ctx.Done():
			pause.Stop()

			return false, ctx.Err()
		case <-pause.C:
		}
	}
}

// maxDaemonJSON bounds dockerd's configuration as the build reads it.
const maxDaemonJSON = 1 << 20

// liveRestore sets live-restore in the daemon configuration at path, keeping every other key
// the image set, numbers as written; a configuration that is there and is not one JSON
// object, or is no regular file, is refused, never replaced.
func liveRestore(path string) error {
	config := map[string]any{}

	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read dockerd's configuration: %w", err)
	default:
		raw, rerr := io.ReadAll(io.LimitReader(f, maxDaemonJSON+1))
		_ = f.Close()

		if rerr != nil || len(raw) > maxDaemonJSON {
			return errors.New("dockerd's configuration could not be read whole, so it is not changed")
		}

		// A FILE THAT IS THERE IS ONE OBJECT, an empty one included: only an absent file takes
		// the default.
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()

		var read map[string]any
		if err := dec.Decode(&read); err != nil || read == nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
			return errors.New("dockerd's configuration is not one JSON object, so it is not changed")
		}

		config = read
	}

	config["live-restore"] = true

	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(filepath.Dir(path), filepath.Base(path), 0o644, func(w io.Writer) error {
		_, err := w.Write(append(out, '\n'))

		return err
	})

	return err
}

// Services is every service the compose project names.
func (d *dockerCLI) Services(ctx context.Context) ([]string, error) {
	out, err := d.run(ctx, d.composeArgs("config", "--services")...)
	if err != nil {
		return nil, err
	}

	var services []string

	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			services = append(services, line)
		}
	}

	return services, nil
}

// Up builds, pulls and starts every service.
func (d *dockerCLI) Up(ctx context.Context) error {
	_, err := d.run(ctx, d.composeArgs("up", "--detach", "--build", "--quiet-pull")...)

	return err
}

// errNoServices refuses a compose command naming no service, which compose reads as every one.
var errNoServices = errors.New("no service named, which compose would read as every one")

// Prepare makes the named services' images, and those of what they depend on, and no container
// and no volume: the images a workspace's start runs them from, with no build and no pull
// (UpServices in goldenstart.go). It builds every image the project builds, then pulls each image
// of theirs that dockerd does not hold and the project neither builds nor forbids pulling, and
// answers an error unless every one is there.
//
// ITS OWN PULL, NEVER COMPOSE'S: compose's pull of an image another service builds, which no
// registry holds, was refused whatever its --policy, and the refusal stopped its other pulls; and
// compose's config reads a service's env file, which a build does not have, unless asked not to
// (compose 5.6.0, measured on the shared host on 2026-12-10).
//
// NEVER A PULL OF WHAT THE PROJECT MAKES OR FORBIDS PULLING: a registry's image of that name would
// stand in for the commit's in every workspace, so one not held refuses the build, and a look at
// dockerd that failed for another reason can only ever pull what the declaration names a registry
// for.
func (d *dockerCLI) Prepare(ctx context.Context, services []string) error {
	if len(services) == 0 {
		return errNoServices
	}

	if _, err := d.run(ctx, d.composeArgs("build")...); err != nil {
		return err
	}

	images, err := d.checkoutImages(ctx, services)
	if err != nil {
		return err
	}

	for _, img := range images {
		if d.holds(ctx, img.name) {
			continue
		}

		if !img.pull {
			return errors.New("an image of the checkout services that the project makes, or forbids pulling, " +
				"was not made")
		}

		_, _ = fmt.Fprintf(guestgolden.TranscriptOf(ctx), "== pulling %s, which dockerd does not hold\n", img.name)

		args := []string{"pull", "--quiet"}
		if img.platform != "" {
			args = append(args, "--platform", img.platform)
		}

		if _, err := d.run(ctx, append(args, "--", img.name)...); err != nil {
			return errors.New("an image of the checkout services could not be pulled")
		}

		// EACH ONE THERE, as a workspace's start will need it.
		if !d.holds(ctx, img.name) {
			return errors.New("an image of the checkout services was not made")
		}
	}

	return nil
}

// checkoutImage is one image a build's checkout services, or what they depend on, run: whether
// the build may pull it, and the platform a service names for it.
type checkoutImage struct {
	name, platform string
	pull           bool
}

// composeService is what compose's configuration says of a service that Prepare reads.
type composeService struct {
	Image      string          `json:"image"`
	Build      json.RawMessage `json:"build"`
	PullPolicy string          `json:"pull_policy"`
	Platform   string          `json:"platform"`
}

// checkoutImages is every image the named services and what they depend on run, in order, as
// compose's configuration names them, its env files unread: a service the project builds runs
// the image it names or, naming none, <project>-<service>.
func (d *dockerCLI) checkoutImages(ctx context.Context, services []string) ([]checkoutImage, error) {
	raw, err := d.run(ctx, d.composeArgs(append([]string{"config", "--format", "json", "--no-env-resolution"},
		services...)...)...)
	if err != nil {
		return nil, err
	}

	var project struct {
		Services map[string]composeService `json:"services"`
	}
	if err := json.Unmarshal(raw, &project); err != nil {
		return nil, errors.New("compose's configuration of the checkout services did not read")
	}

	byName := map[string]*checkoutImage{}

	for service, s := range project.Services {
		built := len(s.Build) > 0 && string(s.Build) != "null"

		name := s.Image
		if name == "" {
			if !built {
				return nil, errors.New("a checkout service names no image and builds none")
			}

			name = d.compose.Project + "-" + service
		}

		img := byName[name]
		if img == nil {
			img = &checkoutImage{name: name, pull: true}
			byName[name] = img
		}

		if built || s.PullPolicy == "never" || s.PullPolicy == "build" {
			img.pull = false
		}

		if s.Platform != "" {
			img.platform = s.Platform
		}
	}

	if len(byName) == 0 {
		return nil, errors.New("compose named no image of the checkout services")
	}

	out := make([]checkoutImage, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, *byName[name])
	}

	return out, nil
}

// holds says dockerd holds image.
func (d *dockerCLI) holds(ctx context.Context, image string) bool {
	_, err := d.run(ctx, "image", "inspect", "--format", "{{.Id}}", "--", image)

	return err == nil
}

// UpServicesBuilt builds, pulls and starts the named services, none they depend on.
func (d *dockerCLI) UpServicesBuilt(ctx context.Context, services []string) error {
	if len(services) == 0 {
		return errNoServices
	}

	_, err := d.run(ctx, d.composeArgs(append([]string{"up", "--detach", "--no-deps", "--build", "--quiet-pull"},
		services...)...)...)

	return err
}

// Remove stops and removes the services' containers and their anonymous volumes.
func (d *dockerCLI) Remove(ctx context.Context, services []string) error {
	_, err := d.run(ctx, d.composeArgs(append([]string{"rm", "--stop", "--force", "--volumes"}, services...)...)...)

	return err
}

// inspected is what Containers reads of `docker inspect`.
type inspected struct {
	ID    string `json:"Id"`
	State struct {
		Status   string `json:"Status"`
		ExitCode int    `json:"ExitCode"`
		Health   *struct {
			Status string `json:"Status"`
			Log    []struct {
				Start    time.Time `json:"Start"`
				ExitCode int       `json:"ExitCode"`
			} `json:"Log"`
		} `json:"Health"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Privileged        bool              `json:"Privileged"`
		PidMode           string            `json:"PidMode"`
		IpcMode           string            `json:"IpcMode"`
		NetworkMode       string            `json:"NetworkMode"`
		UTSMode           string            `json:"UTSMode"`
		UsernsMode        string            `json:"UsernsMode"`
		CgroupnsMode      string            `json:"CgroupnsMode"`
		CgroupParent      string            `json:"CgroupParent"`
		CapAdd            []string          `json:"CapAdd"`
		Devices           []json.RawMessage `json:"Devices"`
		DeviceRequests    []json.RawMessage `json:"DeviceRequests"`
		DeviceCgroupRules []string          `json:"DeviceCgroupRules"`
		SecurityOpt       []string          `json:"SecurityOpt"`
		Tmpfs             map[string]string `json:"Tmpfs"`
		MaskedPaths       []string          `json:"MaskedPaths"`
		ReadonlyPaths     []string          `json:"ReadonlyPaths"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type   string `json:"Type"`
		Name   string `json:"Name"`
		Driver string `json:"Driver"`
	} `json:"Mounts"`
}

// volumeInspected is what Containers reads of `docker volume inspect`.
type volumeInspected struct {
	Name    string            `json:"Name"`
	Driver  string            `json:"Driver"`
	Options map[string]string `json:"Options"`
}

// unconfined reports whether a container's security options turn off any of its
// confinement: seccomp, AppArmor, SELinux labelling, or the masking of /proc and /sys.
func unconfined(opts []string) bool {
	for _, o := range opts {
		if strings.Contains(o, "unconfined") || strings.HasPrefix(o, "systempaths") ||
			strings.HasPrefix(o, "label=disable") || strings.HasPrefix(o, "label:disable") {
			return true
		}
	}

	return false
}

// Containers is every container dockerd holds, whoever made it.
func (d *dockerCLI) Containers(ctx context.Context) ([]guestgolden.Container, error) {
	out, err := d.run(ctx, "ps", "--all", "--quiet", "--no-trunc")
	if err != nil {
		return nil, err
	}

	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}

	raw, err := d.run(ctx, append([]string{"inspect", "--type", "container"}, ids...)...)
	if err != nil {
		return nil, err
	}

	var all []inspected
	if err := json.Unmarshal(raw, &all); err != nil || len(all) != len(ids) {
		return nil, errors.New("docker inspect answered no container for every one dockerd listed")
	}

	volumes, err := d.volumes(ctx, all)
	if err != nil {
		return nil, err
	}

	containers := make([]guestgolden.Container, 0, len(all))

	for i := range all {
		c := &all[i]
		hc := &c.HostConfig
		out := guestgolden.Container{
			ID: c.ID, Project: c.Config.Labels["com.docker.compose.project"],
			Service: c.Config.Labels["com.docker.compose.service"],
			OneOff:  strings.EqualFold(c.Config.Labels["com.docker.compose.oneoff"], "true"),
			State:   c.State.Status, ExitCode: c.State.ExitCode, Privileged: hc.Privileged,
			HostPID: hc.PidMode == "host", HostIPC: hc.IpcMode == "host", HostNetwork: hc.NetworkMode == "host",
			HostUTS: hc.UTSMode == "host", HostUserns: hc.UsernsMode == "host", HostCgroupns: hc.CgroupnsMode == "host",
			CapAdd:  hc.CapAdd,
			Devices: len(hc.Devices) + len(hc.DeviceRequests) + len(hc.DeviceCgroupRules),
			// /proc's and /sys's masks gone is systempaths=unconfined, which compose writes
			// there and not in SecurityOpt.
			Unconfined:   unconfined(hc.SecurityOpt) || len(hc.MaskedPaths) == 0 || len(hc.ReadonlyPaths) == 0,
			CgroupParent: hc.CgroupParent,
		}

		if h := c.State.Health; h != nil {
			out.Health = h.Status

			// THE LAST PROBE, if it passed: docker keeps the newest last.
			if n := len(h.Log); n > 0 && h.Log[n-1].ExitCode == 0 {
				out.HealthAt = h.Log[n-1].Start
			}
		}

		for range hc.Tmpfs {
			out.Mounts = append(out.Mounts, guestgolden.Mount{Type: "tmpfs"})
		}

		for _, m := range c.Mounts {
			mount := guestgolden.Mount{Type: m.Type}

			if m.Type == "volume" {
				v, ok := volumes[m.Name]
				if !ok {
					return nil, errors.New("docker inspect named a volume docker volume inspect did not")
				}

				mount.Driver, mount.Options = v.Driver, len(v.Options)
			}

			out.Mounts = append(out.Mounts, mount)
		}

		containers = append(containers, out)
	}

	return containers, nil
}

// volumes is every volume the containers mount, by name, as `docker volume inspect` reads
// it: a volume the containers name that it does not answer for is an error.
func (d *dockerCLI) volumes(ctx context.Context, all []inspected) (map[string]volumeInspected, error) {
	var names []string

	for i := range all {
		for _, m := range all[i].Mounts {
			if m.Type == "volume" && m.Name != "" && !slices.Contains(names, m.Name) {
				names = append(names, m.Name)
			}
		}
	}

	if len(names) == 0 {
		return map[string]volumeInspected{}, nil
	}

	raw, err := d.run(ctx, append([]string{"volume", "inspect"}, names...)...)
	if err != nil {
		return nil, err
	}

	var read []volumeInspected
	if err := json.Unmarshal(raw, &read); err != nil || len(read) != len(names) {
		return nil, errors.New("docker volume inspect answered no volume for every one the containers mount")
	}

	out := make(map[string]volumeInspected, len(read))
	for _, v := range read {
		out[v.Name] = v
	}

	return out, nil
}

// commandRun runs a command for warmUp: runBounded as root, its seam in a test.
type commandRun func(ctx context.Context, name string, args ...string) ([]byte, error)

// systemctlRun is commandRun in the guest.
func systemctlRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runBounded(ctx, "/", nil, name, args...)
}

// warmUp runs argv in checkout as account (its groups, docker's among them, its home and its
// own PATH), with env, as a transient systemd service of its own whose every process is
// killed when its first ends (KillMode=control-group), and stops that service whatever
// became of it: nothing the warm-up started, in the background or in a session of its own,
// outlives it into the golden. A service that cannot be proved stopped is an error.
//
// MEASURED on the shared host's systemd 255 (the guest's), 2026-12-04: --uid gives the
// account its supplementary groups (docker's) and its home; --wait answers the command's
// own exit status, and a nonzero one for a command its own SIGTERM ended; a child it started
// under setsid is gone with the unit, which ends inactive; and without
// --expand-environment=no systemd substitutes $NAME and ${NAME} in the command's arguments
// before it runs, which the declaration's words must never be.
func warmUp(ctx context.Context, run commandRun, argv []string, checkout, account string, env []string) error {
	// A PROGRAM, never an assignment or an option env would take its first word for and
	// answer at once.
	if len(argv) == 0 || argv[0] == "" || strings.Contains(argv[0], "=") || strings.HasPrefix(argv[0], "-") {
		return errors.New("the warm-up names no program to run")
	}

	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}

	unit := "billet-golden-warm-up-" + hex.EncodeToString(suffix) + ".service"

	args := []string{"--unit=" + unit, "--wait", "--collect", "--quiet", "--service-type=exec", "--expand-environment=no",
		"--uid=" + account, "--working-directory=" + checkout, "--property=KillMode=control-group",
		"--property=TimeoutStopSec=10s", "--setenv=PATH=" + stackPath}

	for _, e := range env {
		args = append(args, "--setenv="+e)
	}

	args = append(append(args, "--", "/usr/bin/env", "--"), argv...)

	_, runErr := run(ctx, "/usr/bin/systemd-run", args...)

	// STOPPED ON ITS OWN BOUND, whatever ended the build's: a unit the warm-up left is what
	// must not reach the golden.
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	_, _ = run(stopCtx, "/usr/bin/systemctl", "stop", unit) //nolint:errcheck // an unloaded unit answers an error; its state is read next

	out, err := run(stopCtx, "/usr/bin/systemctl", "show", "--property=ActiveState", "--value", unit)
	if err != nil {
		return fmt.Errorf("could not tell whether the warm-up's service stopped: %w", err)
	}

	if state := strings.TrimSpace(string(out)); state != "inactive" && state != "failed" {
		return fmt.Errorf("the warm-up's service is %s, not stopped", state)
	}

	warmUpOutput(stopCtx, run, unit)

	return runErr
}

// warmUpLines is how many of the warm-up's last lines a build's transcript is given.
const warmUpLines = "400"

// warmUpOutput writes to the build's transcript what the warm-up's service wrote, as its
// journal holds it, where ctx carries a transcript: the service's output goes to the journal
// alone, and is read once the service is stopped.
func warmUpOutput(ctx context.Context, run commandRun, unit string) {
	t := guestgolden.TranscriptOf(ctx)
	if t == nil {
		return
	}

	t.Step("the warm-up's output, as its journal holds it")

	out, err := run(ctx, "/usr/bin/journalctl", "--unit="+unit, "--output=cat", "--no-pager", "--lines="+warmUpLines)
	if err != nil {
		return
	}

	_, _ = t.Write(out) //nolint:errcheck // a transcript never refuses a write
}

// probeLoopback judges one http or tcp health check once, on 127.0.0.1 whatever host the
// declaration wrote: an http check's request is built from its port and path, follows no
// redirect, and passes on 2xx or 3xx; a tcp check passes on a connection accepted.
func probeLoopback(ctx context.Context, h goldenspec.Health) bool {
	switch h.Kind {
	case goldenspec.HealthTCP:
		dialer := net.Dialer{Timeout: 2 * time.Second}

		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(h.Port))))
		if err != nil {
			return false
		}

		_ = conn.Close()

		return true
	case goldenspec.HealthHTTP:
		// HELD TO THE DECLARATION'S GRAMMAR whoever asks, a fork's barrier reading its
		// record among them: nothing else is asked of the loopback.
		if goldenspec.CheckLoopbackURL(h.URL) != nil {
			return false
		}

		port, path := loopbackTarget(h.URL)
		if port == "" {
			return false
		}

		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(probe, http.MethodGet, "http://127.0.0.1:"+port+path, http.NoBody)
		if err != nil {
			return false
		}

		client := &http.Client{
			Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}

		resp, err := client.Do(req)
		if err != nil {
			return false
		}

		_ = resp.Body.Close()

		return resp.StatusCode >= 200 && resp.StatusCode < 400
	}

	return false
}

// loopbackTarget is the port and path of a loopback URL goldenspec admitted: the port it
// names, else 80, and its path, else /.
func loopbackTarget(raw string) (string, string) {
	rest, ok := strings.CutPrefix(raw, "http://")
	if !ok {
		return "", ""
	}

	hostport, path, found := strings.Cut(rest, "/")
	path = "/" + path

	if !found {
		path = "/"
	}

	port := "80"
	if _, p, ok := strings.Cut(hostport, ":"); ok {
		port = p
	}

	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", ""
	}

	return port, path
}

// carriesStack is whether an application's golden carries a warm stack across a fork, from
// the declaration its build recorded (read): a declaration of commands alone (#1588) records
// none, and a barrier told to carry one would refuse every fork of it for a record never
// written. One whose declaration cannot be read carries one, so its barrier refuses, as
// its claim does.
func carriesStack(read func() (goldenspec.Spec, error)) bool {
	spec, err := read()

	return err != nil || !spec.Stackless()
}
