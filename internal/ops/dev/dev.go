// Package dev is `billet dev`, a developer's own local deployments (#1031): `billet dev browsers`,
// an application's browser sessions in local Docker containers behind the same API a deployment
// serves, with no GitHub and nothing else to set up. It assembles through internal/app, as the
// server and node roles do.
package dev

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"unicode/utf8"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/regularfile"
)

// Run is `billet dev`.
func Run(ctx context.Context, env cli.Env, args []string) error {
	if len(args) == 0 || args[0] != "browsers" {
		return errors.New("usage: billet dev browsers [--dir DIR] [--listen 127.0.0.1:8411] --accept google-chrome " +
			"[--billet PATH] [--new-key]")
	}

	return browsers(ctx, env, args[1:])
}

// chromeComponent is the licensed component a dev browser image installs, which the developer
// accepts by naming it (#584).
const chromeComponent = "google-chrome"

// defaultListen is the edge's address unless told another, on loopback.
const defaultListen = "127.0.0.1:8411"

// browsers is `billet dev browsers`.
func browsers(ctx context.Context, env cli.Env, args []string) error {
	fs := cli.NewFlagSet("billet dev browsers", env.Stdout)
	dir := fs.String("dir", "", "the dev deployment's own directory (default: billet-dev under your state directory)")
	listen := fs.String("listen", defaultListen, "the API's address, on loopback")
	accept := fs.String("accept", "", "the licensed component whose license you accept: google-chrome, which the "+
		"browser image installs from Google")
	billet := fs.String("billet", "", "a static Linux billet for the Docker daemon's machine (default: this one, on Linux)")
	newKey := fs.Bool("new-key", false, "mint the application a new key, revoking its others")

	if err := cli.Parse(fs, args); err != nil {
		return err
	}

	if *accept != chromeComponent {
		return fmt.Errorf("billet dev browsers installs Google's Chrome in its browser image; say you accept its "+
			"license with --accept %s", chromeComponent)
	}

	where, err := devDir(env, *dir)
	if err != nil {
		return err
	}

	read, err := billetReader(*billet)
	if err != nil {
		return err
	}

	owner, err := localOwner(env)
	if err != nil {
		return err
	}

	// A SIGNAL ENDS ctx, WHICH cli.Main CANCELS: a handler of its own here would race it.
	err = app.ServeDevBrowsers(ctx, app.DevBrowsersOptions{Dir: where, Listen: *listen, Owner: owner, Billet: read,
		ChromeAccepted: true, NewKey: *newKey, Out: env.Stdout})

	// A STOP IS NO FAULT.
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return nil
	}

	return err
}

// devDir is the dev deployment's directory: the one given, or billet-dev under the user's state
// directory ($XDG_STATE_HOME, else ~/.local/state).
func devDir(env cli.Env, given string) (string, error) {
	if given != "" {
		abs, err := filepath.Abs(given)
		if err != nil {
			return "", fmt.Errorf("billet dev browsers --dir %s: %w", given, err)
		}

		return abs, nil
	}

	if state := env.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		return filepath.Join(state, "billet-dev"), nil
	}

	home := env.Getenv("HOME")
	if !filepath.IsAbs(home) {
		return "", errors.New("billet dev browsers: no HOME to keep its directory under; name one with --dir")
	}

	return filepath.Join(home, ".local", "state", "billet-dev"), nil
}

// billetReader answers the static Linux billet a browser image carries: the one named, or this
// process's own on Linux. A Mac's billet is no Linux one, so there one must be named.
func billetReader(named string) (func() ([]byte, error), error) {
	path := named

	if path == "" {
		if runtime.GOOS != "linux" {
			return nil, fmt.Errorf("billet dev browsers runs a Linux billet in its containers, and this one is %s's: "+
				"name a static Linux billet for your Docker's machine with --billet", runtime.GOOS)
		}

		self, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("billet dev browsers: find this billet: %w", err)
		}

		path = self
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	return func() ([]byte, error) {
		f, _, err := regularfile.Open(abs, regularfile.Options{})
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", abs, err)
		}
		defer f.Close()

		// READ FROM THE DESCRIPTOR OPENED, never the path again.
		b, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", abs, err)
		}

		if _, err := elf.NewFile(bytes.NewReader(b)); err != nil {
			return nil, fmt.Errorf("%s is no Linux executable: %w", abs, err)
		}

		return b, nil
	}, nil
}

// localOwner is the developer's local name, which owns the dev application: at most maxOwner bytes,
// cut at a character's start, since an owner's login is held to GitHub's bound.
func localOwner(env cli.Env) (string, error) {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}

	if name == "" {
		name = env.Getenv("USER")
	}

	if name == "" {
		return "", errors.New("billet dev browsers: no local name to own its application")
	}

	for len(name) > maxOwner {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}

	return name, nil
}

// maxOwner is the longest owner's login the ledger takes.
const maxOwner = 39
