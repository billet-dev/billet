package firecracker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/deploymentid"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/regularfile"
)

// jail is one microVM's chroot, as the jailer lays it out.
//
// THE DIRECTORY IS NAMED AFTER THE RESOLVED EXEC FILE, NOT THE PATH BILLET PASSED,
// and that is measured rather than read. The jailer canonicalises --exec-file and
// uses the resulting BASENAME, so pointing it at `/usr/local/bin/firecracker` —
// which the reference host deliberately keeps as a symlink to
// `firecracker-v1.16.1`, so `firecracker --version` always matches what is on disk
// — produces `/srv/jailer/firecracker-v1.16.1/<id>/root`.
//
// Getting this wrong is not a cosmetic error. List enumerates this directory, and a
// List that reads an empty directory reports an inventory with nothing in it — which
// the control plane acts on by freeing the capacity of every lease absent from it,
// while the microVMs those leases paid for are still running. The first attempt at
// this smoke test built the jail under `firecracker/` and firecracker booted into an
// empty chroot and aborted with no message at all.
type jail struct {
	// base is the chroot base directory, the jailer's --chroot-base-dir.
	base string
	// execName is the basename of the resolved firecracker binary.
	execName string
	// id is the jail id, which is billet's instance name.
	id string
}

// dir is the per-VM directory billet owns.
func (j jail) dir() string { return filepath.Join(j.base, j.execName, j.id) }

// root is the chroot itself, which the jailer creates and the VMM sees as `/`.
func (j jail) root() string { return filepath.Join(j.dir(), "root") }

// socket is the VMM's API socket, as seen from the host.
func (j jail) socket() string { return filepath.Join(j.root(), "run", "firecracker.socket") }

// ownerFile records which billet deployment a jail belongs to.
//
// OUTSIDE THE CHROOT, deliberately: `root/` is the VMM's whole filesystem, and
// billet's bookkeeping is not the VMM's business. It also cannot then be confused
// with a resource the guest might reach.
//
// THE MARKER IS WHAT MAKES List SAFE. The chroot base is one directory shared by
// every billet on the machine, so without it two installations enumerate each
// other's microVMs — and List feeds a loop that destroys. It is the same job the
// docker backend's owner LABEL and the ec2 backend's owner TAG do, in the only
// place this backend has to write one.
func (j jail) ownerFile() string { return filepath.Join(j.dir(), "billet-owner") }

// resourceFile records what the HOST allocated for this microVM — its uid, its gid
// and its network device — as opposed to what its lease implies.
//
// OUTSIDE THE CHROOT, like the owner marker, and for a sharper reason: the uid in it
// is the account the VMM runs as, so a VMM that could rewrite this file could make
// teardown release somebody else's uid or delete somebody else's device.
//
// WRITTEN DOWN BECAUSE IT CANNOT BE DERIVED. A device name that fits the kernel's
// 15-character limit cannot encode a 32-character lease id, so it is ALLOCATED — and
// an allocated name is one teardown can only find again by having recorded it.
func (j jail) resourceFile() string { return filepath.Join(j.dir(), "billet-resources") }

// pidFile is where the jailer records the VMM's process id. Named after the
// resolved binary, like the chroot directory, and for the same reason.
func (j jail) pidFile() string { return filepath.Join(j.root(), j.execName+".pid") }

// kernelPath is where the guest kernel lands inside the chroot.
func (j jail) kernelPath() string { return filepath.Join(j.root(), guestKernel) }

// rootDiskPath is where the root disk's device node lands inside the chroot.
func (j jail) rootDiskPath() string { return filepath.Join(j.root(), guestRootDisk) }

// volumePath is a replaceable cache-drive backing path inside the chroot.
func (j jail) volumePath(slot int) string {
	return filepath.Join(j.root(), provider.VolumeSlotID(slot))
}

// The names a jailed VMM sees. They are paths inside the chroot, so they are
// absolute from the guest VMM's point of view and relative to root() from ours.
const (
	guestKernel   = "vmlinux"
	guestRootDisk = "rootdisk"
)

