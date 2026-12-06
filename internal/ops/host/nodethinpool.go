package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/thinpool"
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
			return nodeThinPoolRecorded(env, args[1:])
		}
	}

	return errors.New("billet node thin-pool: the subcommand is init, inspect or recorded")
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
func nodeThinPoolRecorded(env cli.Env, args []string) error {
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

	got.Origins = len(reg.Origins())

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
