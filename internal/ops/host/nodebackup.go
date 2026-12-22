package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/hostarchive"
	opsimages "github.com/billet-dev/billet/internal/ops/images"
)

// nodeBackupDir is the packaged directory billet-node-backup.service writes into, and
// the only one whose older archives a backup prunes.
const nodeBackupDir = "/var/lib/billet/node-backups"

// nodeBackupsKept is how many archives the packaged directory keeps, and nodeBackupsCap
// how many it keeps at most while the bucket holds none of the older ones.
const (
	nodeBackupsKept = 7
	nodeBackupsCap  = 30
)

// nodeBackupLock is held by a backup while it may stop the monitor, so two never stop
// it together whatever directories they write to.
const nodeBackupLock = ".billet-node-backup.lock"

// The node's state directory, sorted by what a restore does with each entry. LIVE is
// what makes the node itself and nothing it held: its deployment, its name in the
// jailer's records, what its control plane accepts for it, its interception authority
// and its own addresses. What it held (its custody, its root pool's registry, its
// endings, its jobs' usage and cache sessions) is the old host's, and a restored node
// acting on it as its own would discard or adopt what is no longer there or reuse a thin
// id a surviving pool drive still holds; so it is put beside the state, for a person.
// An entry this list does not name is SIDE: a new record is never restored live by
// default.
var (
	nodeStateLive = map[string]bool{
		"deployment-id":                true,
		"firecracker-node-name.json":   true,
		"firecracker-chroot-base.json": true,
		"image-acceptance.json":        true,
		"macos-limit.json":             true,
		"endpoint-migration.json":      true,
		"container-images.json":        true,
		"actions-interception":         true,
		"own-addresses.json":           true,
	}
	// nodeStateLeftOut is rebuilt by the node and too large to carry: caches, their
	// mount points and the jobs' step logs.
	nodeStateLeftOut = map[string]string{
		"npm-registry":          "the npm cache, which refills",
		"git-mirrors":           "the Git mirrors, which refill",
		"actions-cache-volumes": "the Actions cache's mount points",
		"cas-volumes":           "the build caches' mount points",
		"joblogs":               "jobs' step logs, kept for the node's own retention",
		"runner-archives":       "runner archives, which are fetched again",
		// THIS HOST'S PROCESSES' RECORDS ALONE (#1536): restored elsewhere, a record whose lock
		// file is missing reads as its process gone, and a live import's lock would be removed.
		"publish-locks": "the publish locks this host's running processes took",
		// THIS HOST'S PROCESSES' CUSTODY SECRETS ALONE (#2332): a credential proving a lease this
		// host's own, which no other host may hold; a restored node, without them, proves none.
		"custody-secrets.json": "the custody secrets this host's processes kept",
	}
)

// nodeRunsAsRoot is whether this process is root, which a node backup and restore
// require; a test, which is not, says it is.
var nodeRunsAsRoot = func() bool { return os.Geteuid() == 0 }

type nodeBackupOptions struct {
	configPath string
	out        string
	noUpload   bool
	// unlessNewerThan, when set, skips the run while the directory --out is made in holds
	// an archive taken within it (#1696).
	unlessNewerThan time.Duration
}

// nodeBackupStale is the age past which `billet check` warns of a node's host backup: a
// day, and the night's window its timer runs in (slots from 02:00 to 04:30 UTC, each
// spread by up to 25 minutes, so a night's run can come as late as 04:55), rounded up
// (#1696).
const nodeBackupStale = 27 * time.Hour

// nodeBackupSkew is how far ahead of this host's clock an archive may be dated and still
// be judged by its age; one dated later is could-not-tell (a clock stepped back, or a
// manifest written elsewhere).
const nodeBackupSkew = 5 * time.Minute

