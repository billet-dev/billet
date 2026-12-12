package microvmimage

import (
	"archive/zip"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
)

// AN IMAGE'S CONTEXT IS ITS DOCKERFILE AND BILLET, ALONE, THE SAME BYTES FROM THE SAME INPUTS: and
// none is made for a deployment that has not accepted google-chrome, or without billet.
func TestAnImagesContextIsItsDockerfileAndBillet(t *testing.T) {
	t.Parallel()

	billet := elfHeader(elf.EM_X86_64, elf.ET_EXEC)

	if _, err := Context(Options{Billet: billet}); !errors.Is(err, ErrNoChrome) {
		t.Errorf("a context without google-chrome accepted: %v, want ErrNoChrome", err)
	}

	// ONLY A LINUX/AMD64 EXECUTABLE: none, not an ELF, another machine's, or a library.
	for why, bin := range map[string][]byte{
		"no billet":       nil,
		"not an ELF":      []byte("the billet binary"),
		"arm64's":         elfHeader(elf.EM_AARCH64, elf.ET_EXEC),
		"a shared object": elfHeader(elf.EM_X86_64, elf.ET_DYN),
	} {
		if _, err := Context(Options{Billet: bin, ChromeAccepted: true}); err == nil {
			t.Errorf("a context with %s was made", why)
		}
	}

	ctx, err := Context(Options{Billet: billet, ChromeAccepted: true})
	if err != nil {
		t.Fatal(err)
	}

	again, err := Context(Options{Billet: billet, ChromeAccepted: true})
	if err != nil || !bytes.Equal(ctx, again) {
		t.Errorf("the same inputs made other bytes: %v", err)
	}

	zr, err := zip.NewReader(bytes.NewReader(ctx), int64(len(ctx)))
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]struct {
		mode fs.FileMode
		body string
	}{
		"Dockerfile": {0o644, Dockerfile()},
		"billet":     {0o755, string(billet)},
	}

	if len(zr.File) != len(want) {
		t.Fatalf("the context holds %d files, want %d", len(zr.File), len(want))
	}

	for _, f := range zr.File {
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("the context holds %s", f.Name)

			continue
		}

		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}

		body, err := io.ReadAll(rc)
		_ = rc.Close()

		if err != nil || string(body) != w.body || f.Mode().Perm() != w.mode {
			t.Errorf("%s: %v %q, %v; want %v", f.Name, f.Mode().Perm(), body, err, w.mode)
		}
	}
}

// THE DOCKERFILE BUILDS ON AMAZON LINUX 2023 WITH XVFB AND CHROME, MAKES EACH ACCOUNT AT ITS ID,
// INSTALLS BILLET ROOT'S, ENDS ITS BUILD WITH THE CHECK OF ITS OWN PATHS, AND RUNS THE AGENT.
func TestTheDockerfileBuildsWhatASessionNeeds(t *testing.T) {
	t.Parallel()

	d := Dockerfile()

	for _, want := range []string{
		"FROM " + Base + "\n",
		"xorg-x11-server-Xvfb",
		ChromeRPM,
		"rm -f /etc/yum.repos.d/google-chrome.repo /etc/cron.daily/google-chrome\n",
		"--no-log-init --uid 65530 --gid 65529 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-engine",
		"--no-log-init --uid 65532 --gid 65531 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-browser",
		"--no-log-init --uid 65528 --gid 65527 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-egress",
		"COPY billet " + BilletPath + "\n",
		"chown root:root " + BilletPath + " && chmod 0755 " + BilletPath,
		`RUN ["` + BilletPath + `", "guest", "microvm", "check"]`,
		`ENTRYPOINT ["` + BilletPath + `", "guest", "microvm", "agent", "--hooks", ":9000", "--bridge", ":8080"]`,
	} {
		if !strings.Contains(d, want) {
			t.Errorf("the Dockerfile has no %q:\n%s", want, d)
		}
	}

	// THE CHECK BEFORE THE ENTRYPOINT, after everything it checks is installed.
	if strings.Index(d, `"check"]`) < strings.Index(d, "COPY billet") || strings.Index(d, `"check"]`) > strings.Index(d, "ENTRYPOINT") {
		t.Errorf("the check is not the build's last step:\n%s", d)
	}
}

// elfHeader is a 64-bit little-endian ELF header alone, for machine and type, with no section or
// program headers: what debug/elf reads an executable's kind from.
func elfHeader(machine elf.Machine, typ elf.Type) []byte {
	h := make([]byte, 64)
	copy(h, elf.ELFMAG)
	h[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	h[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	h[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(h[16:], uint16(typ))
	binary.LittleEndian.PutUint16(h[18:], uint16(machine))
	binary.LittleEndian.PutUint32(h[20:], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint16(h[52:], 64)
	binary.LittleEndian.PutUint16(h[58:], 64)

	return h
}