// resolveExec follows a binary's symlinks, returning the real path and the
// directory name the jailer will derive from it.
//
// BOTH, AND THE RESOLVED PATH IS WHAT THE JAILER IS GIVEN. The jailer canonicalises
// --exec-file itself, so handing it the configured symlink would leave billet's
// pinned name and the jailer's chosen one free to disagree the moment an operator
// retargeted it mid-run.
//
// A path that cannot be resolved is an error rather than a fallback to the
// basename: the fallback would be silently wrong for exactly the installation
// layout the reference host uses, and the failure it produces — an empty inventory
// — is the expensive one.
func resolveExec(execFile string) (string, string, error) {
	resolved, err := filepath.EvalSymlinks(execFile)
	if err != nil {
		return "", "", fmt.Errorf("firecracker: resolve %s, which is what the jailer names its "+
			"chroot after: %w", execFile, err)
	}

	name := filepath.Base(resolved)
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "", "", fmt.Errorf("firecracker: %s resolves to %s, which has no file name for "+
			"the jailer to name a chroot after", execFile, resolved)
	}

	// THE JAILER REQUIRES IT, and finding out at launch is finding out per job. It
	// refuses an --exec-file whose name does not contain `firecracker`, so a
	// deployment that renamed the binary gets one sentence at construction instead
	// of a failure on every launch.
	if !strings.Contains(name, "firecracker") {
		return "", "", fmt.Errorf("firecracker: %s resolves to %s, and the jailer refuses an "+
			"--exec-file whose name does not contain \"firecracker\"", execFile, name)
	}

	return resolved, name, nil
}

// checkSocketPath refuses a layout whose API socket billet could not dial.
//
// A UNIX SOCKET ADDRESS IS A FIXED-SIZE FIELD — 108 bytes on Linux, 104 on darwin —
// and the VMM's socket sits at the bottom of a path billet composes: the chroot
// base, the resolved binary's name, `billet-` plus a 32-character lease id, then
// `root/run/firecracker.socket`. The jailer's own default base leaves only a
// handful of characters spare, so a slightly longer one is not an exotic
// configuration.
//
// THE VMM IS UNAFFECTED, WHICH IS WHY THIS IS BILLET'S PROBLEM ALONE. Inside the
// jail the same socket is `/run/firecracker.socket`, so firecracker binds it
// happily and billet — dialling from outside, by the full path — gets `bind:
// invalid argument`. Per launch, at the point where the compute has already been
// cloned, and naming no field.
//
// CHECKED AGAINST A FULL-LENGTH ID rather than the one in hand, so the answer does
// not depend on which lease happened to be launched first.
func checkSocketPath(base, execName string) error {
	widest := jail{base: base, execName: execName, id: provider.InstanceName(strings.Repeat("0", leaseIDLength))}

	if got, limit := len(widest.socket()), maxSocketPath; got > limit {
		return fmt.Errorf("firecracker: a microVM's api socket would be %d bytes at %s, and the "+
			"operating system's limit for one is %d; shorten node.firecracker.chroot_base",
			got, widest.socket(), limit)
	}

	return nil
}

// leaseIDLength is how many characters alloc's lease ids carry. Hard-coded rather
// than imported, because a provider may not reach up into the allocator — and a
// value that grew would make this check optimistic rather than wrong, which is the
// direction that fails loudly at the next launch instead of silently.
const leaseIDLength = 32

// maxSocketPath is what a unix socket address can hold on this platform, less the
// terminator. Taken from the kernel's own structure rather than from a constant
// billet would have to keep in step: it is 108 on Linux and 104 on darwin.
const maxSocketPath = len(unix.RawSockaddrUnix{}.Path) - 1

// build lays out everything the VMM needs inside its chroot, before the jailer runs.
//
// THE JAILER CREATES ONLY WHAT IT KNOWS ABOUT — measured, that is /dev/kvm,
// /dev/net/tun, /dev/userfaultfd and /dev/urandom. The kernel image and the root
// disk are billet's to place, and a chroot means placing them INSIDE it: a path
// that is correct from the host is meaningless to a process whose root has moved.
// ErrJailExists is returned when a lease's chroot survived a previous run.
//
// A SENTINEL BECAUSE THE UNWIND MUST NOT TOUCH IT. Every other launch failure
// unwinds what the launch MADE; this one is a refusal to touch what was already
// there, so tearing it down would destroy the state of a microVM this launch never
// created — and the error would still be telling the operator it had been left
// alone.
var ErrJailExists = errors.New("a previous microVM for this lease was not cleaned up")

