package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/deployarchive"
	"github.com/billet-dev/billet/internal/idlestopmark"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/sealing"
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
	// onPut runs once, at the first put.
	onPut func()
}

func (b *idleBucket) Put(_ context.Context, key string, body []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.refuse != nil {
		return b.refuse
	}

	if b.onPut != nil {
		b.onPut()
		b.onPut = nil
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

	// NO AUTHORITY: a control plane serving its node wire on loopback alone never makes one.
	if _, err := os.Lstat(wirecert.AuthorityPath(dir, "ca.crt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the seeded ledger already holds an authority (%v), so nothing tests a loopback plane's", err)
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

	body := []byte(idleConfig(r.dir))
	r.backup.configPath, r.backup.configBody = filepath.Join(t.TempDir(), "billet.yaml"), body

	if err := os.WriteFile(r.backup.configPath, body, 0o600); err != nil {
		t.Fatal(err)
	}

	name, err := r.backup.take(t.Context(), r.lock)
	if err != nil {
		t.Fatalf("take: %v", err)
	}

	prefix := r.bucket.Prefix(r.deployment) + name

	// THE AUTHORITY IS MADE AND CARRIED, for a plane that never served one.
	if _, err := os.Lstat(wirecert.AuthorityPath(r.dir, "ca.crt")); err != nil {
		t.Errorf("the backup made no authority to carry: %v", err)
	}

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
		"a half-written authority": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			if _, err := wirecert.LoadOrCreateCA(r.dir, r.deployment); err != nil {
				t.Fatal(err)
			}

			if err := os.Remove(wirecert.AuthorityPath(r.dir, "ca.crt")); err != nil {
				t.Fatal(err)
			}
		}, true, "read the node wire's authority"},
		// ABOVE EVERY SMALL ENTRY AND BELOW THE LEDGER, so it is the ledger refused.
		"an entry past what a restore fetches": {func(_ *testing.T, r *idleBackupRig) {
			r.backup.maxEntry = 64 << 10
		}, true, "the archive's " + deployarchive.EntryLedger + " is "},
		"an identity gone since the controller started": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			if err := os.Remove(filepath.Join(r.dir, "deployment-id")); err != nil {
				t.Fatal(err)
			}
		}, true, "identity is gone"},
		"another identity since the controller started": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			r.backup.deployment = "0123456789abcdef0123456789abcdef"
		}, true, "not 0123456789abcdef0123456789abcdef"},
		"a config changed since the controller started": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			r.backup.configPath, r.backup.configBody = filepath.Join(t.TempDir(), "billet.yaml"), []byte(idleConfig(r.dir))
			if err := os.WriteFile(r.backup.configPath, []byte("server: hush\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true, "has changed since this controller started"},
		"a config changed while the archive was uploaded": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			body := []byte(idleConfig(r.dir))
			r.backup.configPath, r.backup.configBody = filepath.Join(t.TempDir(), "billet.yaml"), body

			if err := os.WriteFile(r.backup.configPath, body, 0o600); err != nil {
				t.Fatal(err)
			}

			r.bucket.onPut = func() {
				if err := os.WriteFile(r.backup.configPath, []byte("server: hush\n"), 0o600); err != nil {
					t.Error(err)
				}
			}
		}, true, "has changed since this controller started"},
		"a config that is not a regular file": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			r.backup.configPath, r.backup.configBody = t.TempDir(), []byte(idleConfig(r.dir))
		}, true, regularfile.ErrNotRegular.Error()},
		"an identity that is no identity": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			if err := os.WriteFile(filepath.Join(r.dir, "deployment-id"), []byte("hush\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true, "could not be read as one"},
		"a temporary directory inside a key archive": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			keys := t.TempDir()
			if err := os.WriteFile(filepath.Join(keys, "manifest.json"), []byte(`{"kind":"`+sealing.ArchiveKind+`"}`),
				0o600); err != nil {
				t.Fatal(err)
			}

			r.backup.tempDir = keys
		}, true, "an archive of the other kind"},
		"a temporary directory that leads into the identity directory": {func(t *testing.T, r *idleBackupRig) {
			t.Helper()

			link := filepath.Join(t.TempDir(), "tmp")
			if err := os.Symlink(r.dir, link); err != nil {
				t.Fatal(err)
			}

			r.backup.tempDir = link
			r.backup.remove = func(dir string) error {
				t.Errorf("an archive's directory %s was made under a parent that leads into the identity directory", dir)

				return os.RemoveAll(dir)
			}
		}, true, "where a ledger's archive is never made"},
		"a copy that could not be removed": {func(_ *testing.T, r *idleBackupRig) {
			r.backup.remove = func(dir string) error {
				return errors.Join(os.RemoveAll(dir), errors.New("device busy"))
			}
		}, true, "remove the archive's copy on this host"},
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

			got, err := r.backup.take(t.Context(), lock)
			if err == nil || got != "" || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("take = %q, %v; want refused with %q", got, err, tc.want)
			}

			if strings.Contains(err.Error(), "hush") {
				t.Errorf("the refusal quotes the config: %v", err)
			}

			left, err := os.ReadDir(r.dir)
			if err != nil {
				t.Fatal(err)
			}

			if slices.ContainsFunc(left, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), "billet-idle-stop-") }) {
				t.Errorf("the backup left an archive in the identity directory")
			}

			if left := r.leftBehind(t); len(left) != 0 {
				t.Errorf("the refused backup left %v on the host", left)
			}

			if !slices.Contains([]string{"a bucket that refuses", "another manifest", "a copy that could not be removed",
				"a config changed while the archive was uploaded"}, name) && len(r.bucket.objects) != 0 {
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

// idleConfig is a valid config of a deployment that serves no GitHub, whose identity directory is
// dir.
func idleConfig(dir string) string {
	return "server:\n  listen: 127.0.0.1:7717\n  state_dir: " + dir + "\n  max_vcpu: 8\n  max_memory: 32GiB\n" +
		"  jobs: false\n"
}

// A RETIRED KEY FILE THAT WRAPS NOTHING IS NO KEY THE LEDGER WAITS ON: a deployment that moved
// into KMS and retired its file is backed up, as `local backup` holds it.
func TestAnIdleStopsBackupPassesOverARetiredKeyFile(t *testing.T) {
	withFakeKMS(t)

	r := newIdleBackupRig(t)
	cfg := &config.Config{Server: &config.ServerConfig{IdentityDir: r.dir}}

	file, _, _, err := MintSealingKey(t.Context(), r.a, r.dir, r.deployment, "test")
	if err != nil {
		t.Fatalf("MintSealingKey: %v", err)
	}

	if _, _, err := RotateToKMSSealingKey(t.Context(), r.a, SealingRing(t.Context(), cfg, r.deployment, r.a), r.dir,
		kmsKeyARN, "test", nil); err != nil {
		t.Fatalf("RotateToKMSSealingKey: %v", err)
	}

	// STILL WAITED ON before it is retired, as the previous key.
	if _, err := r.backup.take(t.Context(), r.lock); !errors.Is(err, ErrIdleBackupKeyFiles) {
		t.Fatalf("a previous key file: %v, want ErrIdleBackupKeyFiles", err)
	}

	if _, err := RetireSealingKey(t.Context(), r.a, r.dir, r.deployment, file, "test"); err != nil {
		t.Fatalf("RetireSealingKey: %v", err)
	}

	if _, err := r.backup.take(t.Context(), r.lock); err != nil {
		t.Errorf("a retired key file that wraps nothing kept the backup: %v", err)
	}
}

// ONE SPELLING OF THE ARCHIVE'S PLACE: a parent spelled through a link and "..", which a lexical
// cleaning reads as another directory than the kernel does, still has the archive made, written
// and removed in the one directory the filesystem resolves it to, and nothing is left in either.
func TestAnIdleStopsBackupLeavesNothingUnderAParentSpelledThroughALink(t *testing.T) {
	r := newIdleBackupRig(t)

	scratch, other := t.TempDir(), t.TempDir()
	child := filepath.Join(other, "child")

	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(child, filepath.Join(scratch, "link")); err != nil {
		t.Fatal(err)
	}

	r.backup.tempDir = filepath.Join(scratch, "link") + "/.."

	if _, err := r.backup.take(t.Context(), r.lock); err != nil {
		t.Fatalf("take: %v", err)
	}

	for _, dir := range []string{scratch, other} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}

		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "billet-idle-stop-") {
				t.Errorf("the backup left %s in %s", e.Name(), dir)
			}
		}
	}
}

