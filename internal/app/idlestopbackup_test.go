package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/state/ledgertest"
	"github.com/billet-dev/billet/internal/wirecert"
)

// idleBucket is a bucket an idle stop's backup goes to: it refuses an occupied key, as S3's
// no-clobber put does, and can refuse every put or answer another manifest.
type idleBucket struct {
	mu       sync.Mutex
	objects  map[string][]byte
	refuse   error
	manifest []byte
}

func (b *idleBucket) Put(_ context.Context, key string, body []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.refuse != nil {
		return b.refuse
	}

	if _, ok := b.objects[key]; ok {
		return fmt.Errorf("%w: %s", deployarchive.ErrObjectExists, key)
	}

	b.objects[key] = append([]byte(nil), body...)

	return nil
}

func (b *idleBucket) Get(_ context.Context, key string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.manifest != nil && path.Base(key) == deployarchive.EntryManifest {
		return b.manifest, nil
	}

	body, ok := b.objects[key]
	if !ok {
		return nil, fmt.Errorf("no object %s", key)
	}

	return body, nil
}

func (b *idleBucket) Prefix(deployment string) string { return "billet/" + deployment + "/" }

// idleBackupRig is a commissioned deployment's identity directory and ledger, an allocator
// over it, the authority lock a stop would hold, and the backup a stop takes of it.
type idleBackupRig struct {
	dir, deployment string
	a               *alloc.Allocator
	lock            *wirecert.AuthorityLock
	bucket          *idleBucket
	backup          *idleBackup
	temp            string
}

func newIdleBackupRig(t *testing.T) *idleBackupRig {
	t.Helper()

	dir := ledgertest.Dir(t)

	db, err := state.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	t.Cleanup(func() { _ = db.Close() })

	deployment, err := state.DeploymentID(dir)
	if err != nil {
		t.Fatalf("DeploymentID: %v", err)
	}

	if _, err := wirecert.LoadOrCreateCA(dir, deployment); err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}

	tier := config.Tier{Label: "t", Provider: config.ProviderDocker, GuestOS: config.GuestLinux, VCPU: 2,
		Memory: 8 * config.GiB, Image: "ubuntu:24.04"}

	a, err := alloc.New(db, alloc.Limits{MaxVCPU: 16, MaxMemory: 64 * config.GiB}, []config.Tier{tier})
	if err != nil {
		t.Fatalf("alloc.New: %v", err)
	}

	lock, err := wirecert.LockAuthority(t.Context(), dir)
	if err != nil {
		t.Fatalf("LockAuthority: %v", err)
	}

	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})

	r := &idleBackupRig{dir: dir, deployment: deployment, a: a, lock: lock,
		bucket: &idleBucket{objects: map[string][]byte{}}, temp: t.TempDir()}

	r.backup = &idleBackup{
		stateDir: dir, deployment: deployment, snapshot: db.SnapshotInto,
		store:   func() (idleArchiveStore, error) { return r.bucket, nil },
		tempDir: r.temp, now: func() time.Time { return time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC) },
		hostname: "billet-control-01",
	}

	return r
}

// leftBehind is what the backup left in its temporary directory.
func (r *idleBackupRig) leftBehind(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(r.temp)
	if err != nil {
		t.Fatalf("read the temporary directory: %v", err)
	}

	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}

	return names
}

