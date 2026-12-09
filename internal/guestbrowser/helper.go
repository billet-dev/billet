package guestbrowser

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// The helper's operations: the file work a MicroVM's engine has done as the browser account,
// in the browser account's own directory, which the engine cannot enter (ADR-057, #1031).
const (
	HelperMake    = "make"
	HelperRestore = "restore"
	HelperCookie  = "cookie"
	HelperPack    = "pack"
	HelperRemove  = "remove"
	HelperSweep   = "sweep"
)

// A launch's directory's prefix, and the modes the helper makes a launch's tree with.
const (
	launchPrefix   = "launch-"
	profileDirMode = 0o700
	xauthorityMode = 0o600
)

// maxCookie bounds the Xauthority file the cookie operation writes: one entry of the
// engine's own making.
const maxCookie = 4096

// ErrHelperRefused is a helper's operation refused before anything was done: one not known,
// or a name or directory not of the shape the engine gives.
var ErrHelperRefused = errors.New("guestbrowser: the helper refused its operation")

// RunHelper does op, as the browser account it runs as, on the launch name (launch-N) in dir,
// the browser account's own directory, with in and out as the operation reads and writes them:
//
//   - make: the launch's directory, its profile and its home, each 0700.
//   - restore: a profile pack from in, unpacked into the launch's profile.
//   - cookie: the launch's Xauthority from in, 0600, at most maxCookie bytes.
//   - pack: the launch's profile, packed to out.
//   - remove: the launch's directory and all it holds.
//   - sweep: every launch directory in dir but the one named, which may be "" for none.
//
// Every path is resolved beneath dir, never through a link. It runs only when no other process
// of the browser account does, which its engine proves before and after.
func RunHelper(dir, op, name string, in io.Reader, out io.Writer) error {
	if !helperName(name) && (op != HelperSweep || name != "") {
		return fmt.Errorf("%w: %q is not a launch's name", ErrHelperRefused, name)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}

	defer func() { _ = root.Close() }()

	switch op {
	case HelperMake:
		for _, d := range []string{name, name + "/profile", name + "/home"} {
			if err := root.Mkdir(d, profileDirMode); err != nil {
				return err
			}
		}

		return nil
	case HelperRestore:
		profile, err := root.OpenRoot(name + "/profile")
		if err != nil {
			return err
		}

		defer func() { _ = profile.Close() }()

		return Unpack(in, profile, os.Getuid(), os.Getgid())
	case HelperCookie:
		data, err := io.ReadAll(io.LimitReader(in, maxCookie+1))
		if err != nil {
			return err
		}

		if len(data) == 0 || len(data) > maxCookie {
			return fmt.Errorf("%w: a cookie of %d bytes", ErrHelperRefused, len(data))
		}

		return root.WriteFile(name+"/Xauthority", data, xauthorityMode)
	case HelperPack:
		profile, err := root.OpenRoot(name + "/profile")
		if err != nil {
			return err
		}

		defer func() { _ = profile.Close() }()

		return Pack(profile, out)
	case HelperRemove:
		return root.RemoveAll(name)
	case HelperSweep:
		return sweepLaunches(root, name)
	default:
		return fmt.Errorf("%w: %q", ErrHelperRefused, op)
	}
}

// helperName says name is a launch's directory as the engine names it: launch-N, N a decimal
// with no leading zero.
func helperName(name string) bool {
	n, ok := strings.CutPrefix(name, launchPrefix)
	if !ok {
		return false
	}

	v, err := strconv.ParseUint(n, 10, 63)

	return err == nil && strconv.FormatUint(v, 10) == n
}

// sweepLaunches removes every launch directory in root but keep, and answers the first that
// could not be: a directory that cannot be read is no proof it holds none.
func sweepLaunches(root *os.Root, keep string) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}

	entries, err := f.ReadDir(-1)
	_ = f.Close()

	if err != nil {
		return err
	}

	var first error

	for _, entry := range entries {
		if !helperName(entry.Name()) || entry.Name() == keep {
			continue
		}

		if err := root.RemoveAll(entry.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) && first == nil {
			first = err
		}
	}

	return first
}

// The helper's exit statuses: what a restore's pack was refused as, so its engine answers its
// node as the Firecracker engine does; any other failure is 1.
const (
	helperExitFailed   = 1
	helperExitInvalid  = 3
	helperExitTooLarge = 4
)

// HelperExitCode is the status a helper exits with for op's err.
func HelperExitCode(op string, err error) int {
	switch {
	case err == nil:
		return 0
	case op != HelperRestore:
		return helperExitFailed
	}

	answer := packErr(err)

	switch {
	case errors.Is(answer, ErrPackTooLarge):
		return helperExitTooLarge
	case errors.Is(answer, ErrPackInvalid):
		return helperExitInvalid
	default:
		return helperExitFailed
	}
}
