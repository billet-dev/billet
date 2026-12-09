package guestbrowser

import "log/slog"

// Config is what the engine runs with.
type Config struct {
	// Chrome is the browser binary, Google Chrome's own (not its wrapper script).
	Chrome string
	// Xvfb is the virtual display a headful launch draws on.
	Xvfb string
	// User is the account Chrome and Xvfb run as: never root, so Chrome's sandbox is its
	// own.
	User string
	// State is the root-owned directory each launch's profile and display cookie are
	// made under, and a saved pack kept.
	State string
	// PolicyDir is where the policy is installed; empty is PolicyDir.
	PolicyDir string
	// FontDirs are the font directories the identity's digest covers; nil is FontDirs.
	FontDirs []string
	// Hook adds to every launch; nil adds nothing.
	Hook LaunchHook
	// Log receives fixed words only.
	Log *slog.Logger
	// Launches is the cgroup v2 subtree a Lambda MicroVM's agent delegated to the engine
	// (guestcgroup.Delegate's answer, ADR-057): every process of the browser account starts
	// into a leaf of it of its launch's own, and a launch is over only once that leaf reads
	// unpopulated, is charged for no task once the engine reaped what the launch left it, and
	// is removed. The engine must be a child subreaper (ServeOn makes it one), or no launch
	// starts. Empty is a Firecracker guest's engine, which none of this changes.
	Launches string
}
