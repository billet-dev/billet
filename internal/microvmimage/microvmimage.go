// Package microvmimage is a Lambda MicroVM browser image's build context (ADR-057, #1031): the
// Dockerfile and the files it copies, which a deployment zips into the code artifact its MicroVM
// image is built from. The image is Amazon Linux 2023, the base Lambda builds MicroVM images on;
// it carries Xvfb, Chrome (the google-chrome component, installed only by a deployment that
// accepts it, #584, never published by billet), the accounts billet's MicroVM session runs, and
// billet itself, whose `billet guest microvm agent` is its entrypoint; and its build ends with
// `billet guest microvm check`, so an image whose own paths are not root's fails to build rather
// than to start a session. A leaf of the standard library.
package microvmimage

import (
	"archive/zip"
	"bytes"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"
)

// The accounts a MicroVM's session runs, each with its group of its own, at ids the image fixes.
// billet-engine and billet-browser are the engine's user namespace's two (ADR-057), billet-egress
// the forwarder's.
var Accounts = []Account{
	{Name: "billet-engine", UID: 65530, GID: 65529},
	{Name: "billet-browser", UID: 65532, GID: 65531},
	{Name: "billet-egress", UID: 65528, GID: 65527},
}

// Account is an account the image makes, with a group of its own of the same name.
type Account struct {
	Name     string
	UID, GID uint32
}

// The image's fixed parts: its base, where billet is installed, Chrome's package, Google's
// current stable, as GitHub's template installs it on a runner image (x86_64 alone: Google
// publishes no Linux rpm for arm64), and the ports its agent's hooks and bridge listen on, which
// the image's entrypoint names and the provider gives Lambda.
const (
	Base       = "public.ecr.aws/amazonlinux/amazonlinux:2023"
	BilletPath = "/usr/libexec/billet/billet"
	ChromeRPM  = "https://dl.google.com/linux/direct/google-chrome-stable_current_x86_64.rpm"
	HooksPort  = 9000
	BridgePort = 8080
	// RunTimeout is the runTimeoutInSeconds an image's hooks are to give Lambda: the most it
	// allows (measured 2026-12-12: it refused 120), above the most the agent's /run takes to
	// answer, which a test holds.
	RunTimeout = 60 * time.Second
	// ValidateTimeout is the validateTimeoutInSeconds an image's hooks are to give Lambda, above
	// the most the agent's /validate takes (its proof, its one start of Chrome and its end), which a
	// test holds; the call that creates an image sends it, and its own test holds that it does.
	// Lambda accepted 900 (2026-12-07).
	ValidateTimeout = 10 * time.Minute
)

// ErrNoChrome is a build asked without google-chrome accepted: billet builds no image carrying
// Chrome for a deployment that has not accepted its license (#584).
var ErrNoChrome = errors.New("microvmimage: google-chrome is not accepted, so no browser image is built")

// Options are what one image's context is built from.
type Options struct {
	// Billet is the billet binary the image runs: a static, non-PIE linux/amd64 executable, as
	// billet's release builds it (CGO_ENABLED=0, Go's default build mode).
	Billet []byte
	// ChromeAccepted is the deployment's acceptance of the google-chrome component.
	ChromeAccepted bool
}

// Dockerfile is the image's Dockerfile.
func Dockerfile() string {
	var b strings.Builder

	fmt.Fprintf(&b, "FROM %s\n", Base)
	b.WriteString("# Xvfb, Chrome (the accepted google-chrome component) and what makes the image's accounts; the\n")
	b.WriteString("# repository and the daily job Chrome's package adds are removed, since the image updates nothing.\n")
	fmt.Fprintf(&b, "RUN dnf install -y --setopt=install_weak_deps=False xorg-x11-server-Xvfb shadow-utils %s && dnf clean all"+
		" && rm -f /etc/yum.repos.d/google-chrome.repo /etc/cron.daily/google-chrome\n", ChromeRPM)

	for _, a := range Accounts {
		fmt.Fprintf(&b, "RUN groupadd --system --gid %d %s && useradd --system --no-log-init --uid %d --gid %d --no-create-home "+
			"--home-dir /nonexistent --shell /sbin/nologin %s\n", a.GID, a.Name, a.UID, a.GID, a.Name)
	}

	fmt.Fprintf(&b, "COPY billet %s\n", BilletPath)
	fmt.Fprintf(&b, "RUN chown root:root %s && chmod 0755 %s\n", BilletPath, BilletPath)
	b.WriteString("# THE IMAGE'S OWN PATHS ROOT'S, or it is not built: Chrome's taken, Chrome, Xvfb and the fonts\n")
	b.WriteString("# root's alone, as a session's start will prove them again.\n")
	fmt.Fprintf(&b, "RUN [\"%s\", \"guest\", \"microvm\", \"check\"]\n", BilletPath)
	fmt.Fprintf(&b, "ENTRYPOINT [\"%s\", \"guest\", \"microvm\", \"agent\", \"--hooks\", \":%d\", \"--bridge\", \":%d\"]\n",
		BilletPath, HooksPort, BridgePort)

	return b.String()
}

// Context is the image's build context as a zip (Lambda's code artifact): the Dockerfile and
// billet, each at a fixed time so the same inputs make the same bytes.
func Context(o Options) ([]byte, error) {
	if !o.ChromeAccepted {
		return nil, ErrNoChrome
	}

	if err := linuxAMD64(o.Billet); err != nil {
		return nil, err
	}

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, f := range []struct {
		name string
		mode uint32
		body []byte
	}{
		{"Dockerfile", 0o644, []byte(Dockerfile())},
		{"billet", 0o755, o.Billet},
	} {
		h := &zip.FileHeader{Name: f.name, Method: zip.Deflate, Modified: stamp}
		h.SetMode(fs.FileMode(f.mode))

		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, fmt.Errorf("microvmimage: %s: %w", f.name, err)
		}

		if _, err := io.Copy(w, bytes.NewReader(f.body)); err != nil {
			return nil, fmt.Errorf("microvmimage: %s: %w", f.name, err)
		}
	}

	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("microvmimage: close the context: %w", err)
	}

	return buf.Bytes(), nil
}

// linuxAMD64 refuses billet bytes that are not an x86-64 Linux executable: an image runs on
// Lambda's x86_64 MicroVMs, and a control plane on another machine holds a binary of its own.
func linuxAMD64(billet []byte) error {
	if len(billet) == 0 {
		return errors.New("microvmimage: no billet binary")
	}

	f, err := elf.NewFile(bytes.NewReader(billet))
	if err != nil {
		return fmt.Errorf("microvmimage: the billet binary is not an ELF executable: %w", err)
	}

	if f.Machine != elf.EM_X86_64 || f.Class != elf.ELFCLASS64 || f.Type != elf.ET_EXEC ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) {
		return fmt.Errorf("microvmimage: the billet binary is %v %v %v, not a linux/amd64 executable", f.Class, f.Machine, f.Type)
	}

	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("microvmimage: the billet binary asks for a dynamic loader, so it is not a static executable")
		}
	}

	return nil
}