// claim creates the jail directory and marks it as this deployment's, before
// anything else exists.
//
// FIRST, AND SEPARATE FROM THE REST, because the marker is what makes a half-built
// jail attributable. It is synced with both directory entries before claim returns,
// so anything allocated after this call has durable deployment ownership.
//
// PUBLISHED WITH ITS MARKER IN ONE STEP (#1086): the directory and its marker are made
// under a staging name (claimStagingPrefix, which names no lease, so no inventory reads
// it), synced, and renamed to the jail's name, refusing one that exists. A crash before
// the rename leaves only a staging directory, which List removes (sweepClaimStaging);
// one after it leaves a whole claim. Before, a crash between the directory and its
// marker left a jail named for a lease with no marker, which List refuses, so the whole
// node took no work until an operator removed it.
func (p *Provider) claim(j jail) error {
	execDir := filepath.Dir(j.dir())

	if err := os.MkdirAll(execDir, 0o755); err != nil {
		return fmt.Errorf("firecracker: create the chroot base at %s: %w",
			execDir, err)
	}

	// EVERY DIRECTORY A JAILER HAS BUILT IN, not just this binary's. The publication's
	// rename refuses a name that exists, atomically, and is what settles a race between
	// two launches of one lease, but it only sees the CURRENT exec directory — so after
	// a binary bump a lease whose old jail survived would be allowed a second one, and
	// then two jails share one clone name and one device while Find and Destroy act on
	// whichever sorts first.
	if existing, found, err := p.findJail(j.id); err != nil {
		return err
	} else if found {
		return fmt.Errorf("firecracker: %w: %s already exists, and the jailer cannot reuse it",
			ErrJailExists, existing.dir())
	}

	stagingDir, err := os.MkdirTemp(execDir, claimStagingPrefix+j.id+"-")
	if err != nil {
		return fmt.Errorf("firecracker: stage the jail for %s: %w", j.id, err)
	}

	if err := os.Chmod(stagingDir, 0o755); err != nil {
		return errors.Join(fmt.Errorf("firecracker: stage the jail for %s: %w", j.id, err),
			p.dropClaimStaging(stagingDir))
	}

	staged := jail{base: j.base, execName: j.execName, id: filepath.Base(stagingDir)}

	claimErr := p.writeOwner(staged)
	if claimErr == nil {
		// THE BOOT THE CLAIM IS MADE IN, WHOLE AND SYNCED BEFORE ANY VMM EXISTS (#1392), which
		// a stop that finds the VMM's cgroup publishes by a rename (markCgroup).
		claimErr = p.writeCgroupPending(staged)
	}

	if claimErr != nil {
		// THIS CALL MADE THE STAGING DIRECTORY, and no jail of the lease's name exists.
		return errors.Join(claimErr, p.dropClaimStaging(stagingDir))
	}

	// A SEAM FOR A TEST, which stands for the process dying here: nothing is undone.
	if p.claimStagedHook != nil {
		if err := p.claimStagedHook(j.id); err != nil {
			return err
		}
	}

	// RENAMED ONLY IF THE NAME IS FREE, atomically: two launches of one lease both staging
	// end with one jail, and the other refused. A plain Mkdir and Stat-then-create both lose
	// that race, and it would surface later and messily, as the jailer's mknod refusing an
	// existing /dev/net/tun.
	if err := publishClaim(execDir, filepath.Base(stagingDir), j.id); err != nil {
		if errors.Is(err, os.ErrExist) {
			// Reusing an id whose chroot survived fails inside the jailer with
			// `Failed to create /dev/net/tun via mknod inside the jail: File
			// exists` — measured — which names a device rather than the leftover
			// that caused it.
			return errors.Join(fmt.Errorf("firecracker: %w: %s already exists, and the jailer cannot reuse it",
				ErrJailExists, j.dir()), p.dropClaimStaging(stagingDir))
		}

		return errors.Join(fmt.Errorf("firecracker: publish the jail at %s: %w", j.dir(), err),
			p.dropClaimStaging(stagingDir))
	}

	syncErr := p.syncDir(execDir)
	if syncErr == nil {
		syncErr = p.syncDirectoryAncestors(execDir)
	}

	if syncErr != nil {
		// THIS CALL PUBLISHED THE JAIL, so unlike ErrJailExists there is no previous microVM
		// to preserve. Leaving it with its parent's entry unsynced would let a crash undo the
		// claim after anything was allocated on it.
		removeErr := j.remove()
		if removeErr == nil {
			removeErr = p.syncDir(execDir)
		}

		return errors.Join(fmt.Errorf("firecracker: sync the jail published at %s: %w", j.dir(), syncErr),
			removeErr)
	}

	return nil
}

// claimStagingPrefix begins the name a jail is built under before it is published
// (claim): a dot, so it names no lease (provider.LeaseOf) and no inventory reads it.
const claimStagingPrefix = ".claim-"

// claimStagingFiles is everything a claim writes before it publishes, each a regular
// file: a staging directory holding anything else is not one a claim left, and is not
// removed.
var claimStagingFiles = map[string]bool{
	"billet-owner": true, pendingCgroupFile: true, pendingCgroupFile + ".new": true,
}

