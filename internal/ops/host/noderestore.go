package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/archivestore"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/hostarchive"
)

// nodeRestoreParent is where a fetched archive is kept by default: beside the node's
// state, never a temporary directory, since it holds the cluster's keys.
const nodeRestoreParent = "/var/lib/billet"

type nodeRestoreOptions struct {
	configPath string
	from       string
	fromBackup string
	deployment string
	node       string
	into       string
	dryRun     bool
}

// NodeRestore is `billet node restore`: a node host's archive put back on a host
// reinstalled after losing its only system drive, before its converge (#1574).
func NodeRestore(ctx context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node restore", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)
	from := flags.String("from", "", "a node host's archive directory to restore")
	fromBackup := flags.String("from-backup", "",
		"an archive in backup.s3 to fetch and restore: its name, or `latest`")
	deployment := flags.String("deployment", "", "with --from-backup, the deployment whose archive to take, "+
		"when the bucket holds several")
	node := flags.String("node", "", "with --from-backup, the node whose archive to take (required)")
	into := flags.String("into", "", "with --from-backup, where the fetched archive is kept "+
		"(default /var/lib/billet/node-restore-<archive>)")
	dryRun := flags.Bool("dry-run", false, "say what the restore would install, keep and refuse, and write nothing")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	o := nodeRestoreOptions{configPath: *cfgPath, from: *from, fromBackup: *fromBackup, deployment: *deployment,
		node: *node, into: *into, dryRun: *dryRun}

	switch {
	case (o.from == "") == (o.fromBackup == ""):
		return errors.New("billet node restore needs exactly one of --from <dir> and --from-backup <name|latest>")
	case o.fromBackup != "" && o.node == "":
		return errors.New("--from-backup needs --node <name>, the node whose archive to restore")
	case o.from != "" && (o.node != "" || o.deployment != "" || o.into != ""):
		return errors.New("--node, --deployment and --into go with --from-backup")
	}

	return runNodeRestore(ctx, env, o, defaultNodeDirs, execCommands{})
}

func runNodeRestore(ctx context.Context, env cli.Env, o nodeRestoreOptions, paths nodeDirs, cmd hostCommands) error {
	if !nodeRunsAsRoot() {
		return errors.New("billet node restore reads and writes root's files and gives each its owner: run it as root")
	}

	var (
		a   *hostarchive.Archive
		err error
	)

	if o.from != "" {
		dir, absErr := filepath.Abs(o.from)
		if absErr != nil {
			return fmt.Errorf("resolve --from %s: %w", o.from, absErr)
		}

		a, err = hostarchive.Open(dir)
	} else {
		a, err = fetchNodeArchive(ctx, env, o, paths)
	}

	if err != nil {
		return err
	}

	m := a.Manifest

	fmt.Fprintf(env.Stdout, "archive  %s\n", a.Dir)
	fmt.Fprintf(env.Stdout, "         node %s, deployment %s, taken %s on %s\n", m.Node, m.Deployment, m.CreatedAt,
		orUnknown(m.Hostname))

	if c := m.Ceph; c != nil {
		fmt.Fprintf(env.Stdout, "         ceph cluster %s", c.FSID)

		if c.Mon != "" {
			fmt.Fprintf(env.Stdout, ", mon.%s's store (%s)", c.Mon, orUnknown(c.Release))
		}

		fmt.Fprintln(env.Stdout)

		// A RUNNING DAEMON OF THIS CLUSTER IS NOT A HOST THAT LOST ITS DRIVE: its store
		// and its units are live, and a restore is never laid over them.
		if err := refuseRunningCeph(ctx, cmd, c.FSID); err != nil {
			return err
		}
	}

	if err := checkGroupRoots(a, paths); err != nil {
		return err
	}

	sideDir, err := restoreSideDir(a)
	if err != nil {
		return err
	}

	plan, err := hostarchive.PlanRestore(a, sideDir)
	if err != nil {
		return err
	}

	install, keep := plan.Counts()
	fmt.Fprintf(env.Stdout, "plan     %d to install, %d already here, %d refused\n", install, keep, len(plan.Refusals))

	for _, n := range plan.Notes {
		fmt.Fprintf(env.Stdout, "note     %s\n", n)
	}

	if len(plan.Refusals) > 0 {
		fmt.Fprintln(env.Stdout)

		for _, r := range plan.Refusals {
			fmt.Fprintf(env.Stdout, "refused  %s %s\n", r.Target, r.Reason)
		}

		return fmt.Errorf("%d of the archive's files are already on this host as something else, and a restore "+
			"overwrites nothing: this is not a host reinstalled for this node, or what is there must be moved "+
			"aside first", len(plan.Refusals))
	}

	if o.dryRun {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintln(env.Stdout, "--dry-run: nothing was written")

		return nil
	}

	// THE MONITOR'S STORE IS OLDER THAN ITS OSDs, which kept the maps made since the archive
	// was taken: the converge catches it up from them before the monitor first starts, and
	// this marker is what tells it to. WRITTEN BEFORE ANYTHING IS INSTALLED, so no restore
	// cut short leaves the store and its units in place without it.
	if hasGroup(a, "ceph-mon") {
		if err := markMonRestored(paths, m.Ceph.FSID, a.Name()); err != nil {
			return err
		}
	}

	if err := executeRestore(plan); err != nil {
		return fmt.Errorf("the restore stopped part way: run the same command again, which keeps what it already "+
			"installed and finishes the rest: %w", err)
	}

	if m.Ceph != nil {
		if _, err := cmd.run(ctx, systemctlProgram, "daemon-reload"); err != nil {
			return fmt.Errorf("the archive is restored, and systemd did not reload its units: %w", err)
		}
	}

	printRestoreNext(env, a, sideDir)

	return nil
}

