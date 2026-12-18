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

// records is the node's run records, one file a run under dir, which holds the identity id the
// node gave it when it made it (#2263).
type records struct {
	dir string
	id  string
}

func (rs records) path(name string) string { return filepath.Join(rs.dir, name+".json") }

// storeIDName is the file in a records' directory that holds its identity: a directory without
// it, or with another, is not the one this node made (a lost mount's empty one, another's), so
// nothing absent from it is absent from what the node holds.
const storeIDName = "store-id"

// establishedName is the file under the node's state directory that names its run and build
// records' directories' identities, written once both are made: a start that finds it with either
// gone or another has lost what the node held, never found a node that held nothing (#2263).
const establishedName = "lambda-microvm.established"

// remedy is what an operator does with a records' directory this node made and lost.
func remedy(marker string) string {
	return "restore it from the node's backup, or reconcile it by hand: prove in Lambda that every MicroVM " +
		"this node ran is TERMINATED and every image it asked has ended, then remove " + marker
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

// make makes the records' directory, root's alone, and gives it an identity, keeping one it holds
// already; it answers the store with its identity.
func (rs records) make() (records, error) {
	if err := (durablefile.Installer{}).MkdirAll(rs.dir, 0o700); err != nil {
		return rs, fmt.Errorf("lambdamicrovm: the records' directory: %w", err)
	}

	if err := owned(rs.dir); err != nil {
		return rs, err
	}

	switch id, err := readStoreID(rs.dir); {
	case err == nil:
		rs.id = id

		return rs, nil
	case !errors.Is(err, fs.ErrNotExist):
		return rs, err
	}

	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return rs, fmt.Errorf("lambdamicrovm: an identity for %s: %w", rs.dir, err)
	}

	id := hex.EncodeToString(b[:])

	if _, err := (durablefile.Installer{}).Install(rs.dir, storeIDName, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, id)

		return err
	}); err != nil {
		return rs, fmt.Errorf("lambdamicrovm: give %s an identity: %w", rs.dir, err)
	}

	rs.id = id

	return rs, nil
}

// readStoreID reads dir's identity by its path, before the store is in use; fs.ErrNotExist only
// when no file is there.
func readStoreID(dir string) (string, error) {
	f, err := os.OpenFile(filepath.Join(dir, storeIDName), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}

	defer func() { _ = f.Close() }()

	return storeID(f)
}

// storeID reads one identity from f: 32 random bytes in lower-case hex, as make writes it.
func storeID(f io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		return "", fmt.Errorf("lambdamicrovm: read a records' directory's identity: %w", err)
	}

	if d, err := hex.DecodeString(string(b)); err != nil || len(d) != 32 {
		return "", errors.New("lambdamicrovm: a records' directory's identity is not one billet wrote")
	}

	return string(b), nil
}