// NodeBackup is `billet node backup`: an archive of this node's host, taken for the day
// its only system drive dies (#1574).
func NodeBackup(ctx context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node backup", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)
	out := flags.String("out", "", "the directory to write the archive to (created, must be empty)")
	noUpload := flags.Bool("no-upload", false,
		"write the archive and do NOT copy it to backup.s3, even though the config names one")
	unlessNewerThan := flags.Duration("unless-newer-than", 0,
		"do nothing while the directory --out is made in holds an archive taken within this long "+
			"(the timer's slots ask every half hour of the night's window, and one run a night is the aim)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if *out == "" {
		return errors.New("billet node backup needs --out <dir>, a directory to write the archive to")
	}

	if *unlessNewerThan < 0 {
		return errors.New("billet node backup: --unless-newer-than is a duration of zero or more")
	}

	return runNodeBackup(ctx, env, nodeBackupOptions{configPath: *cfgPath, out: *out, noUpload: *noUpload,
		unlessNewerThan: *unlessNewerThan}, defaultNodeDirs, execCommands{}, time.Now)
}

func runNodeBackup(ctx context.Context, env cli.Env, o nodeBackupOptions, paths nodeDirs, cmd hostCommands,
	now func() time.Time,
) error {
	cfg, err := config.Load(o.configPath)
	if err != nil {
		return err
	}

	if cfg.Node == nil {
		return fmt.Errorf("%s declares no node, and this is a node host's backup; a control plane's is `billet "+
			"local backup`", o.configPath)
	}

	if !nodeRunsAsRoot() {
		return errors.New("billet node backup reads the monitor's store, the node's state and /etc/billet, " +
			"and stops the monitor while its store is copied: run it as root")
	}

	deployment, node, err := nodeIdentity(cfg)
	if err != nil {
		return err
	}

	dest, err := filepath.Abs(o.out)
	if err != nil {
		return fmt.Errorf("resolve --out %s: %w", o.out, err)
	}

	// A RUN THIS NIGHT ALREADY TOOK, before the monitor is touched: the timer asks at every
	// slot of the night's window so a host that boots or whose timer is started in it still
	// gets one (#1696), and only the first that finds no recent archive runs.
	if o.unlessNewerThan > 0 && nightAlreadyTaken(ctx, env, cfg, paths, dest, o.unlessNewerThan, now()) {
		return nil
	}

	ceph, err := findCeph(paths)
	if err != nil {
		return err
	}

	// NEVER ANOTHER CLUSTER'S MONITOR (#2398): what is found here is /etc/ceph's word, and the node declared its own.
	if c := cfg.Node.Ceph; ceph != nil && c != nil && c.FSID != "" && ceph.fsid != c.FSID {
		return fmt.Errorf("%s names the cluster %s, and node.ceph.fsid declares %s: this backup would stop and archive "+
			"another cluster's monitor, so it takes nothing", filepath.Join(paths.etcCeph, "ceph.conf"), ceph.fsid, c.FSID)
	}

	host, err := os.Hostname()
	if err != nil {
		host = ""
	}

	fmt.Fprintf(env.Stdout, "backup   %s\n", dest)
	fmt.Fprintf(env.Stdout, "         node %s, deployment %s\n", node, deployment)

	req := hostarchive.Request{Dest: dest, Node: node, Deployment: deployment, Hostname: host, Now: now}

	req.Sources = append(req.Sources,
		hostarchive.Source{Name: "etc-billet", Root: paths.etcBillet, Owners: hostarchive.OwnersNamed,
			Select: etcBilletSelector(cfg, paths.etcBillet)},
		hostarchive.Source{Name: "etc-ceph", Root: paths.etcCeph, Owners: hostarchive.OwnersNamed,
			Select: selectAll})

	var staging string

	if ceph == nil {
		req.LeftOut = append(req.LeftOut, paths.etcCeph+"/ceph.conf: this host has no Ceph")
		req.Sources = req.Sources[:1]
	} else {
		// THE ONE BACKUP THAT MAY STOP THE MONITOR, held from before it is touched until
		// its copy is archived and gone: a second run's sweep of earlier copies must never
		// meet this one's. Deferred first, so it is released last.
		if len(ceph.mons) > 0 {
			lock, err := lockNodeBackup(paths)
			if err != nil {
				return err
			}

			defer func() { _ = lock.Close() }()
		}

		staging, err = backupCeph(ctx, env, &req, paths, cmd, ceph, now)
		if staging != "" {
			defer func() {
				if err := os.RemoveAll(staging); err != nil {
					fmt.Fprintf(env.Stdout, "warn     could not remove the copy of the monitor's store at %s: %v\n",
						staging, err)
				}
			}()
		}

		if err != nil {
			return err
		}
	}

	req.Sources = append(req.Sources, hostarchive.Source{Name: "node-state", Root: cfg.Node.StateDir,
		Owners: hostarchive.OwnersNamed, Select: selectNodeState})

	// THE KERNELS A PUBLISHED GENERATION NAMES, which were on the lost drive too: the
	// generations survive in the store, a node's check refuses a kernel it cannot read, and
	// fetching one again means fetching the whole image (14 GiB on 2026-12-06).
	if kernels := nodeKernelDir(cfg, paths); kernels != "" {
		if _, err := os.Lstat(kernels); err == nil {
			req.Sources = append(req.Sources, hostarchive.Source{Name: "kernels", Root: kernels,
				Owners: hostarchive.OwnersNamed, Select: selectKernels})
		} else {
			req.LeftOut = append(req.LeftOut, kernels+": no kernel directory here")
		}
	}

	if beforeArchiveWrite != nil {
		beforeArchiveWrite()
	}

	// A DIRECTORY THAT IS NO ARCHIVE IS REMOVED: it was empty or absent before this run,
	// it holds the cluster's keys, and one that never verifies is one no prune removes.
	if _, err := hostarchive.Write(req); err != nil {
		return errors.Join(err, removeFailedArchive(dest))
	}

	a, err := hostarchive.Open(dest)
	if err != nil {
		return errors.Join(fmt.Errorf("the archive at %s does not verify: %w", dest, err), removeFailedArchive(dest))
	}

	printNodeBackup(env, a)

	if o.noUpload {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintf(env.Stdout, "note     --no-upload: this archive was NOT copied to backup.s3, so it is on\n")
		fmt.Fprintf(env.Stdout, "         the drive whose loss it exists for\n")

		return nil
	}

	return uploadNodeArchive(ctx, env, cfg, paths, a, dest)
}

