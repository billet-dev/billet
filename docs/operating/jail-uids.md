# Two deployments on one host

A Firecracker node runs each microVM's VMM under a uid of its own, taken from `node.firecracker.jail_uid_min` and `jail_uid_count` (by default 1024 uids from 900000). The jailer relies on that uid as the boundary between microVMs: two VMMs under one uid can signal and trace each other and read what each other's process owns. Each deployment keeps its uid claims to itself, so two deployments whose ranges intersect could hand one uid to two microVMs at once (#1336).

So a host keeps one registry of every Firecracker deployment's range, and a node refuses to start where another deployment's range intersects its own.

## The registry

The registry is the directory `/run/billet/locks/jail-uids`, beside the egress exclusion under the host's lock directory, which billet's tmpfiles entry makes at boot and the node unit may write. It holds one file per deployment, named for the deployment's id, root's alone (mode 0600 in a 0700 directory), each one JSON object:

```json
{"deployment":"0123456789abcdef0123456789abcdef","ranges":[{"min":900000,"count":1024}]}
```

`.lock` beside them is what a registration and a forget take, for at most 30 seconds before they refuse.

- **A node registers at every start**, before it builds its provider and so before any microVM of it can start. Another deployment's range intersecting its own refuses the start, naming that deployment and its range. A registry billet cannot read whole (a file it did not write, a link, a directory another account could write) refuses the start too, and never reads as empty.
- **A deployment that changes its range** keeps the range it held before registered beside the new one while a uid claim under its chroot base still holds a uid of it, or it cannot tell: its microVMs started before the change still run as those uids. The next start after the last of them ends lets the old range go.
- **A reboot empties the registry**, as it ends every microVM. Each node registers again when it starts.
- **An upgrade's readiness probe registers nothing**, and nor does a node of any other backend.

`billet node jail-uids` prints the registry, one line a deployment.

## A range left behind

A deployment removed from the host without its uninstall leaves its file, which refuses every intersecting range until the host reboots. Forget it, as root:

```sh
billet node jail-uids forget <deployment-id>
```

It removes the file only once nothing on the host is using the range: no process runs with a uid or gid in it (real, effective, saved or filesystem, each read from `/proc`), and no network device is owned or grouped by one. A process or a device in the range, or anything it could not read, refuses and says which, leaving the registration as it was.

## Choosing a range

Two deployments on one host need ranges that do not intersect, such as 900000 with a count of 1024 for one and 901024 with a count of 1024 for the other. A range must lie within 100000 to 2000000, as `node.firecracker.jail_uid_min` and `jail_uid_count` are checked at load: below it are root's, the distribution's and people's own uids. A real Firecracker test's sandbox on a shared host takes a range of its own and registers nothing.
