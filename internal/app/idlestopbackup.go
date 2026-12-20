package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/wirecert"
)

// idleArchiveStore is the bucket an idle stop's backup goes to: it puts, gets and names a
// deployment's prefix, and deletes nothing (internal/archivestore).
type idleArchiveStore interface {
	deployarchive.ObjectStore
	Prefix(deployment string) string
}

// idleBackup is the archive a browser deployment's idle stop takes of its control plane before
// its host stops (#2256 part D): the ledger, the identity and the node-wire authority, as
// `billet local backup` takes them, written by this controller under the authority lock its stop
// holds and sent to `backup.s3`.
//
// THE BUCKET IS THE BACKUP. The archive is written under this process's own temporary directory,
// which the server's sandbox lets it write and no other process sees, uploaded, and proved held by
// the bucket's own copy of its manifest, compared by digest; then the local copy goes, since a
// copy on the disk the stop leaves behind protects nothing. Any failure is the stop's to refuse.
//
// ONLY A LEDGER WHOSE KEYS ARE NOT FILES. A sealing key file never travels with the ledger it
// opens (#1024), and the stop takes no keys archive, so a ledger that waits on one is not backed up
// here and its host does not stop: what it seals would be lost with the host. A key held in KMS is
// no file and needs none.
type idleBackup struct {
	stateDir, deployment, configPath string
	// snapshot writes a consistent copy of the ledger to an absolute path (state.DB.SnapshotInto).
	snapshot func(ctx context.Context, path string) error
	// store builds the bucket the archive goes to.
	store func() (idleArchiveStore, error)
	// tempDir is where the archive is written, "" for the process's own temporary directory.
	tempDir  string
	now      func() time.Time
	hostname string
	// remove removes the archive's directory once it is uploaded or refused (os.RemoveAll).
	remove func(string) error
	// maxEntry bounds every entry the bucket is to hold, archivestore.MaxObject when zero.
	maxEntry int64
}

// idleConfigLimit bounds the config file a stop's backup reads, as an archive bounds every
// entry but the ledger.
const idleConfigLimit = 1 << 20

// ErrIdleBackupKeyFiles is a ledger whose sealing keys an idle stop's backup cannot carry.
var ErrIdleBackupKeyFiles = errors.New("the ledger waits on sealing keys held in files, which never travel with " +
	"it and which an idle stop does not archive; the host stays up")

// take writes, uploads and proves the archive under lock, the authority lock the stop holds,
// answering its name.
func (b *idleBackup) take(ctx context.Context, lock *wirecert.AuthorityLock) (string, error) {
	if lock == nil {
		return "", errors.New("an idle stop's backup needs the authority lock its stop holds")
	}

	dir, err := os.MkdirTemp(b.tempDir, "billet-idle-stop-")
	if err != nil {
		return "", fmt.Errorf("make the archive's directory: %w", err)
	}

	name, err := b.takeInto(ctx, lock, dir)

	// GONE WHATEVER HAPPENED, and a copy that could not be removed fails the backup: once proved
	// held the bucket is the backup, a copy not proved held is no backup the stop may rest on, and
	// a copy left holds the ledger and the authority's key on a disk the stop leaves behind.
	remove := b.remove
	if remove == nil {
		remove = os.RemoveAll
	}

	if rerr := remove(dir); rerr != nil {
		return "", errors.Join(err, fmt.Errorf("remove the archive's copy on this host: %w", rerr))
	}

	return name, err
}

