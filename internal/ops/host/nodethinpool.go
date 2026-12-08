package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/nodeending"
	"github.com/junioryono/billet/internal/state"
	"github.com/junioryono/billet/internal/thinpool"
	"github.com/junioryono/billet/internal/thinroot"
)

// NodeThinPool is `billet node thin-pool`: making the drive a node's root disks go on
// (ADR-033), and the two reads the host role asks before it does (#707). init erases a
// whole drive, so it is the one place a pool is made; a node's start only activates one.
// inspect answers whether a drive is blank, already the pool, or neither; recorded
// answers how many volumes and origins a node's pool registry records.
func NodeThinPool(ctx context.Context, env cli.Env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "init":
			return nodeThinPoolInit(ctx, env, args[1:], thinpool.Exec)
		case "inspect":
			return nodeThinPoolInspect(ctx, env, args[1:], func(ctx context.Context, disk string) (thinpool.Inspection, error) {
				return thinpool.Inspect(ctx, thinpool.Exec, disk)
			})
		case "recorded":
			return nodeThinPoolRecorded(ctx, env, args[1:])
		case "abandon":
			return nodeThinPoolAbandon(ctx, env, args[1:], app.AbandonRootPool)
		case "forget-origin":
			return nodeThinPoolForgetOrigin(ctx, env, args[1:])
		}
	}

	return errors.New("billet node thin-pool: the subcommand is init, inspect, recorded, abandon or forget-origin")
}

// nodeThinPoolForgetOrigin forgets one origin kept for another store (#1503): what a node
// configured with that store would release, which a person forgets once it is removed there
// or the store is gone for good. Under the node's state directory's lock, the node proved
// stopped and drained, it drops billet's record alone, releases nothing anywhere, and says
// the store and the name, so the origin can be removed there by hand while that store is.
func nodeThinPoolForgetOrigin(ctx context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node thin-pool forget-origin", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)

	name, err := cli.ParseWithName(flags, args)
	if err != nil {
		return err
	}

	if name == "" {
		return errors.New("billet node thin-pool forget-origin: name the one origin to forget, as `billet check` " +
			"or abandon names it")
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Node == nil {
		return errors.New("billet node thin-pool forget-origin: a root pool is a node's, and this config has no " +
			"node section")
	}

	lock, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet node thin-pool forget-origin: %w", err)
	}

	defer func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "billet: release the node state directory's lock: %v\n", err)
		}
	}()

	// STOPPED AND DRAINED, as its own ending record says: no launch keeps or makes an origin.
	if j := nodeEndings().JudgeStop(ctx, cfg, "", true); j.Verdict != nodeending.Proved {
		return fmt.Errorf("billet node thin-pool forget-origin: the node is not proved stopped and drained (%s): %s; "+
			"drain it and stop it first (`billet drain`, then `systemctl stop %s`)", j.Answer, j.Why, nodeUnit)
	}

	forgot, err := thinroot.ForgetOrigin(ctx, cfg.Node.StateDir, name)
	if err != nil {
		return fmt.Errorf("billet node thin-pool forget-origin: %w", err)
	}

	store := forgot.Store
	if store == "" {
		store = "a store that could not be told"
	}

	_, err = fmt.Fprintf(env.Stdout, "Forgot origin %s of %s, kept for %s. Nothing was released: if the origin is "+
		"still there, remove it there by hand while that store is.\n", forgot.Name, forgot.Generation, store)

	return err
}

