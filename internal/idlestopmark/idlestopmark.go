// Package idlestopmark is the host's own record that a browser deployment's idle stop may be
// under way (#2329): the controller writes it in a directory of its own before it records the stop in
// its ledger and removes it once the ledger no longer records one, and the converge guard, which
// runs as root and reads no ledger, refuses to begin while it is there. The record outlives the
// controller's restart, as the stop does.
//
// A leaf: the standard library, x/sys/unix, durablefile and regularfile.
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
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

// FileName is the record's name in its directory.
const FileName = "idle-stop.json"

// Dir is where the packaged server keeps it: a directory of its own that the server's unit or the
// host role makes, on the host's root disk and never a mount point, so finding none there says there is
// none, whatever became of the volume the server's own state is on (#2413). It outlives the unit's
// restart, unlike its runtime directory. A server whose unit is from before it cannot write there and
// so takes no stop.
const Dir = "/var/lib/billet/idle-stop"

// ServerDir is the packaged server's identity directory. An idle stop is taken only by a controller
// whose identity directory is this one, the one server a host's packaged unit runs, so the guard,
// which reads no configuration, reads where its record is written.
const ServerDir = "/var/lib/billet/server"

// Packaged reports whether dir is the packaged identity directory however it is spelled: a
// controller whose identity directory it is keeps its record at Dir, and no other does.
func Packaged(dir string) bool { return filepath.IsAbs(dir) && filepath.Clean(dir) == ServerDir }

// schema is the record's format.
const schema = 1

// LandWithin is how long a stop EC2 was asked for may yet end its host: one took 15.8 to 19.3 s
// (measured 2026-12-19), and a host still running past this was not stopped by it.
const LandWithin = 3 * time.Minute

// limit bounds what is read: a record is a few hundred bytes.
const limit = 4 << 10

var (
	// bootShape is the kernel's boot id, as /proc spells it.
	bootShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// instanceShape is an EC2 instance's id.
	instanceShape = regexp.MustCompile(`^i-([0-9a-f]{8}|[0-9a-f]{17})$`)
)

// IsBoot reports whether id is a boot id as the kernel spells one.
func IsBoot(id string) bool { return bootShape.MatchString(id) }

// Mark says an idle stop may be under way on this host, begun at BeganAt on the boot BootID, of
// the instance Instance. One rebuilt from the ledger names the boot it was rebuilt on, where that
// could be read, since the stop it stands for may be a later one than the ledger's (#2536).
type Mark struct {
	Schema   int    `json:"schema"`
	BootID   string `json:"boot_id"`
	BeganAt  string `json:"began_at"`
	Instance string `json:"instance"`
	// EC2StartedAt is when EC2 had last started the instance as the stop began, by EC2's own clock: a
	// later start proves the stop landed (StartedSince). Absent where it could not be read, in a record
	// rebuilt from the ledger, and in an earlier release's.
	EC2StartedAt string `json:"ec2_started_at,omitempty"`
}

// New is the record of a stop begun at began on boot, of instance.
func New(boot, instance string, began time.Time) Mark {
	return Mark{Schema: schema, BootID: boot, BeganAt: began.UTC().Format(time.RFC3339Nano), Instance: instance}
}

// WithStart is m naming when EC2 had last started the instance.
func (m Mark) WithStart(started time.Time) Mark {
	m.EC2StartedAt = started.UTC().Format(time.RFC3339Nano)

	return m
}

// StartedSince reports whether EC2 started m's instance again after m was written, given what EC2 says
// of this host now: instance and when it last started it. EC2 starts only an instance that has stopped,
// so then no stop asked before can be this one's still to land. Both times are EC2's, so no clock of the
// host's decides it, and a reboot moves neither (measured 2026-12-23).
func (m Mark) StartedSince(instance string, started time.Time) bool {
	before, err := time.Parse(time.RFC3339Nano, m.EC2StartedAt)

	return err == nil && instance == m.Instance && started.After(before)
}

// Names reports whether m is the record of a stop begun on boot, of instance.
func (m Mark) Names(boot, instance string) bool { return m.BootID == boot && m.Instance == instance }

