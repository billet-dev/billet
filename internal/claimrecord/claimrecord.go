// Package claimrecord is a controller's own record that it holds its deployment's
// controller claim (#1530): `billet server` writes it once it has claimed, under its
// unit's runtime directory, and while it stands by a record saying so, with no epoch,
// which refuses a key command whatever it is told; a command that may act only where
// the claim is held
// (`billet sealing key init` and `rotate`, whose key files are this host's alone) reads
// it and proves its writer still runs before it believes it, then holds its own ledger
// write to the record's epoch.
//
// A RECORD IS NOT A CLAIM. The ledger's claim decides; the record only ties an epoch to
// a process on this host, and only a process proved still running: the same boot, the
// same pid with the same start time. A record that outlived its process (a crash, a
// reboot, a reinstall) proves nothing, and nor does one whose process cannot be read.
//
// A leaf: the standard library, durablefile, regularfile and usage.
package claimrecord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/junioryono/billet/internal/durablefile"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/usage"
)

// FileName is the record's name in its directory.
const FileName = "controller-claim.json"

// Dir is where the packaged server unit keeps it: its RuntimeDirectory, which systemd
// removes when the unit stops.
const Dir = "/run/billet/server"

// schema is the record's format.
const schema = 1

// recordLimit bounds what is read: a record is a few hundred bytes.
const recordLimit = 64 << 10

// Record ties a controller claim's epoch to the process that holds it, or says the
// process is a standby, waiting for the claim, with no epoch.
type Record struct {
	Schema     int    `json:"schema"`
	Deployment string `json:"deployment"`
	// Standby is a process waiting for the claim; its Epoch is zero.
	Standby bool  `json:"standby,omitempty"`
	Epoch   int64 `json:"epoch"`
	PID     int   `json:"pid"`
	// StartTicks is the process's start time in clock ticks since boot, which with its
	// pid and the boot names one process.
	StartTicks   uint64 `json:"start_ticks"`
	BootID       string `json:"boot_id"`
	InvocationID string `json:"invocation_id,omitempty"`
}

// ErrNotProved means a record proves nothing about this host's controller now: none is
// there, it cannot be read, or the process that wrote it is not proved still running.
// It is could-not-tell, never "another holds the claim".
var ErrNotProved = errors.New("claimrecord: no running controller on this host is proved to hold the claim")

// procRoot is where /proc is read; a test points it at a directory of its own.
var procRoot = ""

// Self is the record this process writes for deployment's claim at epoch, or, at epoch
// zero, as a standby waiting for it.
func Self(deployment string, epoch int64, invocation string) (Record, error) {
	pid := os.Getpid()

	start, err := (usage.Reader{Root: procRoot}).ProcessStart(pid)
	if err != nil {
		return Record{}, fmt.Errorf("claimrecord: read this process's start time: %w", err)
	}

	boot, err := bootID()
	if err != nil {
		return Record{}, err
	}

	return Record{Schema: schema, Deployment: deployment, Standby: epoch == 0, Epoch: epoch, PID: pid,
		StartTicks: start, BootID: boot, InvocationID: invocation}, nil
}

// Write installs r in dir durably, readable by its owner and root alone.
func Write(dir string, r Record) error {
	if err := r.check(); err != nil {
		return err
	}

	body, err := json.Marshal(r)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(dir, FileName, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	})
	if err != nil {
		return fmt.Errorf("claimrecord: write the controller's claim record in %s: %w", dir, err)
	}

	return nil
}

// Remove removes the record in dir, if there is one: what a promoted standby does when
// it could not write its claim's record, so the standby's record, which refuses
// whatever a key command is told, does not outlive the promotion as a word the process
// no longer means.
func Remove(dir string) error {
	if err := os.Remove(filepath.Join(dir, FileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("claimrecord: remove the record in %s: %w", dir, err)
	}

	return nil
}

// Read reads the record in dir, following no link; absent, unreadable, writable by
// another or malformed is ErrNotProved, saying which.
func Read(dir string) (Record, error) {
	path := filepath.Join(dir, FileName)

	f, info, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, fmt.Errorf("%w: %s is not there", ErrNotProved, path)
	}
	if err != nil {
		return Record{}, fmt.Errorf("%w: %s could not be read: %v", ErrNotProved, path, err)
	}
	defer func() { _ = f.Close() }()

	if info.Mode().Perm()&0o022 != 0 {
		return Record{}, fmt.Errorf("%w: %s may be written by others (%v)", ErrNotProved, path, info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, path, recordLimit)
	if err != nil {
		return Record{}, fmt.Errorf("%w: %s could not be read: %v", ErrNotProved, path, err)
	}

	var r Record

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&r); err != nil {
		return Record{}, fmt.Errorf("%w: %s is not a claim record: %v", ErrNotProved, path, err)
	}

	if err := r.check(); err != nil {
		return Record{}, fmt.Errorf("%w: %s: %v", ErrNotProved, path, err)
	}

	return r, nil
}

// Prove answers nil when the process that wrote r still runs: this boot is r's, and
// r's pid has r's start time. Anything else, a process that could not be read included,
// is ErrNotProved.
func Prove(r Record) error {
	boot, err := bootID()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNotProved, err)
	}

	if boot != r.BootID {
		return fmt.Errorf("%w: its record is from another boot, so its controller is not running", ErrNotProved)
	}

	start, err := (usage.Reader{Root: procRoot}).ProcessStart(r.PID)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%w: its controller, pid %d, is not running", ErrNotProved, r.PID)
	case err != nil:
		return fmt.Errorf("%w: whether its controller, pid %d, still runs could not be read: %v", ErrNotProved,
			r.PID, err)
	case start != r.StartTicks:
		return fmt.Errorf("%w: pid %d is another process now, not its controller", ErrNotProved, r.PID)
	}

	return nil
}

func (r Record) check() error {
	switch {
	case r.Schema != schema:
		return fmt.Errorf("claimrecord: a record of schema %d, not %d", r.Schema, schema)
	case r.Deployment == "" || r.PID <= 0 || r.StartTicks == 0 || r.BootID == "":
		return errors.New("claimrecord: a record that names no deployment, process or boot")
	case r.Standby != (r.Epoch == 0) || r.Epoch < 0:
		return errors.New("claimrecord: a record that is neither a claim at an epoch nor a standby without one")
	}

	return nil
}

// bootID is this boot's id, as the kernel says it.
func bootID() (string, error) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return "", fmt.Errorf("claimrecord: read this boot's id: %w", err)
	}

	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", errors.New("claimrecord: this boot's id is empty")
	}

	return id, nil
}

// Describe is a record as a refusal names it.
func Describe(r Record) string {
	if r.Standby {
		return "pid " + strconv.Itoa(r.PID) + ", standing by"
	}

	return "pid " + strconv.Itoa(r.PID) + " at epoch " + strconv.FormatInt(r.Epoch, 10)
}
