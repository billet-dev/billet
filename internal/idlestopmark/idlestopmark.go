// Package idlestopmark is the host's own record that a browser deployment's idle stop may be
// under way (#2329): the controller writes it in its state directory before it records the stop in
// its ledger and removes it once the stop is ended there, and the converge guard, which runs as
// root and reads no ledger, refuses to begin while it says so. The record outlives the controller's
// restart, as the stop does, and names the boot it was written on, since a stop EC2 was asked for
// can land only on that boot.
//
// A leaf: the standard library, durablefile and regularfile.
package idlestopmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// FileName is the record's name in its directory.
const FileName = "idle-stop.json"

// Dir is where the packaged server keeps it: its state directory, which outlives the unit's
// restart, unlike its runtime directory. An idle stop is taken only by a controller whose identity
// directory is this one, so the guard, which reads no configuration, reads where it is written.
const Dir = "/var/lib/billet/server"

// schema is the record's format.
const schema = 1

// limit bounds what is read: a record is a few hundred bytes.
const limit = 4 << 10

// Mark says an idle stop may be under way on this host, begun at BeganAt on the boot BootID, of
// the instance Instance.
type Mark struct {
	Schema   int    `json:"schema"`
	BootID   string `json:"boot_id"`
	BeganAt  string `json:"began_at"`
	Instance string `json:"instance"`
}

// New is the record of a stop begun at began on boot, of instance.
func New(boot, instance string, began time.Time) Mark {
	return Mark{Schema: schema, BootID: boot, BeganAt: began.UTC().Format(time.RFC3339Nano), Instance: instance}
}

func (m Mark) check() error {
	switch {
	case m.Schema != schema:
		return fmt.Errorf("idlestopmark: schema %d, want %d", m.Schema, schema)
	case !printable(m.BootID) || m.BootID == "":
		return errors.New("idlestopmark: the record names no boot")
	case !printable(m.Instance) || m.Instance == "":
		return errors.New("idlestopmark: the record names no instance")
	}

	if _, err := time.Parse(time.RFC3339Nano, m.BeganAt); err != nil {
		return errors.New("idlestopmark: the record names no time it began")
	}

	return nil
}

// printable is a short line of printable ASCII, which a boot id and an instance id are.
func printable(s string) bool {
	if len(s) > 128 {
		return false
	}

	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}

	return true
}

// Write installs m in dir durably, readable by its owner and root alone: the stop records it
// before its ledger does, so a reader that finds no record finds no stop.
func Write(dir string, m Mark) error {
	if err := m.check(); err != nil {
		return err
	}

	body, err := json.Marshal(m)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.Install(dir, FileName, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	})
	if err != nil {
		return fmt.Errorf("idlestopmark: write the idle stop's record in %s: %w", dir, err)
	}

	return nil
}

// Remove removes the record in dir, if there is one, durably: the stop removes it only once its
// ledger no longer records the stop.
func Remove(dir string) error {
	switch err := os.Remove(filepath.Join(dir, FileName)); {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("idlestopmark: remove the idle stop's record in %s: %w", dir, err)
	}

	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("idlestopmark: open %s to flush the removal: %w", dir, err)
	}

	defer func() { _ = d.Close() }()

	if err := d.Sync(); err != nil {
		return fmt.Errorf("idlestopmark: flush the removal in %s: %w", dir, err)
	}

	return nil
}

// ErrUnreadable is a record that is there and cannot be read as one: could-not-tell, never no stop.
var ErrUnreadable = errors.New("idlestopmark: the idle stop's record cannot be read")

// Read reads the record in dir, following no link: found false only where none is there; one that
// is no regular file, larger than a record, or not exactly a record's members is ErrUnreadable, as
// is anything that could not be examined. What it holds is never quoted.
func Read(dir string) (Mark, bool, error) {
	path := filepath.Join(dir, FileName)

	body, err := regularfile.ReadFile(path, limit, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
		// THE DIRECTORY ITSELF, asked: no directory is no server's record, proved (a host with no
		// control plane), while one that is a link, or no directory, is not a record proved absent.
		switch info, derr := os.Lstat(dir); {
		case errors.Is(derr, fs.ErrNotExist):
			return Mark{}, false, nil
		case derr != nil || !info.IsDir():
			return Mark{}, false, fmt.Errorf("%w: its directory %s is not one", ErrUnreadable, dir)
		}

		return Mark{}, false, nil
	case err != nil:
		return Mark{}, false, fmt.Errorf("%w: %s: %s", ErrUnreadable, path, reasonOf(err))
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var m Mark
	if err := dec.Decode(&m); err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s is not a record", ErrUnreadable, path)
	}

	if dec.More() {
		return Mark{}, false, fmt.Errorf("%w: %s holds more than a record", ErrUnreadable, path)
	}

	if err := m.check(); err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s: %s", ErrUnreadable, path, strings.TrimPrefix(err.Error(), "idlestopmark: "))
	}

	return m, true, nil
}

// reasonOf is why a read failed, in billet's words alone.
func reasonOf(err error) string {
	switch {
	case errors.Is(err, regularfile.ErrNotRegular):
		return "not a regular file"
	case errors.Is(err, regularfile.ErrTooLarge):
		return "larger than a record"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	default:
		return "could not be read"
	}
}

// bootIDPath is where this boot's id is read; a test points it elsewhere.
var bootIDPath = "/proc/sys/kernel/random/boot_id"

// BootID is this boot's id, as the kernel says it.
func BootID() (string, error) {
	raw, err := os.ReadFile(bootIDPath)
	if err != nil {
		return "", fmt.Errorf("read this boot's id: %w", err)
	}

	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", errors.New("this boot's id is empty")
	}

	return id, nil
}
