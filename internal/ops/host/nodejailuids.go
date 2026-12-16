package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/jailuid"
	"github.com/billet-dev/billet/internal/provider/firecracker"
)

// NodeJailUIDs is `billet node jail-uids`: the host's registry of its Firecracker
// deployments' jail-uid ranges (#1336), and `forget`, which removes a deployment's
// registration once its node is proved not running and nothing on the host runs as, or
// holds a network device as, any uid in its ranges. A node registers its own at every
// start; forget is for a deployment removed from the host (nothing else removes an entry
// before a reboot), whose registration otherwise refuses every intersecting range on
// another chroot base until the host reboots.
func NodeJailUIDs(_ context.Context, env cli.Env, args []string) error {
	return nodeJailUIDs(env, args, jailuid.Host(), hostUIDsUnused)
}

func nodeJailUIDs(
	env cli.Env, args []string, registry jailuid.Registry, unused func(jailuid.Range, jailuid.Base) error,
) error {
	if len(args) > 0 && args[0] == "forget" {
		flags := cli.NewFlagSet("billet node jail-uids forget", env.Stdout)

		deployment, err := cli.ParseWithName(flags, args[1:])
		if err != nil {
			return fmt.Errorf("billet node jail-uids forget: %w", err)
		}

		if deployment == "" {
			return errors.New("billet node jail-uids forget: name the one deployment whose jail uids to forget")
		}

		err = registry.Forget(deployment, unused)
		if errors.Is(err, jailuid.ErrNotRegistered) {
			return fmt.Errorf("billet node jail-uids forget: deployment %s registers no jail uids on this host", deployment)
		}

		if err != nil {
			return fmt.Errorf("billet node jail-uids forget: %w", err)
		}

		_, err = fmt.Fprintf(env.Stdout, "forgot deployment %s's jail uids\n", deployment)

		return err
	}

	flags := cli.NewFlagSet("billet node jail-uids", env.Stdout)
	if err := cli.Parse(flags, args); err != nil {
		return err
	}

	if flags.NArg() != 0 {
		return fmt.Errorf("billet node jail-uids: %q is not a subcommand; the one there is is forget", flags.Arg(0))
	}

	entries, err := registry.Read()
	if err != nil {
		return fmt.Errorf("billet node jail-uids: %w", err)
	}

	if len(entries) == 0 {
		_, err = fmt.Fprintf(env.Stdout, "no deployment registers jail uids on this host (%s)\n", registry.Dir)

		return err
	}

	_, err = fmt.Fprint(env.Stdout, jailuid.Describe(entries))

	return err
}

// hostUIDsUnused proves nothing on this host runs as, holds a network device as, or claims
// any uid in r: no live uid claim under the entry's chroot base (a suspended workspace's
// jail runs no process and still holds its uid), no thread whose real, effective, saved
// or filesystem uid or gid is in it, and no device whose owner or group is. Anything it
// could not read is could-not-tell.
func hostUIDsUnused(r jailuid.Range, base jailuid.Base) error {
	claimed, err := firecracker.UIDClaimedIn(base.Path, r.Min, r.Count)
	if err != nil {
		return fmt.Errorf("could not tell whether a jail under %s holds one: %w", base.Path, err)
	}

	if claimed {
		return fmt.Errorf("a jail under %s still holds a uid in it", base.Path)
	}

	if err := processesOutside(r); err != nil {
		return err
	}

	owners, err := firecracker.DeviceOwners()
	if err != nil {
		return fmt.Errorf("could not tell which network devices a uid holds: %w", err)
	}

	var held []string

	for id, devices := range owners {
		if id >= r.Min && id < r.End() {
			held = append(held, fmt.Sprintf("%d (%s)", id, strings.Join(devices, ", ")))
		}
	}

	if len(held) > 0 {
		slices.Sort(held)

		return fmt.Errorf("network devices are held by uids in it: %s", strings.Join(held, "; "))
	}

	return nil
}