// beforeArchiveWrite runs, when a test sets it, with everything a backup holds held,
// right before the archive is written.
var beforeArchiveWrite func()

// removeFailedArchive removes what a failed write left in its directory.
func removeFailedArchive(dest string) error {
	if err := os.RemoveAll(dest); err != nil {
		return fmt.Errorf("remove the unfinished archive at %s: %w", dest, err)
	}

	return nil
}

// nodeIdentity is the deployment and the name the node on this host answers to, read
// without minting either.
func nodeIdentity(cfg *config.Config) (string, string, error) {
	deployment, found, err := app.PeekNodeDeploymentID(cfg)
	if err != nil {
		return "", "", err
	}

	if !found {
		return "", "", fmt.Errorf("this node has no deployment identity yet (none in its certificate or in %s), "+
			"so there is no node here to back up: start it once first", cfg.Node.StateDir)
	}

	node := cfg.Node.Name
	if node == "" {
		host, err := os.Hostname()
		if err != nil {
			return "", "", fmt.Errorf("this node has no node.name and its hostname could not be read: %w", err)
		}

		node = host
	}

	if err := config.ValidateNodeName("node", node); err != nil {
		return "", "", err
	}

	return deployment, node, nil
}

// backupCeph adds the cluster's groups to req, taking the monitor's store from a stopped
// monitor when this host runs the cluster's only one. It returns the staging copy the
// caller removes.
func backupCeph(ctx context.Context, env cli.Env, req *hostarchive.Request, paths nodeDirs, cmd hostCommands,
	ceph *cephHost, now func() time.Time,
) (string, error) {
	req.Ceph = &hostarchive.Ceph{FSID: ceph.fsid}

	daemons := filepath.Join(paths.varLibCeph, ceph.fsid)

	if _, err := os.Lstat(daemons); errors.Is(err, fs.ErrNotExist) {
		// A CEPH CLIENT ONLY: the cluster is somewhere else, and so are its daemons.
		req.LeftOut = append(req.LeftOut, daemons+": this host runs none of the cluster's daemons")

		return "", nil
	} else if err != nil {
		return "", fmt.Errorf("could not tell whether this host runs cluster %s's daemons: %w", ceph.fsid, err)
	}

	units := unitSelector(ceph.fsid)

	switch len(ceph.mons) {
	case 0:
		req.LeftOut = append(req.LeftOut, daemons+": this host runs no monitor of the cluster")
	case 1:
	default:
		return "", fmt.Errorf("this host starts %d monitors of cluster %s (%v), and a backup takes the store of a "+
			"host's only one", len(ceph.mons), ceph.fsid, ceph.mons)
	}

	var staging string

	// A RUNNING MONITOR'S STORE IS NEVER WALKED: it is archived only as the copy taken
	// from it stopped, below, and otherwise not at all.
	monStoreRel := ""

	if len(ceph.mons) == 1 {
		mon := ceph.mons[0]
		monStoreRel = "mon." + mon + "/store.db"

		// A MONITOR AN EARLIER RUN STOPPED AND NEVER STARTED (a run killed between the two)
		// is started before anything else, under the lock that rules out a live run.
		if err := startMonLeftStopped(ctx, env, cmd, paths, ceph.fsid, mon, now); err != nil {
			return "", err
		}

		facts, err := readMonFacts(ctx, cmd, ceph.fsid, mon)
		if err != nil {
			return "", err
		}

		req.Ceph.Monitors, req.Ceph.Release = facts.monitors, facts.release

		if facts.monitors > 1 {
			// ANOTHER MONITOR HOLDS THE MAP, and a store restored here would be one
			// monitor's view against the others'. Ceph.Mon stays empty, so a restore of
			// this archive marks no store to catch up.
			req.LeftOut = append(req.LeftOut, fmt.Sprintf("%s: the cluster has %d monitors, and a monitor is "+
				"replaced from the others, never restored", monStore(paths, ceph.fsid, mon), facts.monitors))
		} else {
			req.Ceph.Mon = mon

			fmt.Fprintf(env.Stdout, "monitor  stopping mon.%s to copy its store (the cluster's only monitor)\n", mon)

			var outage time.Duration

			staging, outage, err = checkpointMon(ctx, cmd, paths, ceph.fsid, mon, now)
			if err != nil {
				if staging != "" {
					fmt.Fprintf(env.Stdout, "warn     the copy of the monitor's store is kept at %s\n", staging)
				}

				return "", err
			}

			req.Ceph.MonOutageMS = outage.Milliseconds()
			fmt.Fprintf(env.Stdout, "         mon.%s was stopped for %s and is back in quorum\n", mon,
				outage.Round(time.Millisecond))
		}
	}

	req.Sources = append(req.Sources,
		hostarchive.Source{Name: "ceph-daemons", Root: daemons, Owners: hostarchive.OwnersNumeric,
			Select: func(rel string, _ fs.DirEntry) (bool, hostarchive.Class, string) {
				if monStoreRel != "" && rel == monStoreRel {
					return false, "", ""
				}

				return true, hostarchive.ClassLive, ""
			}},
		hostarchive.Source{Name: "ceph-units", Root: paths.systemd, Owners: hostarchive.OwnersNumeric,
			Select: units})

	if staging != "" {
		req.Sources = append(req.Sources, hostarchive.Source{Name: "ceph-mon",
			Root: monStore(paths, ceph.fsid, req.Ceph.Mon), From: staging, Owners: hostarchive.OwnersNumeric,
			Select: selectAll})
	}

	return staging, nil
}

