package microvmimage

import (
	"archive/zip"
	"bytes"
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

	if _, err := Context(Options{Billet: []byte("billet")}); !errors.Is(err, ErrNoChrome) {
		t.Errorf("a context without google-chrome accepted: %v, want ErrNoChrome", err)
	}

	if _, err := Context(Options{ChromeAccepted: true}); err == nil {
		t.Error("a context without billet was made")
	}

	ctx, err := Context(Options{Billet: []byte("the billet binary"), ChromeAccepted: true})
	if err != nil {
		t.Fatal(err)
	}

	again, err := Context(Options{Billet: []byte("the billet binary"), ChromeAccepted: true})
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
		"billet":     {0o755, "the billet binary"},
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
		"--uid 65530 --gid 65529 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-engine",
		"--uid 65532 --gid 65531 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-browser",
		"--uid 65528 --gid 65527 --no-create-home --home-dir /nonexistent --shell /sbin/nologin billet-egress",
		"COPY billet " + BilletPath + "\n",
		"chown root:root " + BilletPath + " && chmod 0755 " + BilletPath,
		`RUN ["` + BilletPath + `", "guest", "microvm", "check"]`,
		`ENTRYPOINT ["` + BilletPath + `", "guest", "microvm", "agent"]`,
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