// publishClaim renames a staged jail to the lease's name in execDir, refusing a name
// that exists (os.ErrExist). The caller syncs execDir.
func publishClaim(execDir, staging, id string) error {
	dir, err := os.Open(execDir)
	if err != nil {
		return err
	}

	defer dir.Close()

	if err := renameNoReplace(int(dir.Fd()), staging, int(dir.Fd()), id); err != nil {
		if errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOTEMPTY) {
			return fmt.Errorf("%w: %w", os.ErrExist, err)
		}

		if errors.Is(err, unix.EINVAL) {
			// A FILESYSTEM WITHOUT A RENAME THAT REFUSES ITS TARGET answers EINVAL, which would
			// otherwise read as a bad argument from billet.
			return fmt.Errorf("the filesystem under %s cannot rename without replacing, "+
				"which a jail's publication needs: %w", execDir, err)
		}

		return err
	}

	return nil
}

// dropClaimStaging removes a staging directory this process made and never published.
func (p *Provider) dropClaimStaging(stagingDir string) error {
	if err := os.RemoveAll(stagingDir); err != nil {
		return fmt.Errorf("firecracker: remove the staged jail %s: %w", stagingDir, err)
	}

	return p.syncDir(filepath.Dir(stagingDir))
}

// sweepClaimStaging removes every staging directory a claim left in execDir (#1086):
// one cut short by a crash before its rename. The caller holds the whole lifecycle
// gate, so no claim is in flight. One holding anything a claim does not write is left,
// and said: it is not a claim's.
//
// WHOEVER'S DEPLOYMENT STAGED IT, without reading its marker: nothing is allocated for
// a jail before its publication, so a staging directory holds nothing of anyone's but
// the claim's own files.
func (p *Provider) sweepClaimStaging(execDir string, entries []os.DirEntry) {
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), claimStagingPrefix) {
			continue
		}

		path := filepath.Join(execDir, entry.Name())

		inside, err := os.ReadDir(path)
		if err != nil {
			p.log.Warn("could not read a staged jail a claim left", "path", path, "error", err)

			continue
		}

		foreign := slices.ContainsFunc(inside, func(e os.DirEntry) bool {
			return !claimStagingFiles[e.Name()] || !e.Type().IsRegular()
		})
		if foreign {
			p.log.Warn("left a staged jail that holds more than a claim writes", "path", path)

			continue
		}

		if err := p.dropClaimStaging(path); err != nil {
			p.log.Warn("could not remove a staged jail a claim left", "path", path, "error", err)
		}
	}
}