func (m Mark) check() error {
	switch {
	case m.Schema != schema:
		return errors.New("idlestopmark: the record is of another schema")
	case !IsBoot(m.BootID):
		return errors.New("idlestopmark: the record names no boot")
	case !instanceShape.MatchString(m.Instance):
		return errors.New("idlestopmark: the record names no instance")
	}

	if !isTime(m.BeganAt) {
		return errors.New("idlestopmark: the record names no time it began")
	}

	if m.EC2StartedAt != "" && !isTime(m.EC2StartedAt) {
		return errors.New("idlestopmark: the record names no time its instance was started")
	}

	return nil
}

// isTime reports whether s is a time AS billet SPELLS IT, never a form the parser also takes and billet
// never writes, nor the zero time, which any other is later than.
func isTime(s string) bool {
	t, err := time.Parse(time.RFC3339Nano, s)

	return err == nil && !t.IsZero() && t.UTC().Format(time.RFC3339Nano) == s
}

// OnFilesystemOf answers nil only where dir is on root's filesystem: the record is kept on the host's
// root disk, since one on a filesystem of its own is gone, and reads as none, on a boot that does not
// mount it (#2413). A bind mount, as a unit's sandbox makes of it, keeps its filesystem.
func OnFilesystemOf(root, dir string) error {
	var r, d syscall.Stat_t

	if err := syscall.Stat(root, &r); err != nil {
		return fmt.Errorf("idlestopmark: %s could not be examined: %w", root, err)
	}

	if err := syscall.Stat(dir, &d); err != nil {
		return fmt.Errorf("idlestopmark: %s could not be examined: %w", dir, err)
	}

	if r.Dev != d.Dev {
		return fmt.Errorf("idlestopmark: %s is on a filesystem apart from %s, so its record could be missing after a boot",
			dir, root)
	}

	return nil
}

// Write publishes m in dir durably, readable by its owner and root alone, and only where nothing is
// at the record's name: by a link that fails with an error matching fs.ErrExist rather than replacing
// what is there. The stop records it before its ledger does, so a reader that finds no record finds
// no stop.
func Write(dir string, m Mark) error {
	if err := m.check(); err != nil {
		return err
	}

	body, err := json.Marshal(m)
	if err != nil {
		return err
	}

	_, err = durablefile.Installer{}.InstallNew(dir, FileName, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	})
	if err != nil {
		return fmt.Errorf("idlestopmark: write the idle stop's record in %s: %w", dir, err)
	}

	return nil
}

// Remove removes the record in dir, if there is one, durably, through the directory opened as Read
// opens it, so a link at dir is never followed to remove an entry elsewhere: the stop removes it only
// once its ledger no longer records the stop. The directory is flushed even when the record is
// already gone, so a removal whose flush failed is finished by the next. No directory is nothing to
// remove.
func Remove(dir string) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("idlestopmark: %s is not a directory this removes from", dir)
	}

	d := os.NewFile(uintptr(fd), dir)
	defer func() { _ = d.Close() }()

	if err := unix.Unlinkat(fd, FileName, 0); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("idlestopmark: remove the idle stop's record in %s: %w", dir, err)
	}

	if err := d.Sync(); err != nil {
		return fmt.Errorf("idlestopmark: flush the removal in %s: %w", dir, err)
	}

	return nil
}

// Flush flushes dir, opened as Read opens it, so a removal whose flush failed is made durable
// without removing anything. No directory is nothing to flush.
func Flush(dir string) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP):
		return fmt.Errorf("%w: %s is not a directory this flushes", ErrNotARecord, dir)
	case err != nil:
		return fmt.Errorf("idlestopmark: %s could not be opened to flush", dir)
	}

	d := os.NewFile(uintptr(fd), dir)
	defer func() { _ = d.Close() }()

	if err := d.Sync(); err != nil {
		return fmt.Errorf("idlestopmark: flush %s: %w", dir, err)
	}

	return nil
}

// ErrUnreadable is a record that is there and cannot be read as one: could-not-tell, never no stop.
var ErrUnreadable = errors.New("idlestopmark: the idle stop's record cannot be read")

// ErrNotARecord is ErrUnreadable where what is there was read and is not billet's record, or the
// directory is no directory: not billet's to write over or remove. Any other ErrUnreadable could not
// be examined, and may be billet's record.
var ErrNotARecord = fmt.Errorf("%w: what is there is no record of billet's", ErrUnreadable)