// AN IDLE STOP'S BACKUP IS THE BUCKET'S (#2256 part D): the whole deployment, under the
// stop's own lock, uploaded and proved held by the bucket's manifest, and nothing left on the
// disk the stop leaves behind.
func TestAnIdleStopsBackupIsProvedHeldByTheBucket(t *testing.T) {
	r := newIdleBackupRig(t)

	body := []byte("server:\n  listen: 127.0.0.1:7717\n")
	r.backup.configPath = filepath.Join(t.TempDir(), "billet.yaml")

	if err := os.WriteFile(r.backup.configPath, body, 0o600); err != nil {
		t.Fatal(err)
	}

	name, err := r.backup.take(t.Context(), r.lock)
	if err != nil {
		t.Fatalf("take: %v", err)
	}

	prefix := r.bucket.Prefix(r.deployment) + name

	if got := r.bucket.objects[path.Join(prefix, deployarchive.EntryConfig)]; !bytes.Equal(got, body) {
		t.Errorf("the bucket's %s is %q, want the config the controller started from", deployarchive.EntryConfig, got)
	}

	for _, entry := range []string{deployarchive.EntryManifest, deployarchive.EntryLedger} {
		if _, ok := r.bucket.objects[path.Join(prefix, entry)]; !ok {
			t.Errorf("the bucket holds no %s under %s: %v", entry, prefix, bucketKeys(r.bucket.objects))
		}
	}

	if left := r.leftBehind(t); len(left) != 0 {
		t.Errorf("the backup left %v on the host", left)
	}

	// A SECOND STOP'S BACKUP IS AN ARCHIVE OF ITS OWN, never an occupied prefix.
	r.backup.now = func() time.Time { return time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC) }

	again, err := r.backup.take(t.Context(), r.lock)
	if err != nil || again == name {
		t.Errorf("a second backup = %q, %v; want another archive than %q", again, err, name)
	}
}

func bucketKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

// WHAT THE STOP MAY NOT REST ON IS REFUSED, and nothing of it left on the host: a bucket that
// refuses, a manifest that is not the archive's, no lock, and a ledger that waits on a sealing key
// file, which never travels with it.
func TestAnIdleStopsBackupRefusesWhatItCannotProve(t *testing.T) {
	for name, tc := range map[string]struct {
		stage func(t *testing.T, r *idleBackupRig)
		lock  bool
		want  string
	}{
		"a bucket that refuses": {func(_ *testing.T, r *idleBackupRig) {
			r.bucket.refuse = errors.New("AccessDenied")
		}, true, "upload the archive"},
		"another manifest": {func(_ *testing.T, r *idleBackupRig) {
			r.bucket.manifest = []byte(`{"schema":3}`)
		}, true, "is not the archive's"},
		"no lock": {func(*testing.T, *idleBackupRig) {}, false, "needs the authority lock"},
		"a sealing key file": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			if _, _, _, err := MintSealingKey(t.Context(), r.a, r.dir, r.deployment, "test"); err != nil {
				t.Fatalf("MintSealingKey: %v", err)
			}
		}, true, ErrIdleBackupKeyFiles.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			r := newIdleBackupRig(t)
			tc.stage(t, r)

			lock := r.lock
			if !tc.lock {
				lock = nil
			}

			if got, err := r.backup.take(t.Context(), lock); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("take = %q, %v; want refused with %q", got, err, tc.want)
			}

			if left := r.leftBehind(t); len(left) != 0 {
				t.Errorf("the refused backup left %v on the host", left)
			}

			if name == "a sealing key file" && len(r.bucket.objects) != 0 {
				t.Errorf("a ledger waiting on a key file was uploaded: %v", bucketKeys(r.bucket.objects))
			}
		})
	}
}

// A KEY HELD IN KMS IS NO FILE, and a ledger sealed under one is backed up: the key is not the
// archive's to carry, and the ledger read is the archive's own copy, which names it.
func TestAnIdleStopsBackupCarriesALedgerSealedInKMS(t *testing.T) {
	withFakeKMS(t)

	r := newIdleBackupRig(t)

	if _, _, err := MintKMSSealingKey(t.Context(), r.a, r.dir, r.deployment, kmsKeyARN, "test", nil); err != nil {
		t.Fatalf("MintKMSSealingKey: %v", err)
	}

	name, err := r.backup.take(t.Context(), r.lock)
	if err != nil {
		t.Fatalf("take: %v", err)
	}

	// THE ARCHIVE'S OWN LEDGER NAMES THE KEY, read back from the bucket.
	dir := t.TempDir()
	prefix := r.bucket.Prefix(r.deployment) + name

	for key, body := range r.bucket.objects {
		rel, ok := strings.CutPrefix(key, prefix+"/")
		if !ok {
			continue
		}

		dest := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(dest, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	keys, dangling, archived, err := PeekArchivedSealingKeys(t.Context(), dir)
	if err != nil || !archived || len(dangling) != 0 || len(keys) != 1 || keys[0].Provider != alloc.SealingAWSKMS {
		t.Errorf("the bucket's archive names keys %+v (dangling %v, archived %v, %v), want the KMS key alone",
			keys, dangling, archived, err)
	}
}
