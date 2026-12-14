package docker

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/config"
)

// A dev browser image's fixed parts (#1031): its base, Ubuntu 24.04 by its index's digest, which
// names both machines' images; where billet is installed; Google's apt repository, which carries
// google-chrome-stable for amd64 and arm64 alike (159.0.8154.58 for both, read 2026-12-13); and the
// engine's account, at the ids a MicroVM's image gives it.
const (
	devImageBase   = "ubuntu:24.04@sha256:168a88cc61bdd95c8f871e3903d4e0a525e340c2b28a70dadd6d1503ecc7c391"
	devImageBillet = "/usr/libexec/billet/billet"
	devChromeKey   = "https://dl.google.com/linux/linux_signing_key.pub"
	// devChromeKeyFingerprint is the primary key of Google's Linux packages, read 2026-12-13: it alone
	// is exported from the key file into the keyring apt trusts, and a file without it trusts nothing.
	devChromeKeyFingerprint = "EB4C1BFD4F042F6DDDCCEC917721F63BD38B4796"
	devChromeRepo           = "https://dl.google.com/linux/chrome/deb/"
	devBrowserAccount       = "billet-browser"
	devBrowserUID           = 65532
	devBrowserGID           = 65531
)

// ErrChromeNotAccepted is a build asked without google-chrome accepted: billet builds no image
// carrying Chrome for anyone who has not accepted its license (#584).
var ErrChromeNotAccepted = errors.New("docker: google-chrome is not accepted, so no browser image is built")

// devDockerfile is a dev browser image's Dockerfile. Its entrypoint takes Chrome's path for the
// engine and serves a fresh container's engine, which asks no fork's proof (ADR-042, #1031).
func devDockerfile() string {
	var b strings.Builder

	fmt.Fprintf(&b, "FROM %s\n", devImageBase)
	b.WriteString("SHELL [\"/bin/bash\", \"-o\", \"pipefail\", \"-c\"]\n")
	b.WriteString("# Xvfb, fonts, and Chrome from Google's repository (the accepted google-chrome component); the\n")
	b.WriteString("# repository and the daily job Chrome's package adds are removed, since the image updates nothing.\n")
	fmt.Fprintf(&b, "RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends ca-certificates curl gnupg "+
		"xvfb fonts-liberation fonts-dejavu-core >/dev/null \\\n"+
		" && curl -fsSL %s -o /tmp/google-chrome.pub \\\n"+
		" && gpg --batch --no-default-keyring --keyring /tmp/google-chrome.kbx --import /tmp/google-chrome.pub \\\n"+
		" && gpg --batch --no-default-keyring --keyring /tmp/google-chrome.kbx --export %s "+
		"> /usr/share/keyrings/google-chrome.gpg \\\n"+
		" && test -s /usr/share/keyrings/google-chrome.gpg && rm -f /tmp/google-chrome.pub /tmp/google-chrome.kbx* \\\n"+
		" && echo \"deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/google-chrome.gpg] %s stable main\" "+
		"> /etc/apt/sources.list.d/google-chrome.list \\\n"+
		" && apt-get update -qq && apt-get install -y -qq --no-install-recommends google-chrome-stable >/dev/null \\\n"+
		" && rm -f /etc/apt/sources.list.d/google-chrome.list /etc/cron.daily/google-chrome \\\n"+
		" && rm -rf /var/lib/apt/lists/*\n", devChromeKey, devChromeKeyFingerprint, devChromeRepo)
	fmt.Fprintf(&b, "RUN groupadd --system --gid %d %s && useradd --system --no-log-init --uid %d --gid %d "+
		"--no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin %s\n",
		devBrowserGID, devBrowserAccount, devBrowserUID, devBrowserGID, devBrowserAccount)
	fmt.Fprintf(&b, "COPY billet %s\n", devImageBillet)
	fmt.Fprintf(&b, "RUN chown root:root %s && chmod 0755 %s\n", devImageBillet, devImageBillet)
	// THE ENGINE'S OWN FLAGS (its proxy) ARE THE CONTAINER'S ARGUMENTS, after the shell's own name.
	fmt.Fprintf(&b, "ENTRYPOINT [\"/bin/sh\", \"-c\", \"%s guest browser harden && exec %s guest browser serve --fresh-boot \\\"$@\\\"\", "+
		"\"billet-dev-browser\"]\n", devImageBillet, devImageBillet)

	return b.String()
}

// writeDevContext writes a dev browser image's build context into dir, an empty directory: its
// Dockerfile and billet. It answers the context's digest, which a golden's evidence records.
func writeDevContext(dir string, billet []byte) (string, error) {
	dockerfile := []byte(devDockerfile())

	for _, f := range []struct {
		name string
		mode os.FileMode
		body []byte
	}{{"Dockerfile", 0o644, dockerfile}, {"billet", 0o755, billet}} {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.body, f.mode); err != nil {
			return "", fmt.Errorf("docker: write the browser image's %s: %w", f.name, err)
		}
	}

	return DevImageRecord(billet), nil
}

// DevImageRecord is the digest of the build context a dev browser image is built from with billet:
// its Dockerfile and billet's digest, which its golden's evidence records, so a golden built from
// another billet or another Dockerfile is told from this one.
func DevImageRecord(billet []byte) string {
	sum := sha256.New()
	_, _ = sum.Write([]byte(devDockerfile()))
	billetSum := sha256.Sum256(billet)
	_, _ = sum.Write(billetSum[:])

	return hex.EncodeToString(sum.Sum(nil))
}

// linuxExecutableFor refuses billet bytes that are not a static Linux executable for arch, the
// machine the daemon runs its containers on: a developer on a Mac holds a billet of its own.
func linuxExecutableFor(billet []byte, arch config.Arch) error {
	if len(billet) == 0 {
		return errors.New("docker: no billet binary for the browser image")
	}

	f, err := elf.NewFile(bytes.NewReader(billet))
	if err != nil {
		return fmt.Errorf("docker: the browser image's billet is not an ELF executable: %w", err)
	}

	machine := map[config.Arch]elf.Machine{config.ArchX64: elf.EM_X86_64, config.ArchARM64: elf.EM_AARCH64}[arch]

	if machine == elf.EM_NONE || f.Machine != machine || f.Class != elf.ELFCLASS64 || f.Type != elf.ET_EXEC ||
		(f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) {
		return fmt.Errorf("docker: the browser image's billet is %v %v %v, not a Linux executable for %s",
			f.Class, f.Machine, f.Type, arch)
	}

	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("docker: the browser image's billet asks for a dynamic loader, so it is not a static executable")
		}
	}

	return nil
}
