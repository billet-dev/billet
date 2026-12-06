# Losing a node's system drive

A Firecracker node that bootstraps its own Ceph keeps the cluster's only monitor on its system drive, beside the operating system, `/etc/billet`, `/etc/ceph` and the node's state directory. Its OSD drives hold every image and cache, but without the monitor's store nothing can find them. A node whose system drive is a mirror survives one drive's death; a node on a single system drive (the reference node once its second drive becomes the root pool, [#707](https://github.com/billet-dev/billet/issues/707)) comes back only from a backup. This page is that backup, and the restore you run when the drive has died ([ADR-058](../reference/decisions/adr-058-node-host-archive.md)).

## What is backed up

`billet node backup` archives, as root:

| What | From | Restored |
|---|---|---|
| The Ceph monitor's store | `/var/lib/ceph/<fsid>/mon.<host>/store.db`, copied from the monitor stopped for a moment | live |
| The cephadm daemons' directories (keyrings, configs, `unit.run` files) and their systemd units | `/var/lib/ceph/<fsid>` and `/etc/systemd/system/ceph-<fsid>*`, `ceph.target` | live |
| The cluster's configuration and keyrings | `/etc/ceph` | live |
| billet's configuration and the node's certificate | `/etc/billet`, never `backup.env`, `server.env` or an App key | live |
| The node's identity | from `node.state_dir`: `deployment-id`, its jailer records, the images its control plane accepts, its interception authority, its own addresses | live |
| What the node held | from `node.state_dir`: its custody records, its root pool's registry, its endings, its jobs' usage, and anything newer billet has not classed | beside the state, in `<node.state_dir>/restored-<archive>/`, never live |

Left out, because they refill or are rebuilt: the npm cache, the Git mirrors, the cache volumes' mount points, the jobs' step logs and the guest images' kernels (`billet images pull` brings them back). Each archive's manifest lists what it left out.

**The monitor is stopped for its store to be copied.** Ceph 20.2 cannot back a running monitor up, so the backup proves the monitor is in quorum, stops it, hard-links its store's tables and copies the rest, starts it again and waits for its quorum. MEASURED-OUTAGE-DOC While it is stopped, new RBD maps and clones wait; I/O already in flight continues. A monitor that is not in quorum is never stopped, and one that does not come back fails the backup, which says to start it by hand.

## How often, and where

The packaged `billet-node-backup.timer` runs `billet-node-backup.service` once a day between 02:00 and 05:00 UTC, and never catches up a missed run at boot. Neither is enabled by the package. The host role installs both on every host whose node is enabled, and enables the timer when the inventory sets `billet_node_backup_timer: true`.

Each run writes a directory under `/var/lib/billet/node-backups`, verifies it, and uploads it to the bucket the node's `billet.yaml` names in `backup.s3`, under `<prefix>/<deployment>/hosts/<node>/<archive>/`, with the manifest last so an interrupted upload is never offered as an archive. The directory keeps the newest seven archives and removes an older one only when the bucket holds it, byte for byte. `billet check` on the node names the newest archive and warns once it is two days old. MEASURED-SIZE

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

With a customer-managed key, add `kms:GenerateDataKey` and `kms:Decrypt` on that key, conditioned on `kms:ViaService` for S3. On an EC2 host the credential is its instance role. On any other host it is an IAM user's access key in `/etc/billet/backup.env` (`AWS_ACCESS_KEY_ID=…` and `AWS_SECRET_ACCESS_KEY=…`), root's and 0600, which the unit reads and no archive carries; the host role installs it from `billet_node_backup_env_src`. IAM Roles Anywhere is an alternative to a long-lived key, through the credential helper's environment.

## Restoring a node whose system drive died

Leave the OSD drives untouched, and any root pool drive too. Every step below is timed from the run on a throwaway host recorded in [the restore record](../reference/records/node-host-restore.md).

MEASURED-STEPS

## What `billet check` must say before the node takes jobs

MEASURED-CHECK

## If there is no archive

Ceph can rebuild a monitor's store from the OSDs themselves ([Recovery using OSDs](https://docs.ceph.com/en/latest/rados/troubleshooting/troubleshooting-mon/#recovery-using-osds)): the OSDs' copies of the cluster's maps are gathered into a new store with `ceph-objectstore-tool --op update-mon-db`, and `ceph-monstore-tool rebuild` makes it a store again, given a keyring holding the monitor's, the admin's and each manager's keys. It loses what only the monitor held: keys added later than the OSDs' own (billet's `client.billet` among them), the cluster's configuration and cephadm's settings. MEASURED-OSD-REBUILD