// restoreSideDir is where side members go: beside the node's state directory as the
// archive records it, named for the archive.
func restoreSideDir(a *hostarchive.Archive) (string, error) {
	for _, g := range a.Manifest.Groups {
		if g.Name == "node-state" {
			return filepath.Join(g.Root, "restored-"+a.Name()), nil
		}
	}

	return "", errors.New("the archive holds no node state")
}

// refuseRunningCeph refuses a host where any unit of the cluster is active, or where
// systemd cannot say.
func refuseRunningCeph(ctx context.Context, cmd hostCommands, fsid string) error {
	out, err := cmd.run(ctx, systemctlProgram, "list-units", "--all", "--plain", "--no-legend", "--type=service",
		"ceph-"+fsid+"@*")
	if err != nil {
		return fmt.Errorf("systemd could not say whether any of cluster %s's daemons run here, and a restore is "+
			"never laid over a running cluster: %w", fsid, err)
	}

	// ANYTHING BUT STOPPED IS RUNNING, about to, or on its way out: activating (a restart
	// pending), reloading and deactivating among it.
	var active []string

	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] != "inactive" && fields[2] != "failed" {
			active = append(active, fields[0]+" "+fields[2])
		}
	}

	if len(active) > 0 {
		return fmt.Errorf("cluster %s runs on this host (%s): a restore is for a host reinstalled after losing its "+
			"drive, and is never laid over a running cluster", fsid, strings.Join(active, ", "))
	}

	return nil
}

