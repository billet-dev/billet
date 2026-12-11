package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/app"
	"github.com/billet-dev/billet/internal/awscreds"
	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/store/ebss3"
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
	ctx context.Context, env cli.Env, cfg *config.Config, ownerOf func() (string, error), host ebss3.Host,
	unmarked unmarkedGuestVolumes,
) error {
	owner, err := ownerOf()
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

// checkMetalLocal judges what a Firecracker node with node.ebs_s3 keeps of its cache
// volumes on its own host, reading no network, so it runs in maintenance too: the one
// state_dir it may run with (#1719). The udev rule that reads its marks is checkGuestDisks'.
func checkMetalLocal(cfg *config.Config) error {
	return config.CheckFirecrackerEBSS3StateDir(cfg.Node)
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