// lockNodeBackup takes the host's one backup lock, beside the cluster's directories.
func lockNodeBackup(paths nodeDirs) (*os.File, error) {
	p := filepath.Join(paths.varLibCeph, nodeBackupLock)

	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", p, err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()

		return nil, fmt.Errorf("another node backup holds %s, and only one stops the monitor at a time: %w", p, err)
	}

	return f, nil
}

// nodeKernelDir is where this node's guest kernels are: the test's, or the one answer
// `billet images` gives for a Firecracker node; none for another provider.
func nodeKernelDir(cfg *config.Config, paths nodeDirs) string {
	if paths.kernels != "" {
		return paths.kernels
	}

	if cfg.Node.Provider != config.ProviderFirecracker {
		return ""
	}

	return opsimages.NodeKernelDir(cfg)
}

// selectKernels takes every kernel and leaves the pull's lock, a file nothing restores.
func selectKernels(rel string, d fs.DirEntry) (bool, hostarchive.Class, string) {
	if !d.IsDir() && strings.HasSuffix(rel, ".lock") {
		return false, "", ""
	}

	return true, hostarchive.ClassLive, ""
}

func selectAll(string, fs.DirEntry) (bool, hostarchive.Class, string) {
	return true, hostarchive.ClassLive, ""
}