// fetchNodeArchive finds the archive --from-backup names in backup.s3 and fetches it.
func fetchNodeArchive(ctx context.Context, env cli.Env, o nodeRestoreOptions, paths nodeDirs) (*hostarchive.Archive, error) {
	cfg, err := config.Load(o.configPath)
	if err != nil {
		return nil, err
	}

	store, configured, err := openNodeArchiveStore(cfg, paths)
	if err != nil {
		return nil, err
	}

	if !configured {
		return nil, fmt.Errorf("--from-backup needs a backup.s3 block in %s naming the bucket and its region",
			o.configPath)
	}

	s3, ok := store.(hostStore)
	if !ok {
		return nil, errors.New("the archive store cannot hold a node host's archives")
	}

	all, err := s3.ListHostArchives(ctx, o.deployment, o.node)
	if err != nil {
		return nil, err
	}

	chosen, err := chooseHostArchive(all, o.fromBackup)
	if err != nil {
		return nil, err
	}

	dest := o.into
	if dest == "" {
		dest = nodeRestoreParent + "/node-restore-" + chosen.Name
	}

	if dest, err = filepath.Abs(dest); err != nil {
		return nil, fmt.Errorf("resolve --into: %w", err)
	}

	// A RETRY TAKES THE COPY ITS FIRST ATTEMPT KEPT, when it is this archive whole.
	if a, err := hostarchive.Open(dest); err == nil && a.Name() == chosen.Name &&
		a.Manifest.Deployment == chosen.Deployment && a.Manifest.Node == chosen.Node {
		fmt.Fprintf(env.Stdout, "have     %s is already this archive; it is not fetched again\n", dest)

		return a, nil
	}

	// A FETCH CUT SHORT left a directory that is not this archive whole: it is set aside,
	// never removed (it holds the cluster's keys), and the archive fetched again.
	if _, err := os.Lstat(dest); err == nil {
		aside := dest + ".partial-" + time.Now().UTC().Format("20060102T150405Z")
		if err := os.Rename(dest, aside); err != nil {
			return nil, fmt.Errorf("set aside the unfinished fetch at %s: %w", dest, err)
		}

		fmt.Fprintf(env.Stdout, "note     %s is not this archive whole: set aside as %s\n", dest, aside)
	}

	prefix := s3.HostPrefix(chosen.Deployment, chosen.Node) + chosen.Name

	fmt.Fprintf(env.Stdout, "fetch    %s\n         into %s\n", prefix, dest)

	return hostarchive.Fetch(ctx, s3, prefix, dest)
}

// chooseHostArchive takes the named archive, or the newest, and refuses a choice two
// deployments both answer to.
func chooseHostArchive(all []archivestore.HostArchive, want string) (archivestore.HostArchive, error) {
	if len(all) == 0 {
		return archivestore.HostArchive{}, errors.New("the bucket holds no complete archive of that node under " +
			"backup.s3.prefix")
	}

	sort.Slice(all, func(i, j int) bool {
		if !all[i].Modified.Equal(all[j].Modified) {
			return all[i].Modified.After(all[j].Modified)
		}

		return all[i].Name > all[j].Name
	})

	candidates := all
	if want != "latest" {
		candidates = nil

		for _, a := range all {
			if a.Name == want {
				candidates = append(candidates, a)
			}
		}

		if len(candidates) == 0 {
			return archivestore.HostArchive{}, fmt.Errorf("no archive of that node is named %q; the newest is %s",
				want, all[0].Name)
		}
	}

	deployments := map[string]bool{}
	for _, a := range candidates {
		deployments[a.Deployment] = true
	}

	if len(deployments) > 1 {
		return archivestore.HostArchive{}, fmt.Errorf("%d deployments in this bucket have an archive of that node, "+
			"and billet will not choose between them: name one with --deployment", len(deployments))
	}

	return candidates[0], nil
}

// printRestoreNext says what comes after a restore, in order.
func printRestoreNext(env cli.Env, a *hostarchive.Archive, sideDir string) {
	fmt.Fprintln(env.Stdout)
	fmt.Fprintln(env.Stdout, "restored. Next, in this order:")

	step := 1

	next := func(s string) {
		fmt.Fprintf(env.Stdout, "  %d. %s\n", step, s)
		step++
	}

	if a.Manifest.Ceph != nil {
		next("converge this host with the host role: it installs Docker and cephadm, catches the monitor's " +
			"store up from the OSDs' newer maps, starts the restored cluster's daemons and waits for the " +
			"monitor's quorum before anything asks Ceph")
		next("`ceph status`: every OSD up and in, and every placement group active+clean, before the node starts")
	} else {
		next("converge this host with the host role")
	}

	kernels := false
	for _, g := range a.Manifest.Groups {
		kernels = kernels || g.Name == "kernels"
	}

	if !kernels {
		next("`billet images pull` for each image the node's tiers name: the kernels were on the lost drive")
	}
	next("`billet check`: it must pass before the node takes jobs; then `billet resume` on the control plane if " +
		"a drain is held")

	if _, err := os.Lstat(sideDir); err == nil {
		fmt.Fprintln(env.Stdout)
		fmt.Fprintf(env.Stdout, "What the node held when the archive was taken (its custody, its root pool's\n")
		fmt.Fprintf(env.Stdout, "registry, its endings) is in %s, never live:\n", sideDir)
		fmt.Fprintf(env.Stdout, "every guest it names died with the host. A root pool's drive that survived is\n")
		fmt.Fprintf(env.Stdout, "wiped and made a pool again (`billet node thin-pool init`); the node's reclaim then\n")
		fmt.Fprintf(env.Stdout, "releases the old origins under its prefix in the store, which no volume reads.\n")
	}
}