// establish gives each store its identity. The first time it makes them and then names their
// identities in the marker; once named, each is proved by its own at every start and never made
// again, since its runs' MicroVMs may still be running with nothing left to name them. A node from
// before the marker has both directories or neither; one alone is a store already lost.
func establish(stateDir string, stores ...*records) error {
	marker := filepath.Join(stateDir, establishedName)

	ids, found, err := readMarker(marker)
	if err != nil {
		return err
	}

	if found {
		for _, rs := range stores {
			id, ok := ids[filepath.Base(rs.dir)]
			if !ok {
				return fmt.Errorf("lambdamicrovm: %s names no identity for %s", marker, rs.dir)
			}

			rs.id = id

			// PROVED, NEVER MADE: what is missing or another's here was lost, and making it again would
			// say the node held nothing.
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

	named := map[string]string{}

	for _, rs := range stores {
		made, err := rs.make()
		if err != nil {
			return err
		}

		*rs = made
		named[filepath.Base(rs.dir)] = made.id
	}

	body, err := json.Marshal(named)
	if err != nil {
		return err
	}

	if _, err := (durablefile.Installer{}).Install(stateDir, establishedName, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("lambdamicrovm: name the records' directories' identities: %w", err)
	}

	return nil
}

// readMarker reads the marker's identities, each a store's directory's base name and its identity;
// found false only when no file is there.
func readMarker(marker string) (map[string]string, bool, error) {
	f, err := os.OpenFile(marker, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s: %w", marker, err)
	}

	defer func() { _ = f.Close() }()

	body, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s: %w", marker, err)
	}

	var ids map[string]string
	if err := json.Unmarshal(body, &ids); err != nil || len(ids) == 0 {
		return nil, false, fmt.Errorf("lambdamicrovm: %s is not one billet wrote", marker)
	}

	return ids, true, nil
}

// open opens the store's directory, never through a link, and proves it the one this node made by
// its identity, read through the descriptor it answers, so every read made relative to that
// descriptor is of that directory, whatever its path names meanwhile.
func (rs records) open() (*os.File, error) {
	if rs.id == "" {
		return nil, fmt.Errorf("lambdamicrovm: %s was never given an identity", rs.dir)
	}

	fd, err := unix.Open(rs.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)

	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, fmt.Errorf("lambdamicrovm: the records' directory %s is gone, so what it held cannot be told", rs.dir)
	case errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR):
		return nil, fmt.Errorf("lambdamicrovm: %s is not a directory, so not the records' directory this node made", rs.dir)
	case err != nil:
		return nil, fmt.Errorf("lambdamicrovm: open the records' directory %s: %w", rs.dir, err)
	}

	dir := os.NewFile(uintptr(fd), rs.dir)

	idfd, err := unix.Openat(fd, storeIDName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		_ = dir.Close()

		return nil, fmt.Errorf("lambdamicrovm: %s holds no identity this node gave it (a lost mount's, or "+
			"another's), so what it held cannot be told: %w", rs.dir, err)
	}

	idf := os.NewFile(uintptr(idfd), storeIDName)
	id, err := storeID(idf)
	_ = idf.Close()

	if err != nil || id != rs.id {
		_ = dir.Close()

		return nil, fmt.Errorf("lambdamicrovm: %s holds another identity than this node gave it (a lost "+
			"mount's, or another's), so what it held cannot be told", rs.dir)
	}

	return dir, nil
}

// openFile opens name in the store's proved directory, never through a link: found false only
// when that directory holds no such file.
func (rs records) openFile(name string) (*os.File, bool, error) {
	dir, err := rs.open()
	if err != nil {
		return nil, false, err
	}

	defer func() { _ = dir.Close() }()

	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, err
	}

	return os.NewFile(uintptr(fd), filepath.Join(rs.dir, name)), true, nil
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

	if _, err := (durablefile.Installer{}).Install(rs.dir, r.Name+".json", 0o600, func(w io.Writer) error {
		_, err := w.Write(body)

		return err
	}); err != nil {
		return fmt.Errorf("lambdamicrovm: keep %s's run record: %w", r.Name, err)
	}

	return nil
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
	if err := os.Remove(rs.path(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lambdamicrovm: remove %s's run record: %w", name, err)
	}

	if err := (durablefile.Installer{}).SyncDirectory(rs.dir); err != nil {
		return fmt.Errorf("lambdamicrovm: remove %s's run record: %w", name, err)
	}

	return nil
}

// names is every record's name, in order. A file that is no record's name, or the
// directory unreadable or gone, is an error: a listing that left a run out would answer short,
// and New makes the directory before anything lists it, so its absence is a loss (#2263).
func (rs records) names() ([]string, error) {
	// THE DIRECTORY THIS NODE MADE, proved by its identity: a lost mount's empty one, or a link to
	// another, would list as holding nothing.
	dir, err := rs.open()
	if err != nil {
		return nil, err
	}

	defer func() { _ = dir.Close() }()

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

	slices.Sort(names)

	return names, nil
}
