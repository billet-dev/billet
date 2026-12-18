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

// records is the node's run records, one file a run under dir.
type records struct {
	dir string
}

func (rs records) path(name string) string { return filepath.Join(rs.dir, name+".json") }

// ensure makes the records' directory, root's alone, and refuses one another account holds or
// may change.
func (rs records) ensure() error {
	if err := (durablefile.Installer{}).MkdirAll(rs.dir, 0o700); err != nil {
		return fmt.Errorf("lambdamicrovm: the run records' directory: %w", err)
	}

	info, err := os.Lstat(rs.dir)
	if err != nil {
		return fmt.Errorf("lambdamicrovm: the run records' directory: %w", err)
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("lambdamicrovm: %s is not this account's alone", rs.dir)
	}

	return nil
}

// establishedName is the file under the node's state directory that says its run and build
// records' directories were made, written once both are: a restart that finds it with either
// gone has lost what the node held, never a node that held nothing (#2263).
const establishedName = "lambda-microvm.established"

// establish makes the records' directories under stateDir the first time, and then says so; once
// said, a directory gone is an error at every start, never one made again empty, since its runs'
// MicroVMs may still be running with nothing left to name them.
func establish(stateDir string, stores ...records) error {
	marker := filepath.Join(stateDir, establishedName)

	switch _, err := os.Lstat(marker); {
	case err == nil:
		for _, rs := range stores {
			if info, err := os.Lstat(rs.dir); err != nil || !info.IsDir() {
				return fmt.Errorf("lambdamicrovm: %s is gone, though this node made it (%s says so): the runs "+
					"and builds it held cannot be accounted for; restore it, or remove %s once Lambda answers "+
					"none of this node's MicroVMs and images as in use", rs.dir, marker, marker)
			}
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("lambdamicrovm: read %s: %w", marker, err)
	}

	for _, rs := range stores {
		if err := rs.ensure(); err != nil {
			return err
		}
	}

	if _, err := (durablefile.Installer{}).Install(stateDir, establishedName, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, "the run and build records' directories were made here\n")

		return err
	}); err != nil {
		return fmt.Errorf("lambdamicrovm: record that the records' directories were made: %w", err)
	}

	return nil
}

// absentIn answers a file found absent under dir: absent only while dir itself is there, a
// directory; dir gone is an error, never every file in it absent (#2263).
func absentIn(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("lambdamicrovm: the records' directory %s is gone, so what it held cannot be told", dir)
	}

	return nil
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

// get reads name's record: found false only when no file is there in a directory that is; any
// other failure, a record not whole or another schema's among them, is an error, never absence.
func (rs records) get(name string) (*record, bool, error) {
	if !recordRe.MatchString(name + ".json") {
		return nil, false, fmt.Errorf("lambdamicrovm: %q names no instance billet makes", name)
	}

	f, err := os.OpenFile(rs.path(name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, absentIn(rs.dir)
	}

	if err != nil {
		return nil, false, fmt.Errorf("lambdamicrovm: read %s's run record: %w", name, err)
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
	entries, err := os.ReadDir(rs.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("lambdamicrovm: the records' directory %s is gone, so what it held cannot be told", rs.dir)
	}

	if err != nil {
		return nil, fmt.Errorf("lambdamicrovm: list the run records: %w", err)
	}

	var names []string

	for _, e := range entries {
		if durablefile.IsStagingName(e.Name()) {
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