// syncDirectoryAncestors persists every parent edge to the filesystem root. An
// existing directory is not a durability boundary: another process may have made
// its entry visible without syncing the parent yet.
func (p *Provider) syncDirectoryAncestors(path string) error {
	for current := filepath.Dir(path); ; current = filepath.Dir(current) {
		if err := p.syncDir(current); err != nil {
			return fmt.Errorf("firecracker: sync the ownership path through %s: %w",
				current, err)
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func (p *Provider) build(
	j jail,
	device, kernel string,
	res resources,
	volumes []provider.VolumeMount,
	cacheEnabled bool,
) error {
	if err := os.MkdirAll(j.root(), 0o700); err != nil {
		return fmt.Errorf("firecracker: create the jail at %s: %w", j.root(), err)
	}

	if err := p.mknod(j.rootDiskPath(), device, res.UID, res.GID); err != nil {
		return err
	}

	slots := len(volumes)
	if cacheEnabled {
		slots = provider.MaxVolumes
	}

	for slot := range slots {
		path := j.volumePath(slot)
		if slot < len(volumes) {
			if err := p.mknod(path, volumes[slot].Device, res.UID, res.GID); err != nil {
				return err
			}

			continue
		}

		// A ZERO-LENGTH PLACEHOLDER IS FIRECRACKER'S SUPPORTED RUNTIME-SWAP
		// CONTRACT. The guest must not mount or access it before PATCH /drives
		// replaces the path; the cache action is the cooperative guest that enforces
		// that half.
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return fmt.Errorf("firecracker: reserve cache drive slot %d for %s: %w", slot, j.id, err)
		}
	}

	// THE CHROOT, AFTER EVERYTHING IN IT THAT THE VMM MUST OWN. The jailer drops to
	// this uid before exec and the VMM writes its log and its socket in here, so the
	// directory has to be the account's — and chowning as each file appeared would
	// leave a window where a partly-built jail is already writable by it.
	if err := p.chown(j.root(), res.UID, res.GID); err != nil {
		return err
	}

	// AND THE KERNEL LAST, AFTER THE CHOWN, WHICH IS THE WHOLE REASON FOR THE ORDER.
	//
	// It is placed as a hard LINK to the operator's only copy, so it is the same
	// inode — and chowning a link chowns the file. Handing it to the jail uid would
	// give the account every VMM runs as the power to chmod and rewrite the kernel
	// that every later microVM on the host boots, persistently, without ever leaving
	// the chroot.
	//
	// An earlier version narrowed the chown from the jail to the chroot believing
	// that protected it. It did not: the kernel lives INSIDE the chroot, because the
	// VMM has to open it by a path under its own root. Placing it afterwards is what
	// actually keeps it, and the preflight proves it is readable without being owned.
	return p.placeKernel(j, kernel)
}

// writeOwner records the deployment this jail belongs to.
func (p *Provider) writeOwner(j jail) error {
	marker, err := os.OpenFile(j.ownerFile(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("firecracker: record which deployment owns %s: %w", j.dir(), err)
	}

	if _, err := marker.WriteString(p.owner + "\n"); err != nil {
		return errors.Join(fmt.Errorf("firecracker: write which deployment owns %s: %w", j.dir(), err),
			marker.Close())
	}

	if err := p.syncFile(marker); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync which deployment owns %s: %w", j.dir(), err),
			marker.Close())
	}

	if err := marker.Close(); err != nil {
		return fmt.Errorf("firecracker: close the owner marker for %s: %w", j.dir(), err)
	}

	if err := p.syncDir(j.dir()); err != nil {
		return fmt.Errorf("firecracker: sync the owner marker in %s: %w", j.dir(), err)
	}

	if err := p.syncDir(filepath.Dir(j.dir())); err != nil {
		return fmt.Errorf("firecracker: sync the jail entry for %s: %w", j.dir(), err)
	}

	return nil
}

// writeResources records what a microVM was allocated.
func (p *Provider) writeResources(j jail, res resources) error {
	encoded, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("firecracker: encode the resources of %s: %w", j.id, err)
	}

	// WRITTEN BESIDE AND RENAMED, never truncated in place. This file is the only
	// record of what a microVM holds, and `resourcesOf` treats a file that is THERE
	// and unreadable as an error rather than as nothing — deliberately, because
	// releasing a guess is worse than releasing nothing.
	//
	// Those two together mean a crash midway through a plain write leaves invalid
	// JSON that makes EVERY later Destroy of that jail fail, permanently, with only
	// an operator able to clear it. A rename is atomic, so the file is either the
	// previous content or the new content and never half of either.
	staged, err := os.CreateTemp(j.dir(), ".resources-")
	if err != nil {
		return fmt.Errorf("firecracker: stage the resources of %s: %w", j.id, err)
	}

	defer os.Remove(staged.Name())

	if err := staged.Chmod(0o600); err != nil {
		return errors.Join(fmt.Errorf("firecracker: set the mode of the resources of %s: %w", j.id, err),
			staged.Close())
	}

	if _, err := staged.Write(append(encoded, '\n')); err != nil {
		return errors.Join(fmt.Errorf("firecracker: write the resources of %s: %w", j.id, err),
			staged.Close())
	}

	// SYNCED BEFORE THE RENAME. A rename that lands before the bytes do leaves the
	// name pointing at a file the crash emptied, which is the state this is avoiding.
	if err := p.syncFile(staged); err != nil {
		return errors.Join(fmt.Errorf("firecracker: sync the resources of %s: %w", j.id, err),
			staged.Close())
	}

	if err := staged.Close(); err != nil {
		return fmt.Errorf("firecracker: close the staged resources of %s: %w", j.id, err)
	}

	if err := os.Rename(staged.Name(), j.resourceFile()); err != nil {
		return fmt.Errorf("firecracker: record what %s was allocated: %w", j.id, err)
	}

	if err := p.syncDir(j.dir()); err != nil {
		return fmt.Errorf("firecracker: sync what %s was allocated: %w", j.id, err)
	}

	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}

	defer directory.Close()

	return directory.Sync()
}

// resourcesOf reads what a microVM was allocated.
//
// AN ABSENT FILE IS THE ZERO VALUE AND NOT AN ERROR, because a launch is interrupted
// between claiming a jail and filling it far more easily than the file is corrupted —
// and teardown must still be able to remove a jail that never got that far. A file
// that is THERE and unreadable is an error: something was allocated and billet cannot
// tell what, so releasing nothing is better than releasing a guess.
func resourcesOf(j jail) (resources, error) {
	raw, err := os.ReadFile(j.resourceFile())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return resources{}, nil
		}

		return resources{}, fmt.Errorf("firecracker: read what %s was allocated: %w", j.id, err)
	}

	var res resources
	if err := json.Unmarshal(raw, &res); err != nil {
		return resources{}, fmt.Errorf("firecracker: %s does not hold a resource record billet "+
			"wrote", j.resourceFile())
	}

	return res, nil
}