// etcBilletSelector takes from /etc/billet only what a node's host needs back, by an
// allowlist: the configuration (billet.yaml and the copies beside it), the guest network
// the role renders (network/ and network.nft), and the node's certificate, key and
// authority where node.tls names them under the directory. Everything else is left out
// and said: on a host that runs a control plane too, /etc/billet holds its App keys, its
// broker key, its edge's keys and its ledger's connection, which a node's archive, under a
// node's narrower credential, never carries; and backup.env is the archive store's own
// credential.
func etcBilletSelector(cfg *config.Config, root string) func(string, fs.DirEntry) (bool, hostarchive.Class, string) {
	named := map[string]bool{}

	if cfg.Node != nil && cfg.Node.TLS != nil {
		for _, p := range []string{cfg.Node.TLS.CertPath, cfg.Node.TLS.KeyPath, cfg.Node.TLS.CAPath} {
			rel, err := filepath.Rel(root, p)
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
				continue
			}

			rel = filepath.ToSlash(rel)
			named[rel] = true

			for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
				named[dir] = true
			}
		}
	}

	return func(rel string, _ fs.DirEntry) (bool, hostarchive.Class, string) {
		top, _, nested := strings.Cut(rel, "/")

		switch {
		case named[rel]:
			return true, hostarchive.ClassLive, ""
		case top == "network" || (!nested && top == "network.nft"):
			return true, hostarchive.ClassLive, ""
		case !nested && (top == "billet.yaml" || strings.HasPrefix(top, "billet.yaml.")):
			return true, hostarchive.ClassLive, ""
		case nested:
			return false, "", ""
		default:
			return false, "", "not a node's (its configuration, its certificate and its guest network are)"
		}
	}
}

func selectNodeState(rel string, d fs.DirEntry) (bool, hostarchive.Class, string) {
	top, _, _ := strings.Cut(rel, "/")

	if why, ok := nodeStateLeftOut[top]; ok {
		if rel == top {
			return false, "", why
		}

		return false, "", ""
	}

	if rel == top && !d.IsDir() && strings.HasSuffix(top, ".lock") {
		return false, "", ""
	}

	if nodeStateLive[top] {
		return true, hostarchive.ClassLive, ""
	}

	return true, hostarchive.ClassSide, ""
}

