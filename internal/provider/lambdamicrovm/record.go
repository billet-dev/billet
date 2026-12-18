package lambdamicrovm

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/microvmbridge"
	"github.com/billet-dev/billet/internal/microvmegress"
	"github.com/billet-dev/billet/internal/regularfile"
)

// recordSchema is the run record's one schema; a record of another is refused, never
// read as this one.
const recordSchema = 1

// maxRecord bounds a record, at its write and at its read: a few hundred bytes, and its session's
// list of hosts besides, at most 64 names of 253 bytes (about 16 KiB of JSON), so a record whose list
// is the largest an application may name is one billet writes and reads back.
const maxRecord = 64 << 10

// A run record is what the node knows of one MicroVM it asked for, written before the run is
// sent and removed only once the MicroVM is proved TERMINATED and its session forgotten at the
// gateway. Its token is the run's for good (asked again, AWS answers the same MicroVM, even
// TERMINATED, measured 2026-12-12), so everything a replay must send exactly is in it: the
// image, its version, the maximum, the connectors and the payload. It holds the bridge's
// secret and the session's proxy credential, so a node that restarted still reaches its
// sessions and registers them at the gateway again. It is root's alone, 0600, under the
// node's state directory.
type record struct {
	Schema  int    `json:"schema"`
	Name    string `json:"name"`
	Session string `json:"session"`
	// Token is the run's client token, which names it to Lambda for good.
	Token        string   `json:"token"`
	Image        string   `json:"image"`
	ImageVersion string   `json:"image_version"`
	MaxSeconds   int64    `json:"max_seconds"`
	Ingress      []string `json:"ingress"`
	Egress       []string `json:"egress"`
	// Payload is the run hook's payload, exactly as it was sent.
	Payload string `json:"payload"`
	// Hosts is the session's list of allowed hosts, nil for an open one, which its
	// registration at the gateway carries.
	Hosts []string `json:"hosts"`
	// Secret and Credential are hex: the bridge's secret and the proxy credential.
	Secret     string `json:"secret"`
	Credential string `json:"credential"`
	// ID is the MicroVM Lambda answered for the run, empty until one was. A record without
	// one is a run that may have been sent: could-not-tell, never absent.
	ID string `json:"id,omitempty"`
	// Granted says the session's forwarder took its grant, which an agent takes once; and
	// Registered that the gateway was told of the session, which the node's keeper holds it to
	// from then on.
	Granted    bool `json:"granted,omitempty"`
	Registered bool `json:"registered,omitempty"`
	// Ended says AWS answered TERMINATED for ID, which it may later stop answering at all: the
	// record keeps the proof, so a run settled late is never read again.
	Ended bool `json:"ended,omitempty"`
	// Releasing says its release was asked and the gateway told to forget it: nothing registers
	// it again, and a launch asked of its name finishes the release first.
	Releasing bool `json:"releasing,omitempty"`
}