// nodeThinPoolAbandon ends the root pool of a node whose drive is gone for good (#1579),
// so the node can run without it: under the node's state directory's lock, which a
// running node holds, with the node proved stopped and drained by its own ending record,
// it proves the drive gone, releases every origin of this node in the site's store and
// only then forgets the pool's records. Each could-not-tell stops it with nothing
// forgotten, and running it again finishes what one stopped.
func nodeThinPoolAbandon(ctx context.Context, env cli.Env, args []string,
	abandon func(context.Context, *config.Config, string) (thinroot.Abandoned, error),
) error {
	flags := cli.NewFlagSet("billet node thin-pool abandon", env.Stdout)
	cfgPath := cli.AddConfigFlag(flags)

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	if cfg.Node == nil {
		return errors.New("billet node thin-pool abandon: a root pool is a node's, and this config has no node section")
	}

	// THE ORIGINS ARE NAMED UNDER THE DEPLOYMENT THE NODE RAN AS, its state directory's, so
	// one that cannot be told releases nothing.
	deployment, found, err := state.PeekDeploymentID(cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet node thin-pool abandon: this node's deployment could not be read: %w", err)
	}

	if !found {
		return errors.New("billet node thin-pool abandon: this node holds no deployment identity, so the origins " +
			"its pool named cannot be told")
	}

	lock, err := state.LockNodeStateDir(cfg.Node.StateDir)
	if err != nil {
		return fmt.Errorf("billet node thin-pool abandon: %w", err)
	}

	defer func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "billet: release the node state directory's lock: %v\n", err)
		}
	}()

	// STOPPED AND DRAINED, as its own ending record says: no guest reads an origin.
	if j := nodeEndings().JudgeStop(ctx, cfg, "", true); j.Verdict != nodeending.Proved {
		return fmt.Errorf("billet node thin-pool abandon: the node is not proved stopped and drained (%s): %s; "+
			"drain it and stop it first (`billet drain`, then `systemctl stop %s`)", j.Answer, j.Why, nodeUnit)
	}

	done, err := abandon(ctx, cfg, deployment)

	for _, o := range done.Origins {
		fmt.Fprintf(env.Stdout, "released origin %s\n", o)
	}

	for _, o := range done.Unrecorded {
		fmt.Fprintf(env.Stdout, "released origin %s, which the registry did not record\n", o)
	}

	// KEPT FOR ANOTHER STORE (#1503): named with the store each is in, so a person can remove
	// one there by hand before forgetting it.
	for _, o := range done.Kept {
		store := o.Store
		if store == "" {
			store = "a store that could not be told"
		}

		fmt.Fprintf(env.Stdout, "kept origin %s of %s, which is in %s\n", o.Name, o.Generation, store)
	}

	if err != nil {
		return fmt.Errorf("billet node thin-pool abandon: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "Abandoned %s's root pool: %d origin(s) released, %d root disk record(s) forgotten "+
		"with the drive they were on. Now take node.firecracker.root_pool out of the node's configuration (and "+
		"billet_root_pool_drive and root_pool out of the host role's inventory), then start the node.\n",
		cfg.Node.Name, len(done.Origins)+len(done.Unrecorded), len(done.Volumes))

	return err
}

// nodeThinPoolInspect prints what the whole drive --disk is (thinpool.Inspect), as JSON
// with --json: blank, billet's pool, or refused with why. It reads only. A drive it could
// not read is an error, never an answer, so a caller that gives a pool a drive only on
// "blank" never erases one it could not judge.
func nodeThinPoolInspect(ctx context.Context, env cli.Env, args []string,
	inspect func(context.Context, string) (thinpool.Inspection, error),
) error {
	flags := cli.NewFlagSet("billet node thin-pool inspect", env.Stdout)
	disk := flags.String("disk", "", "the whole drive to inspect (required)")
	asJSON := flags.Bool("json", false, "print the answer as JSON")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if *disk == "" {
		return errors.New("billet node thin-pool inspect: --disk is required")
	}

	got, err := inspect(ctx, *disk)
	if err != nil {
		return fmt.Errorf("billet node thin-pool inspect: whether %s can be a root pool could not be told: %w",
			*disk, err)
	}

	if *asJSON {
		return writeJSONLine(env, got)
	}

	switch got.State {
	case thinpool.DriveRefused:
		_, err = fmt.Fprintf(env.Stdout, "%s is refused: %s\n", got.Drive, got.Reason)
	default:
		_, err = fmt.Fprintf(env.Stdout, "%s is %s\n", got.Drive, got.State)
	}

	return err
}

// recordedVolumes is what a node's pool registry records, as `thin-pool recorded` answers:
// its volumes, how many of them are discarded, and its origins, each a clone in the store
// that only the pool's reclaim releases.
type recordedVolumes struct {
	Volumes   int `json:"volumes"`
	Discarded int `json:"discarded"`
	Origins   int `json:"origins"`
}