// unitSelector takes cephadm's units for one cluster from /etc/systemd/system: the
// cluster's template and target, the target's wants, ceph.target and what enables it.
func unitSelector(fsid string) func(string, fs.DirEntry) (bool, hostarchive.Class, string) {
	own := map[string]bool{
		"ceph-" + fsid + "@.service":                 true,
		"ceph-" + fsid + ".target":                   true,
		"ceph-" + fsid + ".target.wants":             true,
		"ceph.target":                                true,
		"ceph.target.wants":                          true,
		"multi-user.target.wants":                    true,
		"multi-user.target.wants/ceph.target":        true,
		"ceph.target.wants/ceph-" + fsid + ".target": true,
	}

	return func(rel string, _ fs.DirEntry) (bool, hostarchive.Class, string) {
		dir, _, nested := strings.Cut(rel, "/")

		if own[rel] || (nested && dir == "ceph-"+fsid+".target.wants") {
			return true, hostarchive.ClassLive, ""
		}

		return false, "", ""
	}
}

// printNodeBackup says what the archive holds and what it does not.
func printNodeBackup(env cli.Env, a *hostarchive.Archive) {
	for _, g := range a.Manifest.Groups {
		var size int64
		for _, p := range g.Parts {
			size += p.Size
		}

		fmt.Fprintf(env.Stdout, "wrote    %-13s %s: %d entries, %d bytes compressed\n", g.Name, g.Root,
			len(g.Members), size)
	}

	if c := a.Manifest.Ceph; c != nil {
		fmt.Fprintf(env.Stdout, "ceph     cluster %s", c.FSID)

		if c.Mon != "" {
			fmt.Fprintf(env.Stdout, ", mon.%s's store (%s)", c.Mon, orUnknown(c.Release))
		}

		fmt.Fprintln(env.Stdout)
	}

	if len(a.Manifest.LeftOut) > 0 {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "NOT in this archive:")

		for _, l := range a.Manifest.LeftOut {
			fmt.Fprintf(env.Stdout, "         %s\n", l)
		}
	}

	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "Restore it on a reinstalled host, before its converge, with:")
	fmt.Fprintf(env.Stdout, "\n  billet node restore --from %s --dry-run\n", a.Dir)
}

func orUnknown(s string) string {
	if s == "" {
		return "release unknown"
	}

	return s
}

// uploadNodeArchive copies the verified archive to backup.s3 and prunes the packaged
// directory's older archives the bucket holds.
func uploadNodeArchive(ctx context.Context, env cli.Env, cfg *config.Config, paths nodeDirs,
	a *hostarchive.Archive, dest string,
) error {
	store, configured, err := openNodeArchiveStore(cfg, paths)
	if err != nil {
		return err
	}

	if !configured {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintf(env.Stdout, "note     backup.s3 is not set, so this archive is on the drive whose loss it\n")
		fmt.Fprintf(env.Stdout, "         exists for: set backup.s3, or copy it off this host yourself\n")
		pruneNodeArchives(ctx, env, nil, dest)

		return nil
	}

	s3, ok := store.(hostStore)
	if !ok {
		return errors.New("the archive store cannot hold a node host's archives")
	}

	prefix := s3.HostPrefix(a.Manifest.Deployment, a.Manifest.Node) + a.Name()

	fmt.Fprintln(env.Stdout)
	fmt.Fprintf(env.Stdout, "upload   %s\n", prefix)

	keys, err := hostarchive.Upload(ctx, a, s3, prefix)
	fmt.Fprintf(env.Stdout, "         %d objects\n", len(keys))

	if err != nil {
		fmt.Fprintf(env.Stdout, "warn     the upload did not finish: %v\n", err)
		fmt.Fprintf(env.Stdout, "         the archive in %s is complete and verified; what reached the bucket has\n", dest)
		fmt.Fprintf(env.Stdout, "         no manifest, so nothing offers it as an archive. Run this again.\n")
		pruneNodeArchives(ctx, env, s3, dest)

		return err
	}

	pruneNodeArchives(ctx, env, s3, dest)

	return nil
}

