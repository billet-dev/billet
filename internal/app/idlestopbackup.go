package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/idlestopmark"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/sealing"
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
	// configBody is what this controller read at configPath and runs on.
	configBody []byte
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

	// NOTHING MADE WHERE A LEDGER'S ARCHIVE MAY NOT BE, by the paths as they resolve: the parent
	// is proved before the archive's directory is made in it, and that directory after. ONE
	// SPELLING OF IT, the one the filesystem resolves to, for the proof, the archive and its
	// removal alike: a parent spelled through a link and "..", which a lexical cleaning reads as
	// another directory than the kernel does, would put the archive where neither was proved nor
	// removed.
	parent := b.tempDir
	if parent == "" {
		parent = os.TempDir()
	}

	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", fmt.Errorf("resolve the archive's parent directory: %w", err)
	}

	if parent, err = filepath.Abs(parent); err != nil {
		return "", fmt.Errorf("resolve the archive's parent directory: %w", err)
	}

	if err := parentPlace(parent, b.stateDir); err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp(parent, "billet-idle-stop-")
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
	if err := archivePlace(dir, b.stateDir); err != nil {
		return "", err
	}

	// THE IDENTITY THE CONTROLLER STARTED WITH, still on disk: an archive of another, or of none,
	// would back up a deployment its next start does not open.
	switch id, found, err := state.PeekDeploymentID(b.stateDir); {
	case err != nil:
		// NOT QUOTED: what is at the identity's name may be anything, a credential put there by
		// mistake among it, and this reason is logged.
		return "", errors.New("the deployment's identity could not be read as one")
	case !found:
		return "", errors.New("the deployment's identity is gone from its identity directory")
	case id != b.deployment:
		return "", fmt.Errorf("the identity directory now holds deployment %s, not %s, the one this controller "+
			"started with", id, b.deployment)
	}

	// THE CONFIG THIS CONTROLLER RUNS ON, still the file's: a file changed since it started is
	// one its next start reads instead, which this archive would not describe.
	if err := b.configUnchanged(); err != nil {
		return "", err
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
		ConfigBody: b.configBody, Snapshot: b.snapshot, Now: b.now, Hostname: b.hostname, Authority: lock,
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

	// AND STILL THE FILE'S once the archive is held, since the upload took time.
	if err := b.configUnchanged(); err != nil {
		return "", err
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

	// A RETIRED KEY FILE READ TO WRAP NOTHING is carried by no one and needed by nothing, as
	// `local backup` holds it.
	if slices.ContainsFunc(files, WaitedOn) {
		return ErrIdleBackupKeyFiles
	}

	return nil
}

// newIdleBackup is the backup a controller's idle stop takes of cfg's deployment, its ledger copied
// from db, its archive sent to cfg's backup.s3 with this host's own credentials.
func newIdleBackup(cfg *config.Config, configPath string, configBody []byte, deployment string, db *state.DB,
) *idleBackup {
	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	return &idleBackup{
		stateDir: cfg.Server.IdentityDir, deployment: deployment, configPath: configPath, configBody: configBody,
		snapshot: db.SnapshotInto,
		store:    func() (idleArchiveStore, error) { return archivestore.NewS3(*cfg.Backup.S3, awscreds.Default()) },
		now:      time.Now, hostname: host,
	}
}

// archivePlace refuses path, which exists, as a place for a ledger's archive: inside the identity
// directory or holding it, or where `local backup` refuses one (inside or holding the packaged
// key collection, inside a key archive, beside one), by the paths as they resolve.
func archivePlace(path, identityDir string) error {
	resolved, err := resolveExisting(path)
	if err != nil {
		return err
	}

	if err := disjoint(path, resolved, "the identity directory", []string{identityDir}); err != nil {
		return err
	}

	return CheckLedgerArchiveDestination(path, PackagedSealingKeyBackupDir)
}

// idleStopRefusal says why a control plane assembled with cfg and host may not stop its host idle,
// "" when it may: one that cannot take its host's authority, or whose config leaves something on
// the host, whichever way it was assembled (config.IdleWakeStoreRefusals).
func idleStopRefusal(cfg *config.Config, host Host) string {
	if host.IdleStopAccess == nil {
		return "cannot take its host's authority"
	}

	// WHERE THE CONVERGE GUARD LOOKS (#2329): it reads no configuration, so a stop is taken only by
	// a controller whose identity directory is the packaged one, where its record is written.
	if cfg.Server == nil || !idlestopmark.Packaged(cfg.Server.IdentityDir) {
		return "keeps its identity directory away from " + idlestopmark.ServerDir + ", the packaged server's, whose " +
			"record of an idle stop is the one the converge guard reads"
	}

	// WHAT ITS BACKUP ASSUMES: no App key to carry, and a ledger it copies through its own handle.
	if !cfg.ServesNoGitHub() {
		return "serves GitHub, whose App keys an idle stop's backup does not carry"
	}

	if cfg.Server.LedgerBackend() != config.StateSQLite {
		return "keeps its ledger on " + string(cfg.Server.LedgerBackend()) + ", which an idle stop's backup does not copy"
	}

	if errs := cfg.IdleWakeStoreRefusals(); len(errs) > 0 {
		return "leaves something on its host: " + errors.Join(errs...).Error()
	}

	return ""
}

// configUnchanged refuses a config file that no longer holds the bytes this controller read at its
// start, read as a bounded regular file so a FIFO cannot hold the stop's cordon. What it holds is
// never quoted.
func (b *idleBackup) configUnchanged() error {
	if b.configPath == "" {
		return nil
	}

	body, err := regularfile.ReadFile(b.configPath, idleConfigLimit, regularfile.Options{})
	if err != nil {
		return fmt.Errorf("read %s: %w", b.configPath, err)
	}

	if !bytes.Equal(body, b.configBody) {
		return fmt.Errorf("%s has changed since this controller started; it stops only on the config it runs, "+
			"so restart it", b.configPath)
	}

	return nil
}

// parentPlace refuses parent, which exists, as where a ledger's archive's directory is made: inside
// the identity directory, the packaged key collection or a key archive, by the paths as they
// resolve. A parent that holds one of them is no refusal, since the directory made in it is their
// sibling, which archivePlace then holds to the whole rule.
func parentPlace(parent, identityDir string) error {
	resolved, err := resolveExisting(parent)
	if err != nil {
		return err
	}

	for _, protected := range []string{identityDir, PackagedSealingKeyBackupDir} {
		p, err := resolveExisting(protected)
		if err != nil {
			return err
		}

		if inside(resolved, p) {
			return fmt.Errorf("%w: %s is inside %s, where a ledger's archive is never made", ErrKeyArchivePlacement,
				parent, protected)
		}
	}

	return notInsideKind(parent, resolved, sealing.ArchiveKind)
}
