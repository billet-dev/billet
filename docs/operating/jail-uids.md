# Two deployments on one host

A Firecracker node runs each microVM's VMM under a uid of its own, taken from `node.firecracker.jail_uid_min` and `jail_uid_count` (by default 1024 uids from 900000). The jailer relies on that uid as the boundary between microVMs: two VMMs under one uid can signal and trace each other and read what each other's process owns.

A node claims each uid in a directory under its chroot base (`node.firecracker.chroot_base`, by default `/srv/jailer`). Deployments that share a chroot base share those claims, so their ranges may overlap: no uid is ever claimed twice. Two deployments with different chroot bases claim apart, and if their ranges intersect they could hand one uid to two microVMs at once (#1336). So a host keeps one registry of every Firecracker deployment's range and chroot base, and a node refuses to start where a deployment on another chroot base holds a range intersecting its own.

## The registry

The registry is the directory `/run/billet/locks/jail-uids`, beside the egress exclusion under the host's lock directory, which billet's tmpfiles entry makes at boot and the node unit may write. It holds one file per deployment, named for the deployment's id, root's alone (mode 0600 in a 0700 directory), each one JSON object:

```json
{"schema":1,"deployment":"0123456789abcdef0123456789abcdef","base":{"path":"/srv/jailer","dev":2049,"inode":131074},"ranges":[{"min":900000,"count":1024}]}
```

A base is recorded by the path its links resolve to, as the provider follows a link at its base, and an entry's base is the one being registered when its recorded path names that directory now, read again each time: a base removed and made again at its path is still the same base, and an entry whose path names nothing now is no base anyone registers on. Beside the entries, `.lock` is what a registration and a forget take, for at most 30 seconds before they refuse, and `<deployment>.held` is what a running node of that deployment holds for as long as it runs. An entry of a later schema is read for its deployment, its base and its ranges.

- **A node registers at every start**, once its chroot base is proved to hold every jail of its deployment and before anything is built over it, so before any microVM of it can start. A deployment on another base holding an intersecting range refuses the start, naming that deployment, its range and its base. A registry billet cannot read whole (a file it did not write, a link, a directory another account could write) refuses the start too, and never reads as empty.
- **A deployment that changes its range** keeps the range it held before registered beside the new one while a live uid claim under its chroot base (one whose microVM's jail is still there) holds a uid of it, or it cannot tell: its microVMs started before the change still run as those uids. The next start after the last of them ends lets the old range go.
- **What runs a deployment's microVMs beside its node** (an image's verification probe and its completion, and an upgrade's readiness probe) checks the registry the same way and refuses where the node would, writing nothing. It is refused by its own deployment's entry too where that is on another base: a chroot base changed in the configuration, with the node not yet restarted on it, still claims the same uids under the old one.
- **A reboot empties the registry**, as it ends every microVM. Each node registers again when it starts.
- **A node of any other backend registers nothing.**

`billet node jail-uids` prints the registry, one line a deployment: its id, its ranges and its chroot base.

## A range left behind

Nothing removes a deployment's registration but a reboot and `forget`: neither `billet local uninstall` nor a decommission does. A deployment removed from the host leaves its file, which refuses every intersecting range on another base until the host reboots. Forget it, as root:

```sh
billet node jail-uids forget <deployment-id>
```

It removes the file only once that deployment is proved stopped and its range unused:

- its node is not running: the deployment's `.held` lock is free;
- no live uid claim under its chroot base holds a uid in the range (a suspended workspace's jail runs no process and still holds its uid);
- no thread on the host runs with a uid or gid in the range (real, effective, saved or filesystem, each read from every thread's status under `/proc`), which it reads only from the host's first pid namespace, since one inside a container sees only some of the host's processes;
- no network device is owned or grouped by a uid in the range.

Anything else, or anything it could not read, refuses and says which, leaving the registration as it was. A deployment forgotten while stopped is refused at its own next start if another has since registered an intersecting range on another base.

## Choosing a range

Two deployments on one host need either one chroot base or ranges that do not intersect, such as 900000 with a count of 1024 for one and 901024 with a count of 1024 for the other. A range must lie within 100000 to 2000000, as `node.firecracker.jail_uid_min` and `jail_uid_count` are checked at load: below it are root's, the distribution's and people's own uids.

- **`billet init`** for a Firecracker host reads the registry. Where the default range intersects one registered under another chroot base than `/srv/jailer`, it writes as `jail_uid_min` the lowest free block of 1024 from 900000 upward, and says so. It writes none where the default is free, or held on the same base. A registry it cannot read, which needs root, refuses the generation, and so does a host with no block left. The choice is what the registry held when init ran: nothing reserves it, so a deployment registering since, or a reboot emptying the registry, can change the answer, and the node's start judges again.
- **`billet check`** on a Firecracker host says what the node's start would be told: it fails where another deployment's range on another chroot base intersects the node's, and where it cannot read the registry as root. Run without root, it cannot read the registry, says so, and fails nothing, as its egress check does: the node runs as root. It passes over the node's own entry, as the start does, so it does not report an image's probe refused by the node's own entry on its old base after a `chroot_base` change before a restart.
- **A real Firecracker test's sandbox** on a shared host takes a chroot base and a range of its own. A drawn block intersecting any registered range moves to the next free one; one named by `BILLET_TEST_JAIL_UID_MIN` is refused instead. It registers nothing.

Check and init read a chroot base that does not exist yet as shared with no one, so an entry whose recorded base was that same path, removed since, is taken as another base's: they refuse, or choose another range, where the node's start, which makes the base first, would pass.

## Not covered

A node unit of a shape from before #175, which still declares `RuntimeDirectory=billet/locks` (one a rollout left, since it moves the binary and never the units, and the shape `billet node repair-unit` keeps until the converge that follows installs the current unit), removes the whole lock directory at its stop, the registry with it, until the host role installs the packaged unit.