var (
	tokenRe   = regexp.MustCompile(`^billet-[0-9a-f]{32}$`)
	recordRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}\.json$`)
	errNoName = errors.New("lambdamicrovm: a record names no instance")
)

// newToken is a client token of the run's own: 128 random bits, never derived from the session,
// since a token is spent for good and a session's next run needs another.
func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("lambdamicrovm: a client token: %w", err)
	}

	return "billet-" + hex.EncodeToString(b[:]), nil
}

func (r *record) check() error {
	switch {
	case r.Schema != recordSchema:
		return fmt.Errorf("lambdamicrovm: a run record of schema %d, which this billet does not read", r.Schema)
	case r.Name == "" || !recordRe.MatchString(r.Name+".json"):
		return errNoName
	case !tokenRe.MatchString(r.Token):
		return errors.New("lambdamicrovm: a run record's token is not one billet made")
	case r.Image == "" || r.ImageVersion == "" || r.MaxSeconds <= 0 || r.Payload == "":
		return errors.New("lambdamicrovm: a run record names no run whole")
	}

	if _, err := r.secret(); err != nil {
		return err
	}

	if _, err := r.credential(); err != nil {
		return err
	}

	return nil
}

func (r *record) secret() ([microvmbridge.SecretSize]byte, error) {
	var s [microvmbridge.SecretSize]byte

	b, err := hex.DecodeString(r.Secret)
	if err != nil || len(b) != len(s) {
		return s, errors.New("lambdamicrovm: a run record's bridge secret is not whole")
	}

	copy(s[:], b)

	return s, nil
}

func (r *record) credential() (microvmegress.Credential, error) {
	b, err := hex.DecodeString(r.Credential)
	if err != nil {
		return microvmegress.Credential{}, errors.New("lambdamicrovm: a run record's credential is not whole")
	}

	c, err := microvmegress.CredentialFromBytes(b)
	if err != nil {
		return microvmegress.Credential{}, fmt.Errorf("lambdamicrovm: a run record's credential: %w", err)
	}

	return c, nil
}

// records is the node's run records, one file a run under dir.
type records struct {
	dir string
	// opened, a test's alone, runs once the directory is opened and proved, before anything is read
	// relative to it.
	opened func()
}

func (rs records) path(name string) string { return filepath.Join(rs.dir, name+".json") }

// storeIDName is reserved in a records' directory for the identity a later release gives it (#2305), to tell
// a lost mount's directory from the one the node made: this one lists past it, so a node can roll
// back from that release, as an upgrade's probe may (#2263).
const storeIDName = "store-id"

// establishedName is the file under the node's state directory that says its run and build records'
// directories were made, written once both are: a start that finds it with either gone has lost
// what the node held, never found a node that held nothing (#2263). It is outside them, so a
// release that does not know it never reads it.
const establishedName = "lambda-microvm.established"

// remedy is what an operator does with a records' directory this node made and lost: reconcile by
// positive evidence, never a restore alone (a backup can predate a run), then start the node with
// none, which is then what it has.
func remedy(marker string) string {
	return "reconcile it by hand: prove in Lambda that every MicroVM this node ran is TERMINATED and every " +
		"image it asked has ended (a directory restored from a backup is not enough: the backup can predate " +
		"a run), then remove " + marker + " and both records' directories, and the node starts again holding none"
}

// owned refuses dir unless it is a directory, never a link, this account's alone.
func owned(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: the records' directory %s: %w", dir, err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("lambdamicrovm: %s is not this account's alone", dir)
	}

	return nil
}

// make makes the records' directory, root's alone.
func (rs records) make() error {
	if err := (durablefile.Installer{}).MkdirAll(rs.dir, 0o700); err != nil {
		return fmt.Errorf("lambdamicrovm: the records' directory: %w", err)
	}

	return owned(rs.dir)
}

// establish makes the records' directories the first time, and then says so; once said, each is
// proved there at every start and never made again, since its runs' MicroVMs may still be running
// with nothing left to name them. A node from before the marker has both directories or neither:
// both are adopted, never made, and one alone is a store already lost.
func establish(stateDir string, stores ...records) error {
	marker := filepath.Join(stateDir, establishedName)

	found, err := markerFound(marker)
	if err != nil {
		return err
	}

	if found {
		for _, rs := range stores {
			// PROVED, NEVER MADE: what is missing here was lost, and making it again would say the node
			// held nothing.
			dir, err := rs.open()
			if err != nil {
				return fmt.Errorf("%w; though this node made it (%s says so), so the runs and builds it held "+
					"cannot be accounted for: %s", err, marker, remedy(marker))
			}

			_ = dir.Close()

			if err := owned(rs.dir); err != nil {
				return err
			}
		}

		return nil
	}

	// THE SHARED PARENT IS NEVER A LINK, checked before anything is made through it: a store made in a
	// link's target would be refused at the next start as one already lost.
	for _, rs := range stores {
		if info, err := os.Lstat(filepath.Dir(rs.dir)); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("lambdamicrovm: the records' directories' parent %s is a link, never one this "+
				"node makes", filepath.Dir(rs.dir))
		}
	}

	var present []string

	for _, rs := range stores {
		switch _, err := os.Lstat(rs.dir); {
		case err == nil:
			present = append(present, rs.dir)
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("lambdamicrovm: the records' directory %s: %w", rs.dir, err)
		}
	}

	if len(present) != 0 && len(present) != len(stores) {
		return fmt.Errorf("lambdamicrovm: of the records' directories, only %s is there: a node from before %s "+
			"has both or neither, so one is already lost and what it held cannot be accounted for: %s",
			strings.Join(present, " and "), marker, remedy(marker))
	}

	for _, rs := range stores {
		// AN OLDER NODE'S DIRECTORIES ARE ADOPTED, never made: one gone since it was seen is an error,
		// never one made empty and said made.
		if len(present) == len(stores) {
			err = owned(rs.dir)
		} else {
			err = rs.make()
		}

		if err != nil {
			return err
		}

		// OPENED AS EVERY LATER READ OPENS IT before it is said made: a layout this start admits and
		// the next refuses (a linked parent) would pass an upgrade's probe and fail the real start.
		dir, err := rs.open()
		if err != nil {
			return err
		}

		_ = dir.Close()
	}

	if _, err := (durablefile.Installer{}).Install(stateDir, establishedName, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, `{"schema":1}`+"\n")

		return err
	}); err != nil {
		return fmt.Errorf("lambdamicrovm: say the records' directories were made: %w", err)
	}

	return nil
}

// markerFound reads the marker, never through a link, a FIFO or anything but a regular file: false
// only when no file is there. Any JSON object with a schema of 1 or more is one, so a node rolled back
// from a release that writes a later schema still finds it.
func markerFound(marker string) (bool, error) {
	body, err := regularfile.ReadFile(marker, 4096, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("lambdamicrovm: read %s: %w", marker, err)
	}

	var m struct {
		Schema int `json:"schema"`
	}

	if err := json.Unmarshal(body, &m); err != nil || m.Schema < 1 {
		return false, fmt.Errorf("lambdamicrovm: %s is not one billet wrote", marker)
	}

	return true, nil
}

// open opens the store's directory, never through a link, proved still linked, so every read made
// relative to the descriptor it answers is of that directory, whatever its path names meanwhile.
func (rs records) open() (*os.File, error) {
	// THE SHARED PARENT TOO, never through a link: billet makes it, and a link there to another
	// directory's empty stores would pass every check made below it.
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

	parent, err := unix.Open(filepath.Dir(rs.dir), flags, 0)
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: open the records' directories' parent %s, never through a "+
			"link: %w", filepath.Dir(rs.dir), err)
	}

	fd, err := unix.Openat(parent, filepath.Base(rs.dir), flags, 0)
	_ = unix.Close(parent)

	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, fmt.Errorf("lambdamicrovm: the records' directory %s is gone, so what it held cannot be told", rs.dir)
	case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
		return nil, fmt.Errorf("lambdamicrovm: %s is not a directory, so not the records' directory this node made", rs.dir)
	case err != nil:
		return nil, fmt.Errorf("lambdamicrovm: open the records' directory %s: %w", rs.dir, err)
	}

	dir := os.NewFile(uintptr(fd), rs.dir)

	if err := rs.linked(dir); err != nil {
		_ = dir.Close()

		return nil, err
	}

	return dir, nil
}

// linked proves dir, a descriptor of the store's directory, is still the directory its path names: one
// removed while it was open holds nothing, so nothing absent from it is absent from what the node
// holds.
func (rs records) linked(dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return fmt.Errorf("lambdamicrovm: the records' directory %s: %w", rs.dir, err)
	}

	// STILL WHAT ITS PATH NAMES, never a link: Linux says a removed directory by its link count, and
	// macOS keeps the count through an open descriptor, so both are asked.
	path, err := os.Lstat(rs.dir)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink == 0 || err != nil || !os.SameFile(info, path) {
		return fmt.Errorf("lambdamicrovm: the records' directory %s was removed or replaced while it was read, "+
			"so what it held cannot be told", rs.dir)
	}

	return nil
}

// openFile opens name in the store's directory, relative to its descriptor, never through a link, a
// FIFO or anything but a regular file: found false only when that directory, still linked, holds no
// such file.
func (rs records) openFile(name string) (*os.File, bool, error) {
	dir, err := rs.open()
	if err != nil {
		return nil, false, err
	}

	defer func() { _ = dir.Close() }()

	if rs.opened != nil {
		rs.opened()
	}

	f, _, err := regularfile.OpenAt(dir, name)
	if errors.Is(err, fs.ErrNotExist) {
		if err := rs.linked(dir); err != nil {
			return nil, false, err
		}

		return nil, false, nil
	}

	if err != nil {
		return nil, false, err
	}

	return f, true, nil
}

// put writes r whole, replacing what was there, and syncs it before it answers.
func (rs records) put(r *record) error {
	if err := r.check(); err != nil {
		return err
	}

	// THE SECRET AND THE CREDENTIAL ARE WRITTEN, to a file root's alone, 0600: a node that restarted
	// reaches its sessions and registers them again by them.
	body, err := json.Marshal(r) //nolint:gosec // the record is the one place they are kept, root's alone
	if err != nil {
		return fmt.Errorf("lambdamicrovm: encode %s's run record: %w", r.Name, err)
	}

	// NEVER ONE ITS READ REFUSES: a run launched on a record it cannot read back could not be settled.
	if len(body) > maxRecord {
		return fmt.Errorf("lambdamicrovm: %s's run record is %d bytes, past its bound of %d", r.Name, len(body), maxRecord)
	}

	if err := rs.install(r.Name+".json", body); err != nil {
		return fmt.Errorf("lambdamicrovm: keep %s's run record: %w", r.Name, err)
	}

	return nil
}

// install writes body whole as name in the store's directory, by its path, then reads it back
// through the proved directory: a write that landed anywhere else (a lost mount's directory beneath,
// another's) is an error before anything is asked on it, never a record the node then believes kept.
func (rs records) install(name string, body []byte) error {
	if _, err := (durablefile.Installer{}).Install(rs.dir, name, 0o600, func(w io.Writer) error {
		_, err := w.Write(body)

		return err
	}); err != nil {
		return err
	}

	f, found, err := rs.openFile(name)
	if err != nil {
		return err
	}

	if !found {
		return fmt.Errorf("lambdamicrovm: %s was written where %s cannot prove it", name, rs.dir)
	}

	got, err := regularfile.ReadAllLimited(f, filepath.Join(rs.dir, name), maxRecord)
	_ = f.Close()

	if err != nil || !bytes.Equal(got, body) {
		return fmt.Errorf("lambdamicrovm: %s does not read back from %s as written", name, rs.dir)
	}

	return nil
}

// unlink removes name from the store's proved directory, relative to its descriptor, an absent one
// already gone, and syncs that directory: never another directory's file of the same name.
func (rs records) unlink(name string) error {
	dir, err := rs.open()
	if err != nil {
		return err
	}

	defer func() { _ = dir.Close() }()

	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}

	return dir.Sync()
}

// get reads name's record: found false only when no file is there in the directory this node
// made; any other failure, a record not whole or another schema's among them, is an error, never
// absence.
func (rs records) get(name string) (*record, bool, error) {
	if !recordRe.MatchString(name + ".json") {
		return nil, false, fmt.Errorf("lambdamicrovm: %q names no instance billet makes", name)
	}

	f, found, err := rs.openFile(name + ".json")
	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's run record: %w", name, err)
	}

	if !found {
		return nil, false, nil
	}

	defer func() { _ = f.Close() }()

	body, err := io.ReadAll(io.LimitReader(f, maxRecord+1))
	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's run record: %w", name, err)
	}

	if len(body) > maxRecord {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's run record is past its bound", name)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	// ONE DOCUMENT AND NOTHING AFTER IT: More() reports an array's or an object's next element, and
	// passes a stray closing delimiter after the record.
	var r record
	if err := dec.Decode(&r); err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's run record is not one billet wrote", name)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's run record is not one billet wrote", name)
	}

	if err := r.check(); err != nil {
		return nil, false, err
	}

	if r.Name != name {
		return nil, false, fmt.Errorf("lambdamicrovm: %s's run record names %s", name, r.Name)
	}

	return &r, true, nil
}

// remove takes name's record away, an absent one already gone, and syncs the directory.
func (rs records) remove(name string) error {
	if err := rs.unlink(name + ".json"); err != nil {
		return fmt.Errorf("lambdamicrovm: remove %s's run record: %w", name, err)
	}

	return nil
}

// names is every record's name, in order. A file that is no record's name, or the
// directory unreadable or gone, is an error: a listing that left a run out would answer short,
// and New makes the directory before anything lists it, so its absence is a loss (#2263).
func (rs records) names() ([]string, error) {
	// THE DIRECTORY, never a link to another, which would list as holding nothing.
	dir, err := rs.open()
	if err != nil {
		return nil, err
	}

	defer func() { _ = dir.Close() }()

	if rs.opened != nil {
		rs.opened()
	}

	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: list the run records: %w", err)
	}

	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })

	var names []string

	for _, e := range entries {
		if durablefile.IsStagingName(e.Name()) || e.Name() == storeIDName {
			continue
		}

		if !e.Type().IsRegular() || !recordRe.MatchString(e.Name()) {
			return nil, fmt.Errorf("lambdamicrovm: %s holds %q, which is no run record", rs.dir, e.Name())
		}

		names = append(names, strings.TrimSuffix(e.Name(), ".json"))
	}

	// STILL LINKED once listed: one removed while it was open lists nothing.
	if err := rs.linked(dir); err != nil {
		return nil, err
	}

	slices.Sort(names)

	return names, nil
}