// Read reads the record in dir, following no link at dir or at the record: found false only where
// none is there, or no directory is; a directory that is a link or no directory, a record that is no
// regular file, is larger than a record, or is not exactly a record's members each once, is
// ErrNotARecord, and anything that could not be examined is ErrUnreadable alone. What it holds is
// never quoted.
func Read(dir string) (Mark, bool, error) {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		// NO DIRECTORY IS NO SERVER'S RECORD, as on a host with no control plane.
		return Mark{}, false, nil
	case errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP):
		return Mark{}, false, fmt.Errorf("%w: %s is not a directory this reads", ErrNotARecord, dir)
	case err != nil:
		return Mark{}, false, fmt.Errorf("%w: %s could not be opened", ErrUnreadable, dir)
	}

	d := os.NewFile(uintptr(fd), dir)
	defer func() { _ = d.Close() }()

	path := filepath.Join(dir, FileName)

	f, _, err := regularfile.OpenAt(d, FileName)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Mark{}, false, nil
	case err != nil:
		return Mark{}, false, fmt.Errorf("%w: %s: %s", kindOf(err), path, reasonOf(err))
	}

	defer func() { _ = f.Close() }()

	body, err := regularfile.ReadAllLimited(f, path, limit)
	if err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s: %s", kindOf(err), path, reasonOf(err))
	}

	m, err := decode(body)
	if err != nil {
		return Mark{}, false, fmt.Errorf("%w: %s: %s", ErrNotARecord, path, strings.TrimPrefix(err.Error(), "idlestopmark: "))
	}

	return m, true, nil
}

// decode reads body as exactly one record: one object of the record's members, each once and spelled
// as written, nothing after it.
func decode(body []byte) (Mark, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return Mark{}, errors.New("idlestopmark: the record is not an object")
	}

	var m Mark

	seen := map[string]bool{}

	for dec.More() {
		tok, err := dec.Token()

		key, ok := tok.(string)
		if err != nil || !ok || seen[key] {
			return Mark{}, errors.New("idlestopmark: the record names a member twice, or none")
		}

		seen[key] = true

		var into *string

		switch key {
		case "schema":
			// A NUMBER SPELLED 1, never a string a decoder would read as one.
			tok, err := dec.Token()
			if n, ok := tok.(json.Number); err != nil || !ok || n.String() != "1" {
				return Mark{}, errors.New("idlestopmark: the record is of another schema")
			}

			m.Schema = schema

			continue
		case "boot_id":
			into = &m.BootID
		case "began_at":
			into = &m.BeganAt
		case "instance":
			into = &m.Instance
		case "ec2_started_at":
			into = &m.EC2StartedAt
		default:
			return Mark{}, errors.New("idlestopmark: the record holds a member billet never writes")
		}

		if err := dec.Decode(into); err != nil {
			return Mark{}, errors.New("idlestopmark: a member of the record is not a string")
		}
	}

	members := 4
	if seen["ec2_started_at"] {
		// THERE, IT SAYS A TIME: an empty one is nothing billet writes.
		if m.EC2StartedAt == "" {
			return Mark{}, errors.New("idlestopmark: the record names no time its instance was started")
		}

		members++
	}

	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(seen) != members {
		return Mark{}, errors.New("idlestopmark: the record is not whole")
	}

	// NOTHING AFTER IT BUT JSON'S OWN WHITESPACE, judged by the bytes left, since a decoder's token
	// stream does not say whether a stray delimiter follows.
	for _, b := range body[dec.InputOffset():] {
		if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
			return Mark{}, errors.New("idlestopmark: the record holds more than a record")
		}
	}

	if err := m.check(); err != nil {
		return Mark{}, err
	}

	return m, nil
}

// kindOf is whether a failed open or read saw what is there to be no record (ErrNotARecord) or
// could not examine it (ErrUnreadable).
func kindOf(err error) error {
	if errors.Is(err, regularfile.ErrNotRegular) || errors.Is(err, regularfile.ErrTooLarge) {
		return ErrNotARecord
	}

	return ErrUnreadable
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
