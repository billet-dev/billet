# A pool host's boot prelude

`prelude.sh` is a `server.pool.boot_prelude` for a pool of Firecracker hosts on AWS, metal or a nested-virtualisation type a dated probe proved ([ADR-030](../../../../../docs/reference/decisions/adr-030-rented-bare-metal-pool.md), [the operating page](../../../../../docs/operating/bare-metal-pool.md)). A pool host runs it on its first boot, before the `billet join` the pool appends. It prepares the host with this collection's `host` role in `billet_node_prepare_only` mode and leaves the node's config and its start to the join.

It is an example to copy and render, not a script the collection installs. Where billet and the collection come from, the bucket, the image source and the disks are yours.

## What it does

1. **Installs its control plane's own billet** at `/usr/bin/billet` (#1558). A plane running a release exports `BILLET_POOL_URL` and `BILLET_POOL_SHA256`, the archive of the host's architecture that the release's verified manifest names, and the prelude fetches that over plain https and checks it against that sha256, in place of the binary you render in. A plane built from one commit exports neither, and the prelude installs the binary you render in, checked against the sha256 you render with it. Either way the plane exports `BILLET_POOL_RELEASE`, and the prelude stops at once, naming both, unless `/usr/bin/billet version --release` prints it (a billet too old to have `--release` stops it too), so a host is never prepared for a join that would refuse it. A plane from before #1558 exports none: the prelude then stops if the billet it installed can say its release, since that billet's join would refuse, and otherwise leaves the verdict to the join. It never installs the package: the package's postinstall seeds `/etc/billet/billet.yaml` from its template, and the join leaves a config it did not write alone, so the host could not be joined. The role refuses that seed in this mode.
2. **Fetches the collection** at the commit you pin, and installs the pinned `ansible-core` in a venv and `ansible.posix` beside it, built from the commit the collection pins in its own repository, so nothing here asks Ansible Galaxy (#2646). The collection carries that installer, so a copy of this script goes with a collection of the same billet or a later one; an earlier collection has no installer and stops the boot here. Copy the script again when you raise the collection: a copy from before v0.93 goes on working with v0.93's collection, through Galaxy. A later collection no longer has the file such a copy reads, and the copy would then ask Galaxy for whatever `ansible.posix` is newest, so replace it before you go past v0.93.
3. **Chooses its disks once and records them** in `/var/lib/billet-pool-prelude/disks.env`:
   - the record names each disk by a `/dev/disk/by-id` name, resolved again on every run, since a kernel name like `/dev/nvme1n1` is only the order the disks were found in at that boot. A disk with no such name is refused rather than recorded by its kernel name, and the record is written only after the whole scan and every name succeeded. It is synced to disk and renamed into place before either disk is changed;
   - the OSD takes `PRELUDE_OSD_DEVICE` (an alias is compared by the disk it names, and it must pass the same tests as a disk the scan chose, or the run stops), else the first whole disk with no partitions, nothing mounted, no signature, and not the root's (an instance store's NVMe on metal). Blank means `wipefs --no-act` read the disk and listed nothing, the role's own test for a ledger volume. `blkid`'s "nothing found" is also its answer when it could not read the disk. Any probe that fails, a `wipefs` read included, fails the whole scan, which is tried again (five times), so a disk that could not be read just then is never left out of the record for good;
   - a second such disk, when there is one, is formatted only when it is blank by that test. It is used as it is when it holds exactly one ext4 filesystem (this prelude's, from a run cut short before the mount), and refused otherwise. It is mounted by its filesystem's UUID from `/etc/fstab`, with Docker's and Ceph's directories bound onto it there. The entries are `nofail`, so a disk gone after a reboot does not stop the boot. A drop-in makes Docker require both mounts, so neither Docker nor Ceph's daemons, which are its containers, starts on the root's empty directories. Another drop-in binds the scheduled image refresh's staging (`/var/tmp/billet-images` in its private `/var/tmp`, on the root) onto the disk. That was measured under systemd 255.4: with the refresh unit's own sandbox, what it writes there lands on the disk. The disk holds Docker's data (cephadm's containers), Ceph's (the monitor warns below 30% free, which an 8 GB root reaches) and the guest image's staging. The staging holds the image's parts, its assembled archive and the decompressed image at once: 97 GB at its peak for the x86_64 image of 2026-11-08. A 40 GB disk filled, and the pull failed. Once the host role has converged, the node's git mirrors and npm registry are bound onto the disk the same way, each under the node's `state_dir`. A later boot mounts them before the node's unit by the mounts' own ordering (`x-systemd.before=billet-node.service`, which systemd 255's fstab generator writes onto the mount unit alone), never by a drop-in on the node's unit, which `billet local up`, and so the join, refuses to start. Its content-addressed cache stays beside its `cas-volumes` on the root, because it hard-links what jobs wrote there, and a link across two mounts fails even on one filesystem. A git mirror is refreshed only while its filesystem is under 80% full, and the image's 6.8 GB root sat at 78% with the host's own software on it; on the root, every git job of acceptance run `42888123208` read the cache unavailable (2026-11-10). A bind under the unit's `ReadWritePaths` stays writable inside its `ProtectSystem=strict` sandbox (measured under systemd 255, 2026-11-10).
   - "First" is the kernel's listing order, not the order the disks were attached or their size. When the host's disks differ, set `PRELUDE_OSD_DEVICE`, so the staging lands on a disk large enough for it. On a nested-virtualisation `m8id.xlarge` given a 150 GB EBS volume beside its 237 GB instance store, the kernel listed the EBS volume first, so the OSD took it and the image's import into Ceph wrote at about 50 MB/s, gp3's pace (2026-12-05): name the instance store there, or give the host no second disk and room for the staging on its root. A pool's launch boots the image at the image's own root size (8 GB on Ubuntu's), so a pool of `m8id` hosts, whose one instance-store disk the OSD takes, boots an image registered with a root of at least 120 GB, which then holds the staging.
4. **Renders the role's inputs from the join's own config.** `billet init --join` is given the flags `server.pool.init_args` hands the join, and writes to a scratch path, never `/etc/billet/billet.yaml`. So the bridges, the pools and the kernel path the role prepares are the ones the join's config will name. (`--join` cannot be combined with `--emit ansible`.)
5. **Converges the role on localhost.** The settings:
   - `billet_node_prepare_only`, and the converge guard holder `pool-prelude`. The role takes the guard and never releases it, and a guard never expires, so the prelude releases it after the converge, however the converge ended. A host left holding it would refuse every upgrade for its life. After a converge that succeeded, a release that fails stops the boot;
   - a single-OSD Ceph bootstrap on the recorded disk, pool size 1;
   - the guests' egress limits the operating page recommends;
   - more retries for the role's downloads;
   - uplink shaping off;
   - the guests' bridges on 10.240.0.0/23. The role's default 172.31.0.0/24 would put an AWS default VPC's resolver, 172.31.0.2, behind the first guest bridge.
6. **Acknowledges the single OSD** (`mon_warn_on_pool_no_redundancy false`, `osd_pool_default_size 1`), and restarts Ceph's managers. One of the two that cephadm starts kept the default size it started with and reported `TOO_FEW_OSDS` until it was restarted. Until a pool site has a store, a pool host keeps only golden images, which are pulled again from the signed source, and per-job clones.
7. **Installs the guest kernel** the node's config names, from a pull that is retried. A pull installs an image's paired kernel and then refuses to import until the node has registered and recorded what its control plane accepts (#584). This pull fetches and decompresses the whole image first, so it takes as long, and as much staging, as the import itself. The kernel is renamed into place, and a run again that finds it pulls nothing, so the image unit is the one pull on the host after the first run.
8. **Leaves a transient unit,** `billet-pool-image-pull`, that waits for that record and then pulls and verifies the image. Each attempt bounds itself by the size of the image it pulls (`billet images pull --budget`: thirty minutes and ten a published gibibyte, and the completion's own bound for an image that leaves components out), a download whose transfer failed is tried up to three times in all, and a pull starting removes what a killed one left in staging; a pull that reads no manifest within fifteen minutes ends, and the unit's own six-hour cut is only a backstop (#1577).

Its output reaches the console the host source reads for the join's line, so no command that talks to a network writes there. What curl, apt, pip, git, the role, Ceph and the pulls say goes to logs in `/var/lib/billet-pool-prelude`. The script's own lines start `prelude:`, and a failure is reported by the line it stopped on; a local command that fails (a mount, say) may add its own error first.

Retries:
- each of these is retried, so one refused answer does not skip the join: the instance metadata requests, apt (update and install, whole, since its lock timeout does not cover the package lists' lock), pip (whole), the fetch of `ansible.posix`, the downloads, the disk scan, the role's converge (three times, whole), Ceph's settings and the kernel pull;
- a download attempt that falls under 1 KB/s for a minute, or runs fifteen minutes, is abandoned and asked again, and none begins after twenty;
- the kernel pull's attempts share one budget: `PRELUDE_BUDGET_SECONDS` from the prelude's start (default 5400, ninety minutes). Each attempt is cut off at twenty minutes or what is left, whichever is sooner, so a stalled one leaves time for another, and none begins with under a minute left. A pull on a host that has not registered fetches the kernel alone; an older billet fetches and unpacks the whole image first, which took seventeen minutes, so twenty may cut one off on a slower link: use the prelude of the release its billet is. The join's token lives two hours from the order, and the host still has to enroll. Each attempt that failed is said on the console with its status, how long it ran and a reason in words from a closed list (those of the error the pull ended on, or the last trouble of one cut off), and `kernel-pull.log` keeps every attempt's output. The acceptance lane sets the budget to 35 minutes, inside the 55 its first jobs wait;
- the node's own warnings and errors are copied to the serial console by a transient unit (`billet-pool-console`) that follows its unit's journal, since EC2 keeps a console for a while after the host is terminated, so why the node found a cache unavailable outlives the host; the acceptance lane keeps every ordered host's console with the run's logs (`billet acceptance matrix pool-consoles`, #861). Lines are chosen by the level word the node writes, because it logs text on stderr, which the journal files as info rather than at its level (so journald's own `ForwardToConsole` by priority would carry none of them), and a line holding the join's marker is never copied, because the source reads the host's key from the same console. The unit is a diagnostic: one that does not start costs the boot nothing;
- with `PRELUDE_MAX_LIFETIME_MINUTES` set, the first thing the script does is schedule the host's halt that many minutes on, as a forced poweroff (`systemctl poweroff --force`), which waits on no unit's stop, because the node's own stop may wait a day for a drain. The deadline is absolute, recorded once in `/etc/billet-pool-lifetime` by the first run, and checked by `billet-pool-lifetime.timer`, installed on disk, a minute after every boot as well as at the deadline itself, so neither a reboot nor a run again moves it (`systemd-analyze verify` accepted both units, and the check powered off only past the deadline, on systemd 255, 2026-11-10). An instance that halts itself is stopped, and a stopped instance bills no compute, so a host nothing watches stops costing anything even if every other step fails. The acceptance lane sets it for every pool host it rents (#829); a pool's own release still takes the host back first.
- before either pull starts (the kernel's, or a new image unit), the staging directory's free room is checked against `PRELUDE_STAGING_GB` (default 100, in units of 10⁹ bytes, for the 97 GB the x86_64 image of 2026-11-08 needed). Too little is refused at once rather than retried until the budget is spent. Set it for another image or architecture. A pull keeps its `pull-*` directory while a guest it booted is not proved gone, and no guest outlives a reboot. So on every run, a directory last changed before this boot is reclaimed, and anything newer is left alone.

The S3 credentials reach curl on its standard input, never its arguments. They are written into its configuration only when every character is one a credential is made of, so no answer can add a configuration line of its own.

An image name with `@` (a tier's `ubuntu-2404-x64@verified`) is refused at the start. A pull assigns the generation itself and refuses a name that names one. With `PRELUDE_IMAGE` unset, the image is the host's own architecture's, `ubuntu-2404-x64` or, on an aarch64 host, `ubuntu-2404-arm64`, because a pool orders every architecture's hosts with the one prelude.

It may be run again on the same host:
- the disks come from the record, and a mounted scratch disk is reused;
- the preview config is rendered afresh;
- the role's converge is its own;
- a kernel an earlier run installed is kept, and no pull is started;
- an image unit that is running is left alone, and one that failed or finished is started again. The unit is transient, so a reboot before the node registers ends it, and running the prelude again starts it;
- run by hand, it has only the environment it is given: export `BILLET_POOL_RELEASE`, and from a plane running a release `BILLET_POOL_URL` and `BILLET_POOL_SHA256`, as the host's boot exports them (its user data says what they were); without them it stops once the billet it installs can say its release.

## Rendering it

Write the exports below to a file, append the script's body without its comment lines or leading tabs, and point `server.pool.boot_prelude` at the result:

```bash
{ cat exports.sh; tail -n +2 prelude.sh | sed -e '/^[[:space:]]*#/d' -e $'s/^\t*//'; } >/etc/billet/pool-prelude.sh
bash -n /etc/billet/pool-prelude.sh
```

The comments are why each step is there, and they cost room the payload does not have. The control plane carries the prelude gzip'd and in base64 (#1558), and the bound of 16384 bytes is on the boot as sent. The script with its comments is about 29.1 KB, 15.2 KB packed, past what fits beside the control plane's lines (it refuses a longer boot, naming `boot_prelude`). Without them and its indentation it is about 14.6 KB, 7.2 KB packed (2026-12-05). No line the script needs starts with `#`: the full-line comments inside its two YAML heredocs are YAML's own. No line inside a here-document or a quoted string starts with a tab that means anything, which is what lets the indentation go.

The exports:

```bash
# A release's archive (or a bare binary); its sha256 is the archive's line in the
# release's checksums.txt. A control plane running a release exports its own archive,
# which replaces this; a plane built from a commit installs this, held to its version, so
# name that build. X.Y.Z is the release this copy of the prelude is from, 0.93.0 or later.
export BILLET_URL='https://github.com/billet-dev/billet/releases/download/vX.Y.Z/billet_X.Y.Z_linux_amd64.tar.gz'
export BILLET_SHA256='…'
export COLLECTION_URL='https://github.com/billet-dev/billet/archive/refs/tags/vX.Y.Z.tar.gz'
export COLLECTION_SHA256='…'
export PRELUDE_JOIN_SERVER='10.0.0.5:7717'   # server.pool.join_server
```

`PRELUDE_IMAGE` names the tier's image by its name alone (no `@verified`) when it is not the host's own architecture's `ubuntu-2404-x64` or `ubuntu-2404-arm64`. Leave it unset for a pool of both architectures, since one name would be every host's.

A pool of both architectures also names arm64's binary, which an aarch64 host fetches in place of the one above. Without them an aarch64 host fetches `BILLET_URL`'s, and an amd64 binary stops its boot at the first run:

```bash
export BILLET_URL_ARM64='https://github.com/billet-dev/billet/releases/download/vX.Y.Z/billet_X.Y.Z_linux_arm64.tar.gz'
export BILLET_SHA256_ARM64='…'
```

The collection tarball may hold `ansible_collections/` at its top (a tarball of that directory alone, as the run used) or one directory down (GitHub's source archive of a tag or commit).

Or, for artifacts in a private bucket, set `ARTIFACT_BUCKET`, `ARTIFACT_REGION`, `BILLET_KEY` (and `BILLET_KEY_ARM64`) and `COLLECTION_KEY` instead of the URLs. The script then reads them with the instance profile's own credentials, signed by curl, and the pool's instance profile needs `s3:GetObject` on those keys. The host still needs HTTPS to github.com, for `ansible.posix`.

**Do not render presigned links signed by a person's session.** The control plane reads `boot_prelude` once, when it starts. Every order after the session expires fails with 400.

Also set `server.pool.init_args` to the same three flags the script gives `billet init --join`:
- `--kernel-image=/var/lib/billet/kernels/vmlinux`
- `--ceph-user=billet`
- `--ceph-keyring=/etc/ceph/ceph.client.billet.keyring`

For the guests' caches on AWS ([ADR-030](../../../../../docs/reference/decisions/adr-030-rented-bare-metal-pool.md)), `server.pool.init_args` also names the site, its ebs-s3 store and the cache listener, and `PRELUDE_INIT_ARGS` carries the same words, so the config the role is converged from is the one the join writes:

```bash
export PRELUDE_INIT_ARGS='--site=aws-us-west-2a --ebs-s3-region=us-west-2 --ebs-s3-availability-zone=us-west-2a --ebs-s3-bucket=my-cache-bucket --cache-listen=10.240.0.1:7718 --cache-guest-endpoint=http://10.240.0.1:7718'
```

The listener is on the guests' first bridge, the address the role gives the host there (the script moves them to 10.240.0.0/23, above), so only the guests reach it. The words are split on whitespace, so none may contain a space. The control plane checks them against its own `sites` and the pool's zone before it orders anything. The instance profile needs the node's cache policy, which `billet init iam --config <a node config with these flags> --deployment <id>` prints for a Firecracker node with `node.ebs_s3`: the bucket, the key, and attaching and detaching the store's volumes to and from an instance carrying this deployment's pool owner tag.

The whole payload carries a join token, so keep it to the source's API, and within EC2's 16384 bytes of user data. The control plane adds a few lines around the packed prelude: its release and, on a release, the archive it verified, the decoding of the prelude, and the join's line, which quotes the join token and every `init_args` word again: about 1.4 KB with the acceptance lane's `init_args`, and it refuses an order whose boot is past 16384 bytes. The sizes:
- **The body without comments or indentation** is about 14.6 KB, 7.2 KB packed (2026-12-05).
- **Exports naming release URLs or S3 keys** add about 950 bytes with `PRELUDE_INIT_ARGS` and both architectures' binaries, about 350 packed. The acceptance lane measures the rendered file packed and refuses past 14,700 bytes (`scripts/acceptance/matrix-host.sh`), and a test renders this file the same way.
- **A presigned link** adds about 1.9 KB.

Check the rendered file's packed size (`gzip -9n <file | base64 | wc -c`) before pointing the pool at it; the control plane refuses one that does not fit at its start. How to read what a host ran from its user data is on [the operating page](../../../../../docs/operating/bare-metal-pool.md#reading-what-a-host-ran).

## What has been proven, and what has not

- **On AWS metal, 2026-11-09** ([the bare-metal hosts record](../../../../../docs/reference/records/bare-metal-hosts.md), "The pool on AWS metal, end to end"), a version of this script prepared a `z1d.metal` that was admitted with no person, registered, imported the guest image and ran jobs. **Not unchanged:** on that host, the OSD was added by hand, the payload was re-run after GitHub refused downloads, the image's assets were fetched with curl's retries and imported with `--from`, and the packaged node unit was installed before `local up`. The role (#816, #810) and this script now carry the fixes for each.
- **On nested-virtualisation `m8i.2xlarge` hosts, 2026-11-09** (Ubuntu 24.04, two spare EBS volumes, no control plane to join).

  Earlier versions, run five times on one host, found what the script now handles:
  - a `head` that ended a pipeline under `pipefail` (141);
  - a kernel lookup that stopped the boot on the first failed pull;
  - a 40 GB scratch disk the image's staging filled;
  - a Ceph manager that kept the old pool size;
  - the converge guard left held.

  The last two runs there fetched from S3 with the instance's own credentials, and after a reboot the mounts and Ceph came back.

  **Three later versions,** each on a fresh host with the comment-stripped rendering as its user data and `PRELUDE_OSD_DEVICE` naming the smaller volume by its `/dev/disk/by-id` alias. Across them:
  - **The console.** Every run exited 0, with `prelude: host prepared` the only line on the console. One run found systemd-run's "Running as unit" there, which now goes to a log.
  - **The disks.** The scan excluded the root disk, which booted as `nvme1n1` with the volumes on either side of it. The alias's disk took the OSD and the larger disk the staging, and the record kept both by their `by-id` names.
  - **The renumbering.** After a reboot the kernel had renumbered them: root `nvme0n1`, the OSD `nvme1n1`. The next run resolved the record to the OSD's new name and handed the role that.
  - **After every reboot,** the scratch disk and both bind mounts came back from `/etc/fstab`, Docker started after both, and Ceph was `HEALTH_OK` with its OSD up.
  - **The kernel.** GitHub once reset a kernel pull's connection, and that run took the kernel an earlier one had installed.
  - **The guard** was released.
  - **The image unit** was left waiting for the node's acceptance record.

  **This version,** rendered with S3 keys (12.8 KB) and fetching with the instance role's checked credentials, on the last of those hosts:
  - **A run again** on the prepared host pulled nothing.
  - **A missing kernel.** With the kernel removed and two `pull-*` directories planted, one dated before the boot and one after, a run reclaimed the first, kept the second, pulled and installed the kernel by rename, and left the staging empty.
  - **A stopped image unit.** With the unit stopped, a run checked the room and started a new one whose attempts are bounded by `timeout`.
  - **The refresh unit** showed the drop-in's bind of its staging onto the scratch disk.

  **Not part of these runs:** a join, the node's registration, and the image's import.
- **Not proven:** a phoenixNAP host. It has no instance metadata service, so the address and the credential fetch here are AWS's.

