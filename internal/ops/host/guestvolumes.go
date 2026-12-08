package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/junioryono/billet/deploy"
	"github.com/junioryono/billet/internal/app"
	"github.com/junioryono/billet/internal/awscreds"
	"github.com/junioryono/billet/internal/cli"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/regularfile"
	"github.com/junioryono/billet/internal/store/ebss3"
	"github.com/junioryono/billet/internal/wirecert"
)

// unmarkedGuestVolumes answers the cache volumes EC2 says are attached to host and are
// this node's store's but carry no mark for the host's udev rule; owner is the deployment
// identity, empty before one is minted.
type unmarkedGuestVolumes func(ctx context.Context, cfg *config.Config, owner string, host ebss3.Host) ([]string, error)

func unmarkedFromEC2(ctx context.Context, cfg *config.Config, owner string, host ebss3.Host) ([]string, error) {
	store, err := ebss3.New(*cfg.Node.EBSS3, app.CacheNamespace(owner, cfg.Node.Site), awscreds.Default())
	if err != nil {
		return nil, err
	}

	return store.UnmarkedAttachments(ctx, host)
}

// checkGuestVolumeMarks fails a node on EC2's word that a cache volume of its own is
// attached to its instance without the mark that keeps the host's udev off what its guest
// wrote (#1719); a volume EC2 does not list is never judged from the marks alone, and an
// answer it could not read is said as could-not-tell, never as none.
func checkGuestVolumeMarks(
	ctx context.Context, env cli.Env, cfg *config.Config, bundle *wirecert.Bundle, host ebss3.Host,
	unmarked unmarkedGuestVolumes,
) error {
	owner, err := app.AuthorizeOwner(cfg, bundle)
	if err != nil {
		err = fmt.Errorf("resolve the deployment identity: %w", err)
	}

	var volumes []string
	if err == nil && owner != "" {
		volumes, err = unmarked(ctx, cfg, owner, host)
	}

	return judgeGuestVolumeMarks(env, owner, volumes, err)
}

// judgeGuestVolumeMarks is checkGuestVolumeMarks' verdict on what it read.
func judgeGuestVolumeMarks(env cli.Env, owner string, volumes []string, err error) error {
	switch {
	case err != nil:
		fmt.Fprintf(env.Stdout, "cache    could not tell whether every attached cache volume is marked for "+
			"the host's udev rule: %v\n", err)

		return nil
	case owner == "":
		fmt.Fprintf(env.Stdout, "cache    attached cache volumes not judged: no deployment identity minted "+
			"yet, so this node has attached none\n")

		return nil
	case len(volumes) > 0:
		return fmt.Errorf("node.ebs_s3: cache volumes %s are attached to this instance without a mark in %s, so "+
			"the host's udev reads what their guests wrote as its own (blkid's /dev/disk links, LVM, md); the "+
			"node's next cache sweep marks them and has udev read them again, or detach them",
			strings.Join(volumes, ", "), ebss3.GuestVolumesDir)
	}

	fmt.Fprintf(env.Stdout, "cache    every cache volume attached here is marked for the host's udev rule\n")

	return nil
}

// guestDisksRulePaths are where the guest-disks rule is installed, the one udev reads
// first: a file in /etc/udev/rules.d overrides the one of the same name in /usr/lib.
var guestDisksRulePaths = []string{deploy.GuestDisksRulesRolePath, deploy.GuestDisksRulesPath}

// checkGuestDisksRule fails a node whose host's udev has no rule keeping its marked cache
// volumes from the probe: the rule udev reads (the first of paths that exists) must name
// GuestVolumesDir. A host upgraded by a rollout alone keeps the rule it had, which a
// converge or the package installs (#1719). A file that could not be read is said as
// could-not-tell.
func checkGuestDisksRule(env cli.Env, paths []string) error {
	for _, path := range paths {
		body, err := os.ReadFile(path)

		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			fmt.Fprintf(env.Stdout, "cache    could not tell whether the host's udev keeps cache volumes from "+
				"its probe: %v\n", err)

			return nil
		case !strings.Contains(string(body), "test -e "+ebss3.GuestVolumesDir+"/$$1"):
			return fmt.Errorf("node.ebs_s3: %s does not keep the cache volumes this node marks in %s from the "+
				"host's udev, so it reads what their guests wrote as its own; install this release's package "+
				"or converge the host role, which a rollout alone does not do", path, ebss3.GuestVolumesDir)
		}

		fmt.Fprintf(env.Stdout, "cache    %s keeps the cache volumes this node marks from the host's udev\n", path)

		return nil
	}

	return fmt.Errorf("node.ebs_s3: no udev rule keeps the cache volumes this node attaches from the host's "+
		"probe (%s), so it reads what their guests wrote as its own; install this release's package or "+
		"converge the host role, which a rollout alone does not do", strings.Join(paths, ", "))
}

// reportGuestVolumesMount warns when the marks are on another mount than the root's: one
// mounted after udev's coldplug (a separate /var or /var/lib) hides them from the boot's
// first events,
// so a volume attached across a reboot is probed once before the node runs. A warning,
// never a failure, since the node marks and has udev read its volumes again once it runs.
func reportGuestVolumesMount(env cli.Env, root, dir string) {
	near := dir
	for {
		if _, err := os.Lstat(near); err == nil || !errors.Is(err, fs.ErrNotExist) || near == filepath.Dir(near) {
			break
		}
		near = filepath.Dir(near)
	}

	rootMount, rootErr := mountOfPath(root)
	dirMount, dirErr := mountOfPath(near)

	switch {
	case rootErr != nil || dirErr != nil:
		fmt.Fprintf(env.Stdout, "cache    could not tell whether %s is on the root's mount: %v\n",
			dir, errors.Join(rootErr, dirErr))
	case !rootMount.Holds(dirMount):
		fmt.Fprintf(env.Stdout, "cache    WARNING: %s is on a mount of its own, not the root's: a mount made after "+
			"udev's coldplug hides the marks from the boot's first events, so a cache volume attached across a "+
			"reboot is probed by the host once before the node marks it again\n", dir)
	}
}

func mountOfPath(path string) (regularfile.Mount, error) {
	f, err := os.Open(path)
	if err != nil {
		return regularfile.Mount{}, err
	}
	defer f.Close()

	return regularfile.MountOf(f)
}
