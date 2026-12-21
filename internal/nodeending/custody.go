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
	// maxKept is how many kept entries the file holds at most (#2391), beside the newest maxCustody: a
	// process that became a proved holder keeps its secret past any number of later starts, until this
	// many newer ones are kept.
	maxKept = 16
	// MaxAnswered is how many earlier secrets Custody may answer: every kept entry and every other one the
	// file holds but this process's own. A claim presents them maxPredecessors at a time.
	MaxAnswered = maxKept + maxCustody - 1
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

// custodyEntry is one process's secret, named as its ending entry names it. Kept is a process that
// may have become a proved custody claim's holder (#2391): a later process of the host proves it ended
// only by its secret, so its entry outlives the newest maxCustody's rotation. A build before #2391 drops
// the field, and the entry rotates as any other.
type custodyEntry struct {
	BootID    string    `json:"boot_id"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	Secret    string    `json:"secret"`
	Kept      bool      `json:"kept,omitempty"`
}

// trimCustody keeps the newest maxKept kept entries and, apart from them, the newest maxCustody unkept
// ones, so kept entries never shorten how many starts back an unkept secret is answered; oldest first as
// entries are. It answers how many kept entries it dropped.
func trimCustody(entries []custodyEntry) ([]custodyEntry, int) {
	keep := make([]bool, len(entries))
	kept, unkept := 0, 0

	for i := len(entries) - 1; i >= 0; i-- {
		switch {
		case entries[i].Kept && kept < maxKept:
			keep[i] = true
			kept++
		case !entries[i].Kept && unkept < maxCustody:
			keep[i] = true
			unkept++
		}
	}

	out := make([]custodyEntry, 0, kept+unkept)
	dropped := 0

	for i, e := range entries {
		switch {
		case keep[i]:
			out = append(out, e)
		case e.Kept:
			dropped++
		}
	}

	return out, dropped
}

// presented is the order a claim names the file's secrets in: the kept entries first, newest first,
// then the rest, newest first, so a proved holder's secret is among the at most limit a claim names.
func presented(entries []custodyEntry) []custodyEntry {
	out := make([]custodyEntry, 0, len(entries))

	for _, kept := range []bool{true, false} {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Kept == kept {
				out = append(out, entries[i])
			}
		}
	}

	return out
}

// custodyFile is the newest processes' secrets, oldest first, and how many kept entries a full set of
// them has dropped and when the last was (#2391), which `billet check` names: a lease fenced to such a
// process can no longer be exited by a later one. A downgrade to a build before #2391 rewrites the file
// without either, so every kept entry is then one of the newest maxCustody's like any other.
type custodyFile struct {
	Schema        int            `json:"schema"`
	Entries       []custodyEntry `json:"entries"`
	DroppedKept   int            `json:"dropped_kept,omitempty"`
	LastDroppedAt *time.Time     `json:"last_dropped_at,omitempty"`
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

	// KEPT ENTRIES FIRST (#2391), so a proved holder's secret is presented however many starts came after.
	for _, e := range presented(file.Entries) {
		if unread != nil || len(earlier) >= limit {
			break
		}

		secret, ok := parseSecret(e.Secret)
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

	// ITS OWN ENTRY IS UNKEPT AND NEWEST, so this trim never drops a kept one: only KeepCustody adds one.
	file.Entries, _ = trimCustody(file.Entries)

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

// KeepCustody marks this handle's process's custody entry kept (#2391): the process is about to make a
// proved custody claim, which may make it a lease's proved holder, so a later process of the host proves it
// ended only by its secret, which must outlive any number of later starts. Kept before the claim is sent,
// so it is durable before any fence can move to the process; idempotent. A file that cannot be read, or
// that holds no entry of this process (its Custody was never recorded, or the file was replaced since), is
// an error, and nothing is written.
func (h *Handle) KeepCustody() error {
	unlock, err := lock(h.dir)
	if err != nil {
		return err
	}
	defer unlock()

	file, err := readCustody(h.dir)
	if err != nil {
		return fmt.Errorf("keep this process's custody secret: %w", err)
	}

	found := false

	for i := range file.Entries {
		e := &file.Entries[i]
		if e.BootID == h.key.BootID && e.PID == h.key.PID && e.StartedAt.Equal(h.key.StartedAt) {
			if e.Kept {
				return nil
			}

			e.Kept, found = true, true
		}
	}

	if !found {
		return errors.New("keep this process's custody secret: the custody file holds no entry of this process")
	}

	var dropped int

	file.Entries, dropped = trimCustody(file.Entries)
	if dropped > 0 {
		now := h.now().UTC()
		file.DroppedKept += dropped
		file.LastDroppedAt = &now
	}

	if _, err := (durablefile.Installer{}).Install(h.dir, CustodyFileName, 0o600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(file)
	}); err != nil {
		return fmt.Errorf("keep this process's custody secret: %w", err)
	}

	if dropped > 0 {
		return fmt.Errorf("%w: %d kept, the most a host keeps", ErrKeptDropped, maxKept)
	}

	return nil
}

// ErrKeptDropped is a kept entry dropped because the host keeps no more (#2391): a lease fenced to that
// process can no longer be exited by a later process of the host, only by an operator.
var ErrKeptDropped = errors.New("an earlier proved holder's custody secret was dropped")

// KeptDropped is how many kept entries a custody file has dropped, and when the last was (#2391).
type KeptDropped struct {
	Count int
	Last  time.Time
}

// CustodyDropped reads how many kept entries the custody file in dir has dropped, and when the last was
// (#2391), for `billet check`; a missing file has dropped none, and one that cannot be read is an error.
func CustodyDropped(dir string) (KeptDropped, error) {
	file, err := readCustody(dir)
	if err != nil {
		return KeptDropped{}, err
	}

	out := KeptDropped{Count: file.DroppedKept}
	if file.LastDroppedAt != nil {
		out.Last = *file.LastDroppedAt
	}

	return out, nil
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
