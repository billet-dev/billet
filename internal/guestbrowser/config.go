package guestbrowser

import (
	"log/slog"
	"time"
)

// Config is what the engine runs with.
type Config struct {
	// Chrome is the browser binary, Google Chrome's own (not its wrapper script).
	Chrome string
	// FirstStart, when longer, is the bound a launch is given at each step of its start (its
	// display coming up, Chrome showing its DevTools endpoint and answering its version, its setup
	// and its identity's verification), in place of the engine's own (10 to 30 s each): a MicroVM
	// image's validation starts Chrome on a restore whose pages are not yet fetched, which took
	// about 31 s (ADR-057's record, 2026-12-07).
	FirstStart time.Duration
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
	// Launches is the cgroup v2 subtree delegated to the engine: a Lambda MicroVM's agent's
	// (guestcgroup.Delegate's answer, ADR-057), or a Firecracker guest's own unit's, which systemd
	// delegated and the engine adopted (guestcgroup.Adopt's answer, #2156). Every process of the
	// browser account starts into a leaf of it of its launch's own, and a launch is over only once
	// that leaf reads unpopulated, is charged for no task once the engine reaped what the launch
	// left it, and is removed. The engine must be a child subreaper (ServeOn makes it one), or no
	// launch starts. Empty is an engine with no delegation, which ends a launch by its sweep of
	// the browser account.
	Launches string
	// MicroVM is an engine in a Lambda MicroVM's agent's namespace (ADR-057), which needs Launches:
	// its fork proved by its agent, its account the one its namespace maps, its file work done by
	// its helper, a fixed DevTools port and its relay the one way out. Everything below that says
	// "set only in a MicroVM" is set only with it.
	MicroVM bool
	// BrowserDir is the browser account's own directory in a MicroVM, which its agent made the
	// account's alone (0700): every launch's profile, home and display cookie are made there, by
	// the helper, since the engine can neither enter it nor give a file away to the account. It
	// holds launches and nothing else, and is emptied at every start but of a launch kept: never
	// the account's home, nor a directory the agent or the image fills.
	BrowserDir string
	// Helper is the command the engine runs, as the browser account, for that file work, its
	// operation and the launch's name appended: the engine's own binary's helper command
	// (RunHelper). Both are set only in a MicroVM.
	Helper []string
	// DevToolsPort is the port Chrome listens for DevTools on in a MicroVM, fixed and below the
	// ephemeral range, on the loopback of the engine's own network namespace (ADR-057): the
	// engine reads no DevToolsActivePort there, which is the browser account's, and proves the
	// listener is its pipe's Chrome by a target it makes. Set only in a MicroVM; elsewhere
	// Chrome chooses (port 0) and says which.
	DevToolsPort int
	// EgressPort is the port, on the loopback of the engine's own network namespace, Chrome's
	// proxy names in a MicroVM (ADR-057), and EgressSocket the agent's forwarder's Unix socket,
	// which the engine joins each connection there to, byte for byte, reading nothing of it: the
	// namespace has no other way out. Both are set only in a MicroVM; the port is a fixed one,
	// not DevTools', and the socket an absolute, clean path.
	EgressPort   int
	EgressSocket string
	// Proxy is the one way out of a fresh container's Chrome (`billet dev browsers`' gateway, #1031),
	// http://IP:port, which ServeFresh's engine starts Chrome with; empty, Chrome reaches out as its
	// container's network lets it. A fork's or a MicroVM's engine never reads it.
	Proxy string
}