// hostStore is what a node host's archives need of the archive store.
type hostStore interface {
	archiveStore
	HostPrefix(deployment, node string) string
	ListHostArchives(ctx context.Context, deployment, node string) ([]archivestore.HostArchive, error)
}

// pruneNodeArchives keeps the packaged directory's newest nodeBackupsKept archives. With a
// bucket, an older one goes only when the bucket holds its own manifest, by digest, under
// the name its upload used, and past nodeBackupsCap the oldest go whatever the bucket
// holds, so an outage of the bucket cannot fill the drive the monitor's store is on; with
// none, the older ones go, since nothing else holds them and only the newest restores a
// cluster. It prunes nothing in a directory named with --out elsewhere, and a directory
// it cannot read or an archive that does not verify is kept and said.
func pruneNodeArchives(ctx context.Context, env cli.Env, store hostStore, dest string) {
	if filepath.Dir(dest) != nodeBackupDir {
		return
	}

	entries, err := os.ReadDir(nodeBackupDir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "warn     could not read %s to prune it: %v\n", nodeBackupDir, err)

		return
	}

	type held struct {
		a       *hostarchive.Archive
		created time.Time
	}

	var archives []held

	for _, e := range entries {
		dir := filepath.Join(nodeBackupDir, e.Name())
		if !e.IsDir() || dir == dest {
			continue
		}

		a, err := hostarchive.Open(dir)
		if err != nil {
			fmt.Fprintf(env.Stdout, "note     %s is kept: it does not verify as an archive (%v)\n", dir, err)

			continue
		}

		created, err := a.Manifest.Created()
		if err != nil {
			continue
		}

		archives = append(archives, held{a, created})
	}

	sort.Slice(archives, func(i, j int) bool { return archives[i].created.After(archives[j].created) })

	// THE CURRENT ONE IS THE NEWEST, and counts among those kept.
	for i, h := range archives {
		if i < nodeBackupsKept-1 {
			continue
		}

		if store != nil && i < nodeBackupsCap-1 {
			prefix := store.HostPrefix(h.a.Manifest.Deployment, h.a.Manifest.Node) + h.a.Name()

			ok, err := h.a.HeldBy(ctx, store, prefix)
			if err != nil || !ok {
				fmt.Fprintf(env.Stdout, "note     %s is kept: the bucket does not hold it (%v)\n", h.a.Dir, err)

				continue
			}
		}

		if err := h.a.Remove(); err != nil {
			fmt.Fprintf(env.Stdout, "warn     %v\n", err)

			continue
		}

		fmt.Fprintf(env.Stdout, "pruned   %s\n", h.a.Dir)
	}
}