// claimedResources reads a running jail's record again, refusing one that is not the
// claim given: resourcesOf answers an absent record as nothing claimed, which a
// teardown needs and a write that adds to the claim must not take as a record to write.
func claimedResources(j jail, claimed resources) (resources, error) {
	res, err := resourcesOf(j)
	if err != nil {
		return resources{}, err
	}

	if res.UID != claimed.UID || res.Tap != claimed.Tap || res.UID <= 0 || res.Tap == "" {
		return resources{}, fmt.Errorf("firecracker: %s's record is not the one its claim wrote", j.id)
	}

	return res, nil
}

// ownerOf reads the deployment a jail belongs to.
//
// THREE ANSWERS, NOT TWO, because the caller destroys. A marker that says another
// deployment and a marker billet could not READ are different facts: the first is
// somebody else's microVM, the second is billet's own bookkeeping failing. Both are
// left alone, and only a marker that matches admits a jail to the inventory.
func ownerOf(j jail) (string, error) {
	raw, err := os.ReadFile(j.ownerFile())
	if err != nil {
		return "", err
	}

	return parseOwnerRecord(raw)
}

func parseOwnerRecord(raw []byte) (string, error) {
	if len(raw) < 2 || raw[len(raw)-1] != '\n' || bytes.Count(raw, []byte{'\n'}) != 1 {
		return "", errors.New("deployment owner record is not one newline-terminated identity")
	}

	owner := string(raw[:len(raw)-1])
	if err := deploymentid.Validate(owner); err != nil {
		return "", fmt.Errorf("deployment owner record: %w", err)
	}

	return owner, nil
}

// placeKernel puts the guest kernel where the jailed VMM can open it.
//
// A HARD LINK FIRST, because the kernel is tens of megabytes and every microVM
// needs the same one — the reference host's is 44MB, so a copy per job is 44MB of
// writes and 44MB of page cache for a file that never changes. A link across
// filesystems is impossible rather than slow, so a copy is the fallback and not an
// error.
//
// AND THE LINK IS NEVER GIVEN AWAY. A hard link is the SAME INODE, so chowning the
// name inside the jail would chown the operator's one and only kernel on the host —
// handing it to the account every VMM on the machine runs as. The owner of a file
// may chmod it and write to it, and a VMM is precisely the process the jailer exists
// to contain: one escape would rewrite the kernel that every later microVM boots,
// persistently, without ever leaving the chroot. build's chown covers root/ and this
// stays owned by whoever installed it; the VMM only ever reads it.
//
// WORLD-READABLE, because that is what the jailed account needs and all it needs.
// The file is a kernel image rather than a secret.
func (p *Provider) placeKernel(j jail, kernel string) error {
	if err := os.Link(kernel, j.kernelPath()); err == nil {
		return nil
	}

	src, err := os.Open(kernel)
	if err != nil {
		return fmt.Errorf("firecracker: open the guest kernel %s: %w", kernel, err)
	}

	defer src.Close()

	dst, err := os.OpenFile(j.kernelPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return fmt.Errorf("firecracker: create %s: %w", j.kernelPath(), err)
	}

	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()

		return fmt.Errorf("firecracker: copy the guest kernel into %s: %w", j.kernelPath(), err)
	}

	if err := dst.Close(); err != nil {
		return fmt.Errorf("firecracker: finish writing %s: %w", j.kernelPath(), err)
	}

	return nil
}

// execDirs lists every directory under the chroot base a jailer has ever built in.
//
// EVERY ONE, NOT JUST THIS BINARY'S, AND THAT IS THE POINT. The chroot is named
// after the RESOLVED --exec-file, and the reference host installs firecracker as a
// versioned filename behind a stable symlink precisely so a version can be bumped
// and rolled back. Retarget that symlink and restart billet — which is a documented
// flow, and which billet promises leaves running jobs running — and every guest
// started before the bump sits under the OLD name.
//
// Reading only the current one would then return an inventory that is empty, short
// and error-free, and the control plane frees the capacity of every lease absent
// from it. A binary upgrade would silently resell every running job's machine. So
// billet looks in all of them, and the owner marker is what keeps that safe: it is
// what decides whose microVM a jail holds, not the directory it happens to be in.
func (p *Provider) execDirs() ([]string, error) {
	entries, err := os.ReadDir(p.cfg.ChrootBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A host that has never launched anything has no such directory, and
			// refusing there would make the first sweep on a fresh host a failure.
			return nil, nil
		}

		return nil, fmt.Errorf("firecracker: list the chroot base %s: %w", p.cfg.ChrootBase, err)
	}

	var dirs []string

	for _, entry := range entries {
		// THE JAILER'S OWN RULE, which is what bounds this to directories it made:
		// it refuses an --exec-file whose name does not contain `firecracker`, so
		// nothing else it built is here. Anything else under the base belongs to
		// something that is not billet and is left alone.
		if entry.IsDir() && strings.Contains(entry.Name(), "firecracker") {
			dirs = append(dirs, entry.Name())
		}
	}

	// THE CURRENT BINARY'S DIRECTORY IS ALWAYS ONE OF THEM, even before it exists,
	// so a caller looking for a jail this process is about to create finds the same
	// answer as one looking for a jail it already made.
	if !slices.Contains(dirs, p.execName) {
		dirs = append(dirs, p.execName)
	}

	return dirs, nil
}