// THE ASSEMBLY HOLDS THE SAME RULE AS THE CONFIG: a control plane assembled in code, whatever its
// config says, stops its host only where it can take its authority and leaves nothing on it.
func TestAnIdleStopIsAssembledOnlyWhereNothingStaysOnItsHost(t *testing.T) {
	t.Parallel()

	access := func(context.Context, string) (func() error, *wirecert.AuthorityLock, error) { return nil, nil, nil }
	good := func() *config.Config {
		return &config.Config{
			Server: &config.ServerConfig{Jobs: new(false), IdentityDir: idlestopmark.ServerDir, Browsers: &config.BrowsersConfig{
				Contexts: &config.BrowserContextsConfig{
					Store: config.BrowserContextStore{S3: &config.ObjectStoreS3{Bucket: "ctx", Region: "us-west-2"}},
				},
			}},
			Backup: &config.BackupConfig{S3: &config.BackupS3Config{Bucket: "b", Region: "us-west-2"}},
		}
	}

	if why := idleStopRefusal(good(), Host{IdleStopAccess: access}); why != "" {
		t.Errorf("a control plane that leaves nothing on its host was refused: %s", why)
	}

	if why := idleStopRefusal(good(), Host{}); !strings.Contains(why, "cannot take its host's authority") {
		t.Errorf("a control plane with no authority to take: %q", why)
	}

	// WHAT ITS BACKUP ASSUMES, held whichever way it was assembled: no App key to carry, and a
	// ledger copied through its own handle.
	withGitHub := good()
	withGitHub.GitHub = &config.GitHubConfig{Org: "acme", AppID: 1, InstallationID: 2}

	if why := idleStopRefusal(withGitHub, Host{IdleStopAccess: access}); !strings.Contains(why, "serves GitHub") {
		t.Errorf("a control plane that serves GitHub: %q, want refused", why)
	}

	// WHERE THE CONVERGE GUARD LOOKS, and nowhere else (#2329).
	elsewhere := good()
	elsewhere.Server.IdentityDir = "/srv/billet/server"

	if why := idleStopRefusal(elsewhere, Host{IdleStopAccess: access}); !strings.Contains(why, "away from /var/lib/billet/server") {
		t.Errorf("a control plane keeping its identity elsewhere: %q, want refused", why)
	}

	if config.PackagedServerDir != idlestopmark.ServerDir {
		t.Errorf("config holds a wake to %s and the record to %s", config.PackagedServerDir, idlestopmark.ServerDir)
	}

	// THE PACKAGED DIRECTORY HOWEVER SPELLED is where the guard looks, as marksFor keeps it there.
	spelled := good()
	spelled.Server.IdentityDir = idlestopmark.ServerDir + "/"

	if why := idleStopRefusal(spelled, Host{IdleStopAccess: access}); strings.Contains(why, "away from /var/lib/billet/server") {
		t.Errorf("the packaged identity directory with a trailing slash: %q, want admitted there", why)
	}

	onPostgres := good()
	onPostgres.Server.State = &config.StateConfig{Backend: config.StatePostgres}

	if why := idleStopRefusal(onPostgres, Host{IdleStopAccess: access}); !strings.Contains(why, "keeps its ledger on") {
		t.Errorf("a control plane on PostgreSQL: %q, want refused", why)
	}

	for name, change := range map[string]func(*config.Config){
		"no backup":            func(c *config.Config) { c.Backup = nil },
		"a backup endpoint":    func(c *config.Config) { c.Backup.S3.Endpoint = "http://127.0.0.1:9000" },
		"a contexts directory": func(c *config.Config) { c.Server.Browsers.Contexts.Store = config.BrowserContextStore{Directory: "/x"} },
		"a contexts endpoint":  func(c *config.Config) { c.Server.Browsers.Contexts.Store.S3.Endpoint = "http://127.0.0.1:9000" },
	} {
		cfg := good()
		change(cfg)

		if why := idleStopRefusal(cfg, Host{IdleStopAccess: access}); !strings.Contains(why, "leaves something on its host") {
			t.Errorf("%s: %q, want refused", name, why)
		}
	}
}

// A PARENT THAT HOLDS THE IDENTITY DIRECTORY IS NO REFUSAL: the archive made in it is the identity
// directory's sibling, held to the whole rule on its own.
func TestAnIdleStopsBackupIsMadeBesideTheIdentityDirectory(t *testing.T) {
	r := newIdleBackupRig(t)
	r.backup.tempDir = filepath.Dir(r.dir)

	if _, err := r.backup.take(t.Context(), r.lock); err != nil {
		t.Fatalf("a backup made beside the identity directory: %v", err)
	}
}
