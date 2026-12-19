package nodeending

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
)

const (
	// CustodyFileName is where each recent node process's custody secret is kept (#2332):
	// root's alone, beside the ending record and under its lock, never in the record, which
	// `billet node ending show` prints.
	CustodyFileName = "custody-secrets.json"
	// CustodySchema is the custody file's format.
	CustodySchema = 1
	// maxCustody is how many processes' secrets the file keeps: a process's own and the newest
	// earlier ones a claim may name (nodeapi.MaxPredecessors).
	maxCustody = 33
	// custodySecretSize is a custody secret's length, nodeapi.CustodySecretSize.
	custodySecretSize = 32
)

// CustodySecret is a node process's custody secret (#2332): random bytes kept only in its host's
// custody file, whose SHA-256 the process registers with, and which a later process of the host
// presents to prove that a lease the earlier one was given is this host's own. A credential: it
// renders redacted wherever it is printed or logged, and only Reveal and Hash read it.
type CustodySecret struct {
	b [custodySecretSize]byte
}

// NewCustodySecret mints a custody secret.
func NewCustodySecret() (CustodySecret, error) {
	var s CustodySecret

	if _, err := rand.Read(s.b[:]); err != nil {
		return CustodySecret{}, fmt.Errorf("mint a custody secret: %w", err)
	}

	return s, nil
}

// IsZero reports whether s is no secret.
func (s CustodySecret) IsZero() bool { return s.b == [custodySecretSize]byte{} }

// Reveal is s in hex, for the one request that presents it (a custody claim).
func (s CustodySecret) Reveal() string { return hex.EncodeToString(s.b[:]) }

// Hash is the hex SHA-256 of s, which a process registers with.
func (s CustodySecret) Hash() string {
	sum := sha256.Sum256(s.b[:])

	return hex.EncodeToString(sum[:])
}