// findJail locates an existing jail for an instance, wherever a jailer put it.
func (p *Provider) findJail(name string) (jail, bool, error) {
	dirs, err := p.execDirs()
	if err != nil {
		return jail{}, false, err
	}

	for _, dir := range dirs {
		j := jail{base: p.cfg.ChrootBase, execName: dir, id: name}

		if _, err := os.Stat(j.dir()); err == nil {
			return j, true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			// NOT "NOT FOUND". A directory billet could not stat is not evidence
			// that no microVM is there, and the caller's next move on a miss is to
			// conclude nothing started.
			return jail{}, false, fmt.Errorf("firecracker: look for a microVM at %s: %w",
				j.dir(), err)
		}
	}

	return jail{}, false, nil
}

// errAcrossMount is a removal that met a mount beneath what it removes.
var errAcrossMount = errors.New("a mount of its own is beneath it, which a jail's removal never crosses; " +
	"unmount it, and the next teardown finishes")

// removeOnMount removes name beneath dir and everything under it, following no link and only on the
// mount it is handed, which mountOf reads (#1383): RemoveAll descends into a mount beneath what it
// removes, a bind mount of the same filesystem among them, and empties it before the mountpoint answers
// EBUSY. A directory on another mount stops it with errAcrossMount, before anything in that directory
// is taken; what was removed before it stays removed, all of it the jail's own. A name that is not
// there is nothing to remove.
func removeOnMount(dir *os.File, mount regularfile.Mount, name string,
	mountOf func(*os.File) (regularfile.Mount, error),
) error {
	var st unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}

		return err
	}

	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}

		return nil
	}

	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}

	if err != nil {
		return err
	}

	child := os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name))
	defer child.Close()

	on, err := mountOf(child)
	if err != nil {
		return err
	}

	if !mount.Holds(on) {
		return fmt.Errorf("%s: %w", child.Name(), errAcrossMount)
	}

	// A BATCH AT A TIME, as RemoveAll reads: the chroot is the VMM account's to fill.
	for {
		names, err := child.Readdirnames(1024)

		for _, n := range names {
			if err := removeOnMount(child, mount, n, mountOf); err != nil {
				return err
			}
		}

		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return err
		}
	}

	if err := unix.Unlinkat(int(dir.Fd()), name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}

	return nil
}

// removeIfRemainder removes j's directory where it holds no owner marker and nothing else, and answers
// whether it is gone (#1383). That is the one state a removal stopped between its owner marker and its
// directory leaves: a jail is published with its marker already in it (claim), and its removal unlinks
// the marker second to last, so without this every later List refused the whole host over it. A jail
// with anything in it, a marker that cannot be read, or a link at its path is left as it was. rmdir
// takes only an empty directory, never a link or a file, and a claim cannot be published into one,
// since its rename refuses a name that is there.
func (j jail) removeIfRemainder() (bool, error) {
	if _, err := os.Lstat(j.ownerFile()); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	switch err := unix.Rmdir(j.dir()); {
	case err == nil, errors.Is(err, unix.ENOENT):
		return true, nil
	case errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.EEXIST), errors.Is(err, unix.ENOTDIR):
		return false, nil
	default:
		return false, err
	}
}