// takeInto is take's work in dir, the archive's directory, which take removes.
func (b *idleBackup) takeInto(ctx context.Context, lock *wirecert.AuthorityLock, dir string) (string, error) {
	// NEVER INSIDE THE IDENTITY DIRECTORY, by the paths as they resolve, whatever links lead there.
	resolved, err := resolveExisting(dir)
	if err != nil {
		return "", err
	}

	if err := disjoint(dir, resolved, "the identity directory", []string{b.stateDir}); err != nil {
		return "", err
	}

	var body []byte

	if b.configPath != "" {
		// A REGULAR FILE, BOUNDED, and opened without waiting on a FIFO: the stop holds its cordon
		// meanwhile.
		if body, err = regularfile.ReadFile(b.configPath, idleConfigLimit, regularfile.Options{}); err != nil {
			return "", fmt.Errorf("read %s: %w", b.configPath, err)
		}

		// THE BYTES ARCHIVED ARE A CONFIG, as `local backup` holds them; what the parser said of
		// them is not repeated, since it may quote them.
		if _, err := config.ParseUnvalidated(b.configPath, body); err != nil {
			return "", fmt.Errorf("%s no longer reads as a billet config", b.configPath)
		}
	}

	// THE AUTHORITY, MADE ONLY WHERE THERE IS NONE AT ALL: a control plane that serves its node
	// wire on loopback alone never reads one, and an archive holds one. One controller holds this
	// SQLite ledger and adopted any authority its identity store kept before it scheduled, so this
	// mints no rival; a half-written authority is refused, never replaced.
	if _, err := wirecert.LoadOrCreateCA(b.stateDir, b.deployment); err != nil {
		return "", fmt.Errorf("read the node wire's authority: %w", err)
	}

	m, err := deployarchive.Write(ctx, deployarchive.BackupRequest{
		Dest: dir, StateDir: b.stateDir, ConfigPath: b.configPath, DeploymentID: b.deployment, NoGitHub: true,
		ConfigBody: body, Snapshot: b.snapshot, Now: b.now, Hostname: b.hostname, Authority: lock,
	})
	if err != nil {
		return "", fmt.Errorf("write the archive: %w", err)
	}

	// WHAT THE BUCKET HOLDS IS WHAT A RESTORE CAN FETCH: an entry past the store's bound would
	// upload and then fail the restore it is for.
	limit := b.maxEntry
	if limit == 0 {
		limit = archivestore.MaxObject
	}

	for _, f := range m.Files {
		if f.Size > limit {
			return "", fmt.Errorf("the archive's %s is %d bytes, more than a restore fetches (%d)", f.Path, f.Size,
				limit)
		}
	}

	if err := keysTravelApart(ctx, dir); err != nil {
		return "", err
	}

	store, err := b.store()
	if err != nil {
		return "", fmt.Errorf("open backup.s3: %w", err)
	}

	a, err := deployarchive.Open(ctx, dir)
	if err != nil {
		return "", fmt.Errorf("read the archive back: %w", err)
	}

	prefix := store.Prefix(b.deployment) + a.Name()

	if _, err := deployarchive.Upload(ctx, a, store, prefix); err != nil {
		return "", fmt.Errorf("upload the archive to %s: %w", prefix, err)
	}

	// A RETURNED UPLOAD IS NOT PROOF: the bucket's own manifest, by digest, is.
	id, err := deployarchive.ReadIdentity(dir)
	if err != nil {
		return "", fmt.Errorf("read the archive's manifest: %w", err)
	}

	switch held, err := id.HeldBy(ctx, store, prefix); {
	case err != nil:
		return "", fmt.Errorf("read the bucket's copy of the archive back: %w", err)
	case !held:
		return "", fmt.Errorf("the bucket's manifest at %s is not the archive's", prefix)
	}

	return a.Name(), nil
}

// keysTravelApart refuses an archive whose ledger copy waits on a sealing key held in a file, or
// wraps a data key under a key it does not register, read from the archive's own copy of the
// ledger, never the live one, which may name a key the copy does not.
func keysTravelApart(ctx context.Context, dir string) error {
	keys, dangling, archived, err := PeekArchivedSealingKeys(ctx, dir)

	switch {
	case err != nil:
		return fmt.Errorf("read the archived ledger's sealing keys: %w", err)
	case !archived:
		return errors.New("the archive holds no copy of the ledger to read its sealing keys from")
	case len(dangling) > 0:
		return fmt.Errorf("the ledger wraps data keys under keys it does not register (%s): no archive holds what "+
			"opens them; the host stays up", strings.Join(dangling, ", "))
	}

	files, err := LocalSealingKeys(keys)
	if err != nil {
		return fmt.Errorf("read the ledger's sealing keys: %w", err)
	}

	if len(files) > 0 {
		return ErrIdleBackupKeyFiles
	}

	return nil
}

// newIdleBackup is the backup a controller's idle stop takes of cfg's deployment, its ledger copied
// from db, its archive sent to cfg's backup.s3 with this host's own credentials.
func newIdleBackup(cfg *config.Config, configPath, deployment string, db *state.DB) *idleBackup {
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	return &idleBackup{
		stateDir: cfg.Server.IdentityDir, deployment: deployment, configPath: configPath, snapshot: db.SnapshotInto,
		store: func() (idleArchiveStore, error) { return archivestore.NewS3(*cfg.Backup.S3, awscreds.Default()) },
		now:   time.Now, hostname: host,
	}
}