// nightAlreadyTaken answers whether an archive beside dest makes this run needless: the
// newest, taken within bound and not dated past this host's clock, verifies whole, and,
// where the configuration names a bucket, the bucket holds it, asked as the prune asks
// (an archive whose upload failed is kept and said, and nothing uploads it later). Every
// could-not-tell (a directory or an archive that does not read, a bucket that does not
// answer) is no: a backup too many inside the window costs a second of the monitor, one
// too few costs the night.
func nightAlreadyTaken(
	ctx context.Context, env cli.Env, cfg *config.Config, paths nodeDirs, dest string, bound time.Duration,
	now time.Time,
) bool {
	dir := filepath.Dir(dest)

	name, at, err := newestNodeArchive(dir)

	switch age := now.Sub(at); {
	case err != nil:
		fmt.Fprintf(env.Stdout, "backup   could not read the archives beside %s (%v); taking one\n", dest, err)

		return false
	case name == "" || age >= bound:
		return false
	case age < -nodeBackupSkew:
		fmt.Fprintf(env.Stdout, "backup   newest archive %s is dated %s after this host's clock; taking one\n", name,
			(-age).Round(time.Minute))

		return false
	}

	// VERIFIED WHOLE, every group read against its digests, once a slot that skips.
	a, err := hostarchive.Open(filepath.Join(dir, name))
	if err != nil {
		fmt.Fprintf(env.Stdout, "backup   newest archive %s does not verify (%v); taking one\n", name, err)

		return false
	}

	store, configured, err := openNodeArchiveStore(cfg, paths)
	if err != nil {
		fmt.Fprintf(env.Stdout, "backup   could not ask the bucket whether it holds %s (%v); taking one\n", name, err)

		return false
	}

	if configured {
		s3, ok := store.(hostStore)
		if !ok {
			fmt.Fprintf(env.Stdout, "backup   the archive store cannot hold a node host's archives; taking one\n")

			return false
		}

		held, err := a.HeldBy(ctx, s3, s3.HostPrefix(a.Manifest.Deployment, a.Manifest.Node)+a.Name())
		if errors.Is(err, archivestore.ErrNoSuchObject) {
			held, err = false, nil
		}

		switch {
		case err != nil:
			fmt.Fprintf(env.Stdout, "backup   could not ask the bucket whether it holds newest archive %s (%v); "+
				"taking one\n", name, err)

			return false
		case !held:
			fmt.Fprintf(env.Stdout, "backup   the bucket does not hold newest archive %s; taking one\n", name)

			return false
		}
	}

	fmt.Fprintf(env.Stdout, "skip     newest archive %s is %s old, within --unless-newer-than %s\n", name,
		now.Sub(at).Round(time.Minute), bound)

	return true
}

// newestNodeArchive names the newest archive under dir and when it was taken, by each
// archive's own manifest; an archive whose manifest cannot be read is skipped, and a
// directory that does not exist holds none. An error is a directory that could not be
// read, which is could not tell, never none.
func newestNodeArchive(dir string) (string, time.Time, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", time.Time{}, nil
	}

	if err != nil {
		return "", time.Time{}, err
	}

	var (
		newest   string
		newestAt time.Time
	)

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		m, err := hostarchive.ReadManifest(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}

		created, err := m.Created()
		if err == nil && (newest == "" || created.After(newestAt)) {
			newest, newestAt = e.Name(), created
		}
	}

	return newest, newestAt, nil
}

// reportNodeBackupAge names the newest archive in the packaged node backup directory and
// its age, on a host that has the directory, and warns past a day and the night's window
// (nodeBackupStale): a timer that stopped firing, or a host down for the whole window,
// looks exactly like one that works. ADVISORY: it decides nothing, and an archive it
// cannot read is not one that is missing.
func reportNodeBackupAge(env cli.Env, dir string, now time.Time) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return
	}

	newest, newestAt, err := newestNodeArchive(dir)
	if err != nil {
		fmt.Fprintf(env.Stdout, "node bkp UNCHECKED: %s: %v\n", dir, err)

		return
	}

	switch age := now.Sub(newestAt); {
	case newest == "":
		fmt.Fprintf(env.Stdout, "node bkp no archive under %s; the node's host has no backup\n", dir)
	case age < -nodeBackupSkew:
		fmt.Fprintf(env.Stdout, "node bkp UNCHECKED: newest archive %s is dated %s after this host's clock\n", newest,
			(-age).Round(time.Minute))
	case age > nodeBackupStale:
		fmt.Fprintf(env.Stdout, "node bkp newest archive %s is %s old, past a day and the night's window; "+
			"the host missed a night's backup, or billet-node-backup.timer stopped firing\n", newest,
			age.Round(time.Minute))
	default:
		fmt.Fprintf(env.Stdout, "node bkp newest archive %s, %s old\n", newest, age.Round(time.Minute))
	}
}