// removeSocketBeneath removes j's VMM socket through its chroot as a root of its own (os.Root),
// which resolves every name beneath it and refuses one that leaves it: whatever is under the
// socket's name, a directory a VMM made among them, and a link at run, which is unlinked
// itself, never followed. A chroot or a socket that is not there is nothing to remove.
//
// ABSENT ONLY ON PROOF: a lookup or a removal that fails stops the jail's removal before the
// pid file can go, rather than leave a socket with no pid file beside it for every later
// Destroy.
func removeSocketBeneath(j jail) error {
	info, err := os.Lstat(j.root())

	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.IsDir():
		// A LINK AT THE CHROOT ITSELF: j.dir() is root's, so only root made it; the removal
		// unlinks it without following it.
		return nil
	}

	root, err := os.OpenRoot(j.root())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}
	defer root.Close()

	run, err := filepath.Rel(j.root(), filepath.Dir(j.socket()))
	if err != nil {
		return err
	}

	switch info, err := root.Lstat(run); {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !info.IsDir():
		// A LINK, OR ANYTHING ELSE, AT run: unlinked itself, so nothing reaches the socket through it.
		if err := root.Remove(run); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	}

	name := filepath.Join(run, filepath.Base(j.socket()))

	switch info, err := root.Lstat(name); {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		// A DIRECTORY UNDER ITS NAME, which only a VMM makes: gone, beneath the chroot, before
		// the pid file is.
		return root.RemoveAll(name)
	}

	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// remove takes a jail and everything in it away.
//
// MANDATORY ON TEARDOWN rather than tidy. The jailer refuses an id whose chroot
// still exists, so a jail left behind is a lease that can never be relaunched — and
// the directory holds a hard link to the guest kernel and a device node, neither of
// which anything else will collect.
//
// WHAT SAYS WHOSE IT IS GOES LAST: the chroot first, where a removal stops on a mount or a
// device the kernel holds, then everything else beside it, then the record of what the host
// allocated, then the owner marker, then the directory. A removal that stops partway leaves a
// jail a later Destroy can still read and authorise, and so retry, never one it refuses for
// a marker that went first (#1284).
func (j jail) remove() error {
	fail := func(path string, err error) error {
		return fmt.Errorf("firecracker: remove the jail at %s (%s): %w", j.dir(), filepath.Base(path), err)
	}

	// THE JAIL ITSELF, NEVER WHAT A LINK AT ITS PATH NAMES, every removal below resolving
	// through it: a link there is unlinked itself, as a removal of the whole path always did.
	switch info, err := os.Lstat(j.dir()); {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fail(j.dir(), err)
	case !info.IsDir():
		if err := os.Remove(j.dir()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(j.dir(), err)
		}

		return nil
	}

	// THE VMM'S SOCKET BEFORE ITS PID FILE: one with no pid file beside it is a VMM that could
	// not be told gone (vmmPID), which a removal that stopped between the two would leave for
	// every later Destroy.
	//
	// ONLY BENEATH THE CHROOT, resolved there and never through a link that leaves it: the VMM
	// had the chroot, so a link it left, or put there between a check and the unlink, would
	// carry the unlink to another jail's socket. One that leaves it is left to the removal
	// below, which unlinks it. AND ONLY WHAT A SOCKET CAN BE: a directory under its name, which
	// no VMM makes, is left to the removal below too, rather than refuse every Destroy for ever.
	if err := removeSocketBeneath(j); err != nil {
		return fail(j.socket(), err)
	}

	// ON THE JAIL'S OWN MOUNT ALONE, by descriptor (#1383): a mount beneath it, a resume's scratch
	// (#514) among them, stops the removal before anything of it is taken.
	dir, err := os.OpenFile(j.dir(), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fail(j.dir(), err)
	}
	defer dir.Close()

	mount, err := regularfile.MountOf(dir)
	if err != nil {
		return fail(j.dir(), err)
	}

	if err := removeOnMount(dir, mount, filepath.Base(j.root()), regularfile.MountOf); err != nil {
		return fail(j.root(), err)
	}

	entries, err := os.ReadDir(j.dir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fail(j.dir(), err)
	}

	// AND THE CGROUP'S RECORDS, kept with the ownership through every removal that can fail, so a
	// retry finds them and needs no inode to make one again (#1392).
	last := map[string]bool{
		filepath.Base(j.resourceFile()): true, filepath.Base(j.ownerFile()): true,
		hadCgroupFile: true, pendingCgroupFile: true,
	}

	for _, e := range entries {
		if last[e.Name()] {
			continue
		}

		if err := removeOnMount(dir, mount, e.Name(), regularfile.MountOf); err != nil {
			return fail(e.Name(), err)
		}
	}

	// THE CGROUP'S RECORDS BEFORE WHAT SAYS WHOSE THE JAIL IS, which goes last (#1284): with the
	// chroot gone, the cgroup is emptied until it is removed after the jail, so a retry reads
	// its VMM's end from it whatever the records say.
	for _, path := range []string{
		filepath.Join(j.dir(), hadCgroupFile), filepath.Join(j.dir(), pendingCgroupFile),
		j.resourceFile(), j.ownerFile(), j.dir(),
	} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(path, err)
		}
	}

	return nil
}
