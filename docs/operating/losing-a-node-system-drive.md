# Losing a node's system drive

A Firecracker node that bootstraps its own Ceph keeps the cluster's only monitor on its system drive, beside the operating system, `/etc/billet`, `/etc/ceph` and the node's state directory. Its OSD drives hold every image and cache, but without the monitor's store nothing can find them. A node whose system drive is a mirror survives one drive's death; a node on a single system drive (the reference node once its second drive becomes the root pool, [#707](https://github.com/billet-dev/billet/issues/707)) comes back only from a backup. This page is that backup, and the restore you run when the drive has died ([ADR-058](../reference/decisions/adr-058-node-host-archive.md)).

## What is backed up

`billet node backup` archives, as root:

| What | From | Restored |
|---|---|---|
| The Ceph monitor's store | `/var/lib/ceph/<fsid>/mon.<host>/store.db`, copied from the monitor stopped for a moment | live |
| The cephadm daemons' directories (keyrings, configs, `unit.run` files) and their systemd units | `/var/lib/ceph/<fsid>` and `/etc/systemd/system/ceph-<fsid>*`, `ceph.target` | live |
| The cluster's configuration and keyrings | `/etc/ceph` | live |
| billet's configuration and the node's certificate | from `/etc/billet`: `billet.yaml` and its copies, the guest network (`network/`, `network.nft`), and the certificate, key and authority `node.tls` names there; nothing else, so never `backup.env` or anything of a control plane on the same host | live |
| The node's identity | from `node.state_dir`: `deployment-id`, its jailer records, the images its control plane accepts, its interception authority, its own addresses | live |
| What the node held | from `node.state_dir`: its custody records, its root pool's registry, its endings, its jobs' usage, and anything newer billet has not classed | beside the state, in `<node.state_dir>/restored-<archive>/`, never live |

Left out, because they refill or are rebuilt: the npm cache, the Git mirrors, the cache volumes' mount points, the jobs' step logs and the guest images' kernels (`billet images pull` brings them back). Each archive's manifest lists what it left out.

**The monitor is stopped for its store to be copied.** Ceph 20.2 cannot back a running monitor up, so the backup proves the monitor is in quorum, stops it, hard-links its store's tables and copies the rest, starts it again and waits for its quorum. Measured on a throwaway host on 2026-12-06 (Ceph 20.2.3), the monitor was stopped for 300 to 611 ms and the whole backup took 3.9 s; on the reference node the same day it was stopped 8.4 s, almost all of it the monitor's own shutdown after three weeks of uptime, and the run took 19 s. While it is stopped, whatever needs the monitor (a new RBD map, a clone, a snapshot) waits for it; a device already mapped goes on reading and writing its OSDs. A monitor that is not in quorum is never stopped; once stopped, its store is copied only under RocksDB's own lock on it, so a monitor still holding the store, or one started meanwhile, never tears the copy; and one that does not come back fails the backup, which says to start it by hand. A run killed while the monitor was stopped leaves its copy beside the cluster's directory, and the next run starts the monitor before anything else. On a cluster with more than one monitor, the store is not archived at all: a monitor is replaced from the others.

## How often, and where

The packaged `billet-node-backup.timer` runs `billet-node-backup.service` once a night between 02:00 and 05:00 UTC. It asks every half hour of that window (02:00 to 04:30, each spread by up to 25 minutes), and the backup takes nothing while an archive under 4 hours old is there that verifies and, with `backup.s3`, that the bucket holds (`--unless-newer-than 4h`), so a host that is up at any slot from 02:00 to 04:30, or whose timer a boot or a converge starts by then, backs up once that night. It never catches up a missed night outside the window, which would stop the monitor at whatever hour the host came back. Instead `billet check` warns once the newest archive is past a day and the window (27 hours), and the host role's Ceph health alert mails that once, and a missing backup directory, or one with no archive, once as no backup once the timer has been enabled that long. The host role renders the half-hour slots only once the installed billet takes the flag, so a host gets them at the converge after its upgrade to a release that has it; a release rolled back to one without it (by `billet rollout` or `host-upgrade --allow-downgrade`) fails each night's run on the flag until the next converge renders the one-slot units again, and the alert mails it (#1696: a single calendar time a night skipped the whole night whenever the timer was started after it, measured on systemd 255). Neither is enabled by the package. The host role installs both on every host whose node is enabled, and enables the timer when the inventory sets `billet_node_backup_timer: true`.

Each run writes a directory under `/var/lib/billet/node-backups`, verifies it, and uploads it to the bucket the node's `billet.yaml` names in `backup.s3`, under `<prefix>/<deployment>/hosts/<node>/<archive>/`, with the manifest last so an interrupted upload is never offered as an archive. The directory keeps the newest seven archives and removes an older one only when the bucket holds it, byte for byte, keeping at most thirty while the bucket is out of reach; with no `backup.s3`, it keeps the newest seven. A run that fails removes what it wrote. `billet check` on the node names the newest archive and warns once it is past a day and the night's window (27 hours). An archive is a few hundred MB on the reference node, whose monitor's store is 87 MB and its kernels 225 MB (2026-12-06); the throwaway host's was 16 MB.

```yaml
backup:
  s3:
    bucket: my-billet-backups
    region: us-west-2
    kms_key_id: arn:aws:kms:us-west-2:111122223333:key/…   # optional; SSE-S3 without it
```

## How it is protected

- **At rest**, the bucket encrypts every object: SSE-KMS under `backup.s3.kms_key_id`, or SSE-S3. billet adds no encryption of its own: a key kept on the host is lost with it, and a key kept elsewhere is one more secret to keep.
- **In transit**, TLS to S3.
- **On the host**, a 0700 directory of 0600 files, root's.
- **Access**: the node's credential may put, get and list only its own archives, and delete nothing. A node never reads a control plane's archives, which hold its App key; retention is the bucket's, through versioning and a lifecycle rule on noncurrent versions. The archive holds the cluster's admin keyring and every key in the monitor's store, so treat the bucket as you treat the cluster.

The node's policy, with your bucket, deployment and node:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "NodeArchivesReadWriteNoDelete",
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:GetObject"],
      "Resource": "arn:aws:s3:::my-billet-backups/billet-backups/<deployment>/hosts/<node>/*"
    },
    {
      "Sid": "ListOnlyThisNodesArchives",
      "Effect": "Allow",
      "Action": "s3:ListBucket",
      "Resource": "arn:aws:s3:::my-billet-backups",
      "Condition": {"StringLike": {"s3:prefix": "billet-backups/<deployment>/hosts/<node>/*"}}
    }
  ]
}
```

With a customer-managed key, add `kms:GenerateDataKey` and `kms:Decrypt` on that key, conditioned on `kms:ViaService` for S3. On an EC2 host the credential is its instance role. On any other host it is an IAM user's access key in `/etc/billet/backup.env` (`AWS_ACCESS_KEY_ID=…` and `AWS_SECRET_ACCESS_KEY=…`), root's and 0600, which the unit reads, `billet node backup` and `billet node restore` read when the environment has no key, and no archive carries; one readable beyond root is refused. The host role installs it from `billet_node_backup_env_src` when that names a file, and leaves the file alone when it does not, so the key can be made on the host and live nowhere else. IAM Roles Anywhere is an alternative to a long-lived key, through the credential helper's environment.

## Restoring a node whose system drive died

Leave the OSD drives untouched, and any root pool drive too. Every step below is timed from the run on a throwaway host recorded in [the restore record](../reference/records/node-host-restore.md).

Measured on a throwaway host on 2026-12-06 (Ubuntu 26.04, Ceph 20.2.3, the archive 16 MB): from the host's loss to its node registered and checked, about six and a half minutes, the reinstall itself an EC2 relaunch of 54 s.

1. **Reinstall the operating system** on a new system drive, with the same hostname and the same address the monitor had (it is in the monitor's map). Do not converge yet: with no `/etc/ceph/ceph.conf` the host role would bootstrap a new cluster, and it refuses to on a host whose drives hold a cluster's OSDs, naming them and the cluster's fsid.
2. **Install billet** (the same release, or `install.sh`) and its archive store credential: on EC2 the instance role, elsewhere `/etc/billet/backup.env`, root's and 0600.
3. **Restore**, as root, with a copy of the node's `billet.yaml` kept anywhere but `/etc/billet` (the restore puts the archived one there, and refuses a different file where it would write):

   ```bash
   sudo billet node restore --config /root/node.yaml --from-backup latest --node <node> --deployment <deployment> --dry-run
   sudo billet node restore --config /root/node.yaml --from-backup latest --node <node> --deployment <deployment>
   ```

   `--deployment` is needed when the node's credential may list only its own archives, as the policy above allows. The archive is fetched to `/var/lib/billet/node-restore-<archive>` and kept, every file it holds is installed where nothing is and kept where it already is, and anything else on the host where it would write refuses the whole restore before it writes anything. It starts nothing. It took 1.7 s, the fetch included. A run cut short is finished by running it again; a fetch cut short is set aside beside it and fetched again.
4. **Converge** the host with the host role, as before the loss. It installs Docker and cephadm, then catches the restored monitor's store up from the OSDs, whose maps are newer than the archive's (`ceph-objectstore-tool --op update-mon-db` from each OSD, with every daemon stopped), starts the cluster's daemons and waits for the monitor's quorum, and only then goes on to everything that asks Ceph, the node's start among it. It took 4 min 21 s.
5. **Read `ceph status`** until every OSD is up and in and every placement group is `active+clean`. It was already, when the converge ended.
6. **The node's root pool, if it had one.** Every guest on the pool died with the host, and the pool's registry is in `<node.state_dir>/restored-<archive>/`, never live: a day-old registry over the surviving drive could hand out a thin id the drive still holds. Wipe the pool's drive (`wipefs --all` on each of its partitions and on the drive), make it a pool again (`billet node thin-pool init`, as when [replacing the drive](root-pool.md#replacing-the-drive)) and start the node; its reclaim releases the old origins, which are under its own prefix in the store and read by no volume it records.
7. **`billet check`** on the node, then `billet resume` on the control plane if a drain is held. See below for what it must say.

The restore also keeps, beside the node's state, what the node held when the archive was taken: its custody records, its endings and its jobs' usage. Every guest they name died with the host; they are there for a person to read, and nothing acts on them.

## What `billet check` must say before the node takes jobs

The node takes jobs again once `billet check` on it passes, which it did on the throwaway host straight after the converge. Read in its output:

- `node     <node> at <site> via firecracker`: the node's own name and deployment, from its restored certificate and state, with no enrolment.
- `ceph     client.billet -> /etc/ceph/ceph.conf` and each pool with its images: the restored keyring reaches the restored cluster.
- `images   <image>: <generation> was published …`: the generations survived in the store, and the restored kernel each names is readable. The kernels travel in the archive; one that does not is refused by name (`the guest kernel … could not be read`), and `billet images pull` fetches it again, with the whole image.
- `drive    …`: every drive, the new system drive among them.
- On a node whose packaged directory holds archives, `node bkp newest archive …`. The first archive of the new host is written by the next run of `billet-node-backup.timer`, or at once by `systemctl start billet-node-backup.service`.

`ceph status` must show `HEALTH_OK`, or warnings you expect (`POOL_NO_REDUNDANCY` for a pool kept as one copy), and no placement group but `active+clean`, before the node starts.

## If there is no archive

Ceph can rebuild a monitor's store from the OSDs themselves ([Recovery using OSDs](https://docs.ceph.com/en/latest/rados/troubleshooting/troubleshooting-mon/#recovery-using-osds)): the OSDs' copies of the cluster's maps are gathered into a new store with `ceph-objectstore-tool --op update-mon-db`, and `ceph-monstore-tool rebuild` makes it a store again, given a keyring holding the monitor's, the admin's and each manager's keys. It loses what only the monitor held: keys added later than the OSDs' own (billet's `client.billet` among them), the cluster's configuration and cephadm's settings. On the throwaway host the gathered store's rebuild was refused at the monitor's start (`malformed secret`) on a keyring assembled by hand, and was not pursued ([the record](../reference/records/node-host-restore.md)): take the archive.