// nodeThinPoolRecorded prints how many volumes the pool registry under --state-dir
// records, how many of them are discarded, and how many origins it records, as JSON. A registry that is not there
// records none; one that cannot be read is an error, never none, since a role removing a
// node's pool asks this first (#707). It reads without the registry's lock, which the
// registry's durable installs allow.
func nodeThinPoolRecorded(ctx context.Context, env cli.Env, args []string) error {
	flags := cli.NewFlagSet("billet node thin-pool recorded", env.Stdout)
	stateDir := flags.String("state-dir", "", "the node's state directory, node.state_dir (required)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if *stateDir == "" {
		return errors.New("billet node thin-pool recorded: --state-dir is required")
	}

	reg, err := thinpool.OpenRegistry(*stateDir)
	if err != nil {
		return fmt.Errorf("billet node thin-pool recorded: %w", err)
	}

	var got recordedVolumes

	for _, v := range reg.Volumes() {
		got.Volumes++

		if v.Discarded {
			got.Discarded++
		}
	}

	// AND EVERY ORIGIN OWED A RELEASE THE REGISTRY NO LONGER NAMES (#1503), kept for another
	// store: one still pins its generation there, so a pool holding one is not ended.
	kept, err := thinroot.KeptOrigins(ctx, *stateDir)
	if err != nil {
		return fmt.Errorf("billet node thin-pool recorded: %w", err)
	}

	got.Origins = len(reg.Origins()) + len(kept)

	return writeJSONLine(env, got)
}

// writeJSONLine writes v as one line of JSON.
func writeJSONLine(env cli.Env, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(env.Stdout, "%s\n", raw)

	return err
}

// nodeThinPoolInit gives a whole, blank drive to a root pool: it proves the drive
// blank, partitions it, formats the pool on it and prints the configuration that
// names it.
//
// THE OPERATOR NAMES THE DRIVE TWICE, the second time as the kernel calls it, and the
// two must agree before anything is written: a path through a symlink, or a
// renumbered drive, would otherwise erase whatever it now resolves to.
func nodeThinPoolInit(ctx context.Context, env cli.Env, args []string, run thinpool.Runner) error {
	flags := cli.NewFlagSet("billet node thin-pool init", env.Stdout)
	disk := flags.String("disk", "", "the whole drive to give to the pool, which is erased (required)")
	erase := flags.String("erase", "", "the drive's kernel name (nvme1n1), confirming it may be erased (required)")

	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if *disk == "" || *erase == "" {
		return errors.New("billet node thin-pool init: --disk and --erase are both required; --erase is the drive's " +
			"kernel name, confirming it may be erased")
	}

	name, err := thinpool.DriveName(*disk)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	if name != *erase {
		return fmt.Errorf("billet node thin-pool init: %s is %s, not %s; nothing was erased", *disk, name, *erase)
	}

	// FROM HERE ON BY THE CONFIRMED KERNEL NAME, never the path: a symlink retargeted
	// after the comparison would otherwise erase another drive.
	prepared, err := thinpool.PrepareDrive(ctx, run, name)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	pool, err := thinpool.New(thinpool.PoolName, prepared.Metadata, prepared.Data, run)
	if err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	// THE DRIVE CHECKED ONCE MORE BEFORE ITS METADATA IS ZEROED: the attachment that
	// was proved and partitioned, still.
	if err := thinpool.SameAttachment(name, prepared.DiskSeq); err != nil {
		return fmt.Errorf("billet node thin-pool init: %w", err)
	}

	if err := pool.Format(ctx); err != nil {
		return fmt.Errorf("billet node thin-pool init: the drive is partitioned and the pool not made: %w", err)
	}

	_, err = fmt.Fprintf(env.Stdout, "%s is now %s's root pool. Name it in the node's configuration:\n\n"+
		"node:\n  firecracker:\n    root_pool:\n      metadata: %s\n      data: %s\n", name, thinpool.PoolName,
		prepared.MetadataLink, prepared.DataLink)

	return err
}
