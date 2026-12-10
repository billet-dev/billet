package guestbrowser

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// THE HELPER'S OPERATIONS STAY IN THEIR DIRECTORY AND DO WHAT THEY SAY: a launch's tree made,
// a profile restored from a pack and packed back the same, a cookie written within its bound, the
// tree removed, and a sweep that keeps only the launch it names; anything not of the engine's
// own shape, or reached through a link, is refused.
func TestTheHelpersOperationsStayInTheirDirectory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	run := func(op, name string, in io.Reader) (string, error) {
		var out bytes.Buffer
		err := RunHelper(dir, op, name, in, &out)

		return out.String(), err
	}

	if _, err := run(HelperMake, "launch-1", nil); err != nil {
		t.Fatal(err)
	}

	for _, d := range []string{"launch-1", "launch-1/profile", "launch-1/home"} {
		info, err := os.Lstat(filepath.Join(dir, d))
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", d, info, err)
		}
	}

	// A PROFILE RESTORED AND PACKED BACK THE SAME.
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "Default"), 0o700); err != nil ||
		os.WriteFile(filepath.Join(src, "Default", "Preferences"), []byte("state"), 0o600) != nil {
		t.Fatal(err)
	}

	srcRoot, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}

	var pack bytes.Buffer
	if err := Pack(srcRoot, &pack); err != nil {
		t.Fatal(err)
	}

	_ = srcRoot.Close()

	if _, err := run(HelperRestore, "launch-1", bytes.NewReader(pack.Bytes())); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(dir, "launch-1", "profile", "Default", "Preferences")); err != nil || string(got) != "state" {
		t.Errorf("the restored profile: %q, %v", got, err)
	}

	packed, err := run(HelperPack, "launch-1", nil)
	if err != nil {
		t.Fatal(err)
	}

	back := t.TempDir()

	backRoot, err := os.OpenRoot(back)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = backRoot.Close() }()

	if err := Unpack(strings.NewReader(packed), backRoot, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}

	if got, err := os.ReadFile(filepath.Join(back, "Default", "Preferences")); err != nil || string(got) != "state" {
		t.Errorf("the packed profile: %q, %v", got, err)
	}

	// A PACK THAT IS NONE IS REFUSED AS INVALID, and so exits.
	_, err = run(HelperRestore, "launch-1", strings.NewReader("not a pack"))
	if code := HelperExitCode(HelperRestore, err); code != helperExitInvalid {
		t.Errorf("a pack that is none: %v, exit %d, want %d", err, code, helperExitInvalid)
	}

	// THE COOKIE, within its bound.
	if _, err := run(HelperCookie, "launch-1", strings.NewReader("cookie")); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(filepath.Join(dir, "launch-1", "Xauthority")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the cookie: %v, %v", info, err)
	}

	// NEVER OVER ONE ALREADY THERE.
	if _, err := run(HelperCookie, "launch-1", strings.NewReader("again")); err == nil {
		t.Error("a cookie was written over the one there")
	}

	for _, c := range []string{"", strings.Repeat("x", maxCookie+1)} {
		if _, err := run(HelperCookie, "launch-1", strings.NewReader(c)); !errors.Is(err, ErrHelperRefused) {
			t.Errorf("a cookie of %d bytes: %v, want ErrHelperRefused", len(c), err)
		}
	}

	// A RESTORE THAT CANNOT OPEN ITS OWN PROFILE IS ITS OWN FAILURE, never the pack's.
	_, err = run(HelperRestore, "launch-5", bytes.NewReader(pack.Bytes()))
	if code := HelperExitCode(HelperRestore, err); err == nil || code != helperExitFailed {
		t.Errorf("a restore with no profile: %v, exit %d, want %d", err, code, helperExitFailed)
	}

	// THE SWEEP KEEPS ONLY WHAT IT NAMES.
	for _, n := range []string{"launch-2", "launch-3"} {
		if _, err := run(HelperMake, n, nil); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(dir, "notes"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := run(HelperSweep, "launch-3", nil); err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]bool{"launch-1": false, "launch-2": false, "launch-3": true, "notes": false} {
		if _, err := os.Lstat(filepath.Join(dir, name)); (err == nil) != want {
			t.Errorf("after the sweep, %s there: %v, want %v", name, err == nil, want)
		}
	}

	if _, err := run(HelperRemove, "launch-3", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Lstat(filepath.Join(dir, "launch-3")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a removed launch: %v", err)
	}

	// NOTHING NOT OF THE ENGINE'S SHAPE.
	for _, c := range []struct{ op, name string }{
		{HelperMake, "../escape"}, {HelperMake, "launch-01"}, {HelperMake, "launch-"}, {HelperMake, "profile"},
		{HelperRemove, ""}, {"chmod", "launch-1"},
	} {
		if _, err := run(c.op, c.name, nil); !errors.Is(err, ErrHelperRefused) {
			t.Errorf("%s %q: %v, want ErrHelperRefused", c.op, c.name, err)
		}
	}

	// NOR THROUGH A LINK: a launch's name that is a link out of the directory reaches nothing.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "launch-9")); err != nil {
		t.Fatal(err)
	}

	if _, err := run(HelperCookie, "launch-9", strings.NewReader("cookie")); err == nil {
		t.Error("a cookie was written through a link")
	}

	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("the link's target holds %v, %v", entries, err)
	}
}