// monRestoredPrefix names the marker a restore leaves for the converge, beside the
// cluster's directory and never inside it: cephadm reads every name there as a daemon's.
const monRestoredPrefix = ".billet-mon-restored-"

// monRestoredMarker is where a restore says that cluster fsid's monitor store came from an
// archive and has not been caught up from its OSDs yet. The host role's
// ceph-restored-start.yml reads it by this name.
func monRestoredMarker(paths nodeDirs, fsid string) string {
	return filepath.Join(paths.varLibCeph, monRestoredPrefix+fsid)
}

// markMonRestored writes the marker durably, naming the archive; one already there from
// an earlier attempt of this restore is kept.
func markMonRestored(paths nodeDirs, fsid, archive string) error {
	if !fsidPattern.MatchString(fsid) {
		return fmt.Errorf("the archive names cluster %q, which is not an fsid", fsid)
	}

	// A REINSTALLED HOST HAS NO /var/lib/ceph YET: made as the restore makes a group's
	// parents.
	if err := (durablefile.Installer{}).MkdirAll(paths.varLibCeph, 0o755); err != nil {
		return fmt.Errorf("make %s for the monitor's restore marker: %w", paths.varLibCeph, err)
	}

	_, err := (durablefile.Installer{}).InstallNew(paths.varLibCeph, monRestoredPrefix+fsid, 0o600,
		func(w io.Writer) error {
			_, err := io.WriteString(w, archive+"\n")

			return err
		})
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("mark the monitor's store as restored, which the converge catches up from the OSDs: %w", err)
	}

	return nil
}

func hasGroup(a *hostarchive.Archive, name string) bool {
	for i := range a.Manifest.Groups {
		if a.Manifest.Groups[i].Name == name {
			return true
		}
	}

	return false
}

// checkGroupRoots holds every group with a fixed home to it: an archive says where its
// files go, and one that named another root for a group billet always reads from one
// place would write there as root.
func checkGroupRoots(a *hostarchive.Archive, paths nodeDirs) error {
	m := a.Manifest

	want := map[string]string{"etc-billet": paths.etcBillet, "etc-ceph": paths.etcCeph, "ceph-units": paths.systemd}

	if m.Ceph != nil {
		if !fsidPattern.MatchString(m.Ceph.FSID) {
			return fmt.Errorf("the archive names cluster %q, which is not an fsid", m.Ceph.FSID)
		}

		want["ceph-daemons"] = filepath.Join(paths.varLibCeph, m.Ceph.FSID)

		if m.Ceph.Mon != "" {
			want["ceph-mon"] = monStore(paths, m.Ceph.FSID, m.Ceph.Mon)
		}
	}

	units := func(string, fs.DirEntry) (bool, hostarchive.Class, string) { return false, "", "" }
	if m.Ceph != nil {
		units = unitSelector(m.Ceph.FSID)
	}

	for i := range m.Groups {
		g := &m.Groups[i]

		root, fixed := want[g.Name]

		switch {
		case fixed && g.Root != root:
			return fmt.Errorf("the archive restores group %s to %s, and it is restored only to %s", g.Name, g.Root, root)
		case !fixed && g.Name != "node-state" && g.Name != "kernels":
			return fmt.Errorf("the archive holds a group %s this billet does not restore", g.Name)
		}

		// CEPHADM'S UNITS ARE THE ONLY FILES OF /etc/systemd/system IT WRITES.
		if g.Name == "ceph-units" {
			for j := range g.Members {
				if p := g.Members[j].Path; p != "." {
					if take, _, _ := units(p, nil); !take {
						return fmt.Errorf("the archive's units include %s, which is not one of cluster %s's", p,
							m.Ceph.FSID)
					}
				}
			}
		}
	}

	return nil
}

// executeRestore installs a plan; a test makes it stop part way.
var executeRestore = func(p *hostarchive.Plan) error { return p.Execute() }