func (CustodySecret) String() string               { return "[redacted]" }
func (CustodySecret) GoString() string             { return "[redacted]" }
func (CustodySecret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }
func (CustodySecret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (CustodySecret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }

// Format renders the redaction whatever the verb.
func (CustodySecret) Format(f fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write is the caller's output problem.
	io.WriteString(f, "[redacted]")
}

// custodyEntry is one process's secret, named as its ending entry names it.
type custodyEntry struct {
	BootID    string    `json:"boot_id"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	Secret    string    `json:"secret"`
}

// custodyFile is the newest processes' secrets, oldest first.
type custodyFile struct {
	Schema  int            `json:"schema"`
	Entries []custodyEntry `json:"entries"`
}

// ErrCustodyReplaced is a custody file proved unusable, replaced by one holding this process's
// secret alone: its earlier processes' secrets are lost, which is how a host was before it kept
// any, and never a host that keeps none from then on.
var ErrCustodyReplaced = errors.New("the custody file was unusable and was replaced")

// errCustodyUnusable marks a custody file proved unusable: not a custody file, not its reader's own,
// readable or writable by anyone else, or not a regular file. A read that failed says none of
// those, and could-not-tell never replaces what may be good.
var errCustodyUnusable = errors.New("the custody file is unusable")

// Custody records s as this handle's process's custody secret, and answers the secrets of the
// newest earlier node processes on this host, newest first, at most limit (#2332). Called once a
// process, as its entry begins: its own secret is recorded after the earlier ones are read, so it
// is never among them. A file proved unusable (not its reader's own, readable or writable by
// anyone else, not a regular file, or not a custody file) is replaced and answered with
// ErrCustodyReplaced and no earlier secrets; one that could not be read, or written, is an error,
// and nothing is written over it.
//
// EVERY EARLIER PROCESS IT ANSWERS HAS ENDED: a node holds its state directory's lock, beside which
// this file lives, for its whole life, so the process recording here began only once every earlier
// one had let it go. Its secrets prove a lease the host's own, never one a live process still holds.
// That rests on the lock: a copy of a state directory run beside its original, which only
// allow_unlocked_deployment permits and warns of, could hold a live process's secret.
func (h *Handle) Custody(s CustodySecret, limit int) ([]CustodySecret, error) {
	if s.IsZero() {
		return nil, errors.New("record a custody secret: the secret is empty")
	}

	unlock, err := lock(h.dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	file, unread := readCustody(h.dir)
	if unread != nil && !errors.Is(unread, errCustodyUnusable) {
		return nil, unread
	}

	var earlier []CustodySecret

	for i := len(file.Entries) - 1; unread == nil && i >= 0 && len(earlier) < limit; i-- {
		secret, ok := parseSecret(file.Entries[i].Secret)
		if !ok {
			unread = fmt.Errorf("%w: %s holds a custody secret that is not one", errCustodyUnusable,
				filepath.Join(h.dir, CustodyFileName))
		}

		earlier = append(earlier, secret)
	}

	if unread != nil {
		file, earlier = custodyFile{}, nil
	}

	file.Schema = CustodySchema
	file.Entries = append(file.Entries, custodyEntry{
		BootID: h.key.BootID, PID: h.key.PID, StartedAt: h.key.StartedAt, Secret: s.Reveal(),
	})

	if n := len(file.Entries); n > maxCustody {
		file.Entries = file.Entries[n-maxCustody:]
	}

	if _, err := (durablefile.Installer{}).Install(h.dir, CustodyFileName, 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(file)
	}); err != nil {
		return nil, fmt.Errorf("record this process's custody secret: %w", err)
	}

	if unread != nil {
		return nil, fmt.Errorf("%w: %w", ErrCustodyReplaced, unread)
	}

	return earlier, nil
}

// readCustody reads the custody file in dir, owned by its reader and writable by no one else; a
// missing file is none.
func readCustody(dir string) (custodyFile, error) {
	path := filepath.Join(dir, CustodyFileName)

	f, info, err := openCustody(path, regularfile.Options{NoFollow: true})
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return custodyFile{Schema: CustodySchema}, nil
	case err != nil:
		return custodyFile{}, unopened(path, err)
	}
	defer func() { _ = f.Close() }()

	if err := ownedByReader(info); err != nil {
		return custodyFile{}, fmt.Errorf("%w: %s: %w", errCustodyUnusable, path, err)
	}

	// A CREDENTIAL ANYONE ELSE COULD READ IS ONE ANOTHER PROCESS MAY HOLD.
	if info.Mode().Perm()&0o077 != 0 {
		return custodyFile{}, fmt.Errorf("%w: %s is readable by others (mode %o)", errCustodyUnusable, path,
			info.Mode().Perm())
	}

	body, err := regularfile.ReadAllLimited(f, path, maxBytes)
	switch {
	case errors.Is(err, regularfile.ErrTooLarge):
		return custodyFile{}, fmt.Errorf("%w: %s: %w", errCustodyUnusable, path, err)
	case err != nil:
		return custodyFile{}, fmt.Errorf("read %s: %w", path, err)
	}

	var file custodyFile
	if err := json.Unmarshal(body, &file); err != nil {
		return custodyFile{}, fmt.Errorf("%w: %s is not a custody file: %w", errCustodyUnusable, path, err)
	}

	// A NEWER SCHEMA IS A NEWER BUILD'S, which a downgrade must not destroy: could-not-tell.
	switch {
	case file.Schema > CustodySchema:
		return custodyFile{}, fmt.Errorf("%s has schema %d, newer than this build's %d", path, file.Schema,
			CustodySchema)
	case file.Schema != CustodySchema:
		return custodyFile{}, fmt.Errorf("%w: %s has schema %d, want %d", errCustodyUnusable, path, file.Schema,
			CustodySchema)
	}

	return file, nil
}

// openCustody opens the custody file; a test fails it as a transient error would.
var openCustody = regularfile.Open

// unopened classifies a custody file that could not be opened by what the path itself says, read
// under the record's lock (#2332): not a regular file (a link, a FIFO), not its reader's own, or
// readable or writable by others is unusable, and replaced; a directory, which no rename replaces,
// and a regular file of its own that merely failed to open are could-not-tell, and kept.
func unopened(path string, err error) error {
	st, lerr := os.Lstat(path)
	switch {
	case lerr != nil, st.IsDir():
		return fmt.Errorf("read %s: %w", path, err)
	case !st.Mode().IsRegular():
		return fmt.Errorf("%w: %s is not a regular file: %w", errCustodyUnusable, path, err)
	case st.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%w: %s is readable by others (mode %o)", errCustodyUnusable, path, st.Mode().Perm())
	}

	if oerr := ownedByReader(st); oerr != nil {
		return fmt.Errorf("%w: %s: %w", errCustodyUnusable, path, oerr)
	}

	return fmt.Errorf("read %s: %w", path, err)
}

// parseSecret reads a secret's hex.
func parseSecret(s string) (CustodySecret, bool) {
	var secret CustodySecret

	if len(s) != hex.EncodedLen(custodySecretSize) {
		return CustodySecret{}, false
	}

	if _, err := hex.Decode(secret.b[:], []byte(s)); err != nil || secret.IsZero() {
		return CustodySecret{}, false
	}

	return secret, true
}
