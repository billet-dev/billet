# When an upgrade fails

This page gets a host working again after a release fails on it: on a control plane, on a node, and on a host that runs both. Most failures need nothing but the first two steps, because billet has already put the old release back. The commands are for Linux with the packaged services, and run as root on the host that failed.

**The first failure to rule out is the one still in progress.** An upgrade waits for the host's running jobs before it stops anything, for as long as they take. If `billet host-upgrade --status` says a transaction is running, let it finish.

## If jobs are running on a node with `node.stop: handoff`

Its jobs run on while billet is stopped, so read this before you touch the host. A node without that setting waits for its jobs before it stops, and none of this applies to it.

**First, on a node whose new release crashes or does not start, put the old release back.** It is the quickest safe way out, and a node has no ledger, so nothing is lost. Do not stop the node first: put the old binary in place, then restart. The old release takes the running jobs over within seconds:

```
R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -1)
grep -E 'from_version|to_version|step' "$R/journal.json"        # from_version is the release you go back to
install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/billet && systemctl restart billet-node
billet version && systemctl is-active billet-node
```

Then abort the rollout on the control plane. If `billet host-upgrade --status --config /etc/billet/billet.yaml` says an upgrade still holds this host, follow [Going back on a node](#going-back-on-a-node) from the start: now that the old release is running, its stop hands the jobs over cleanly. If no upgrade holds it, do only that section's last step, which records the release. If the control plane failed as well, recover it first, because no node can take a job over without it.

**How long you have:**

- **Act at once if `node.monitoring.flows` is on, or a running job's tier has an egress list.** With `flows` on, a node that crashes leaves its jobs unable to look up any name until a node runs again. A tier with an egress list is in that state whenever no node is running, even after a clean stop.
- **Otherwise, aim for 10 minutes.** A `git fetch` from GitHub that starts while the node is down waits that long and then fails, and so does a Bazel fetch. The Actions cache and the Go build cache carry on without the node.
- **The control plane sets no limit.** It holds the job's place until a node answers for it, and the next node process takes the job over.

**What you see when the new node crashes.** systemd starts it again 5 seconds later and does not give up, so `systemctl is-active billet-node` changes between `active` and `activating`, and each new process takes the jobs over again until it crashes. That keeps the gaps short. Stopping the unit makes the gap last until you start a node, which is why the steps above replace the binary first. After a crash, billet's own commands (`billet local up`, `billet host-upgrade --resume`) refuse to start the node until you [acknowledge it](#when-the-node-is-refused-a-start). systemd's restart does not ask.

**What would kill or hold up running jobs:**

- **Rebooting the host kills them.**
- **Putting an old ledger back on the control plane kills the jobs that started after it was copied.** The old ledger does not know them, so their nodes destroy them.
- **Stopping the node while the control plane is down waits for the jobs to finish.** The node hands its jobs over only once the control plane has recorded that it left. If the stop hangs, bring the control plane back or let it wait. Do not kill it.
- **`billet local down` waits for every job**, whatever `node.stop` says.

Stopping `billet-node` and replacing `/usr/bin/billet` do not touch a running VM.

## Which case is it

```
billet version
billet host-upgrade --status --config /etc/billet/billet.yaml
systemctl is-active billet-server billet-node
```

A host that runs only one of the two services says `inactive` for the other.

| `billet version` | `journal` line | Services | Case |
|---|---|---|---|
| the old release | `no upgrade has claimed this machine` | `active` | [**A**: it failed before the commit](#a-it-failed-before-the-commit). billet put the old release back, and nothing is lost. |
| the new release | `... reached committed` | not `active`, or keeps restarting | [**B**: it failed after the commit](#b-and-c-it-failed-after-the-commit), and billet kept its claim on the host. |
| the new release | `no upgrade has claimed this machine` | keeps restarting, or runs and misbehaves | [**C**: the new release started and failed later](#b-and-c-it-failed-after-the-commit). |
| either | `... reached rolled_back`, or any other step | any | billet could not finish putting the old release back. This page does not cover it: read [A host that keeps its claim](upgrades.md#when-a-host-fails) first. |

The commit is the moment billet stops being able to undo the upgrade by itself. Before it, any failure puts the old release back. After it, nothing is put back, whatever happens.

## First, stop the retries

**On a control plane, stop the updater's timer before anything else.** It runs every five minutes. In case A it tries the same release again, and stops the control plane each time. On PostgreSQL it does something worse in cases B and C: it runs the new release's binary, which migrates the database **even if the new server has never started**, and the old release cannot open a migrated database.

```
systemctl stop billet-upgrade.timer
sudo -u billet billet rollout abort --reason "<failed release> does not start" --config /etc/billet/billet.yaml
```

The abort ends the decision, not the machines: a host already on the new release stays there. Nothing automatic starts that release again. The timer comes back when you start it, when the host boots, and when you run `billet local up --config /etc/billet/billet.yaml`, so abort the rollout too and do not rely on the timer alone. On PostgreSQL in case B, read [Going back on PostgreSQL](#going-back-on-postgresql) before you abort, because in that case the abort migrates the database as well.

**A node has no such timer.** The control plane sends it the upgrade, and sends it again only when you run `billet rollout retry <node>`. Run the abort on the control plane.

## A: it failed before the commit

The old release is running, on the ledger as it was. Nothing is lost. Once the rollout is aborted there is nothing more to do on the host, and a newer release installs in the ordinary way when it is out:

```
systemctl start billet-upgrade.timer        # on a control plane
```

## B and C: it failed after the commit

Go forward if a release that fixes the problem is out. It keeps everything the ledger holds. Go back if there is none and you cannot wait.

### Going forward

These steps are the same on a control plane, on a node and on a host with both. `<fixed release>` is the one that has the fix, written as its tag (`vX.Y.Z`). It must be newer than the one that failed.

1. Stop billet:

   ```
   systemctl stop billet-node         # first, on a host with both
   systemctl stop billet-server
   ```

2. On a control plane with a SQLite ledger, copy the ledger, since these steps take no snapshot of their own. On PostgreSQL, back the database up with your own tool instead:

   ```
   df -h /root && du -sh /var/lib/billet/server        # room for one more copy?
   install -d -m 0700 /root/before-recovery && cp -a /var/lib/billet/server /root/before-recovery/ && echo copied
   ```

3. Install the newer release over the one that failed:

   ```
   curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
   BILLET_VERSION=<fixed release> BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
   billet version
   ```

4. In case B, finish the upgrade that billet still holds the host for. This starts the services, checks that they stay up, and lets go of the host. It names the release that failed, because that is the upgrade it finishes. The binary it starts is the one you installed:

   ```
   billet host-upgrade --resume --config /etc/billet/billet.yaml
   ```

   In case C, start them yourself:

   ```
   billet local up --config /etc/billet/billet.yaml
   ```

   If it refuses to start the node because its last process `never wrote its ending`, follow [When the node is refused a start](#when-the-node-is-refused-a-start).

5. Run the installer a second time. `--resume` recorded the release that failed as the one installed here, and the installer records the right one:

   ```
   BILLET_VERSION=<fixed release> BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
   ```

6. [Check the host](#check-the-host).

**Do not remove the claim (`/var/lib/billet/upgrades/active`) to run an ordinary upgrade instead.** On a node, that left the host cordoned with its service stopped, because a release that never started leaves no record of how it ended. `--resume` needs no such step.

### Going back on a node

A node has no ledger, so nothing is lost. Its recovery directory holds the old binary.

1. Stop the node, and find the directory of the upgrade that failed. Its journal must name the release you want back in `from_version`:

   ```
   systemctl stop billet-node
   R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -1)
   grep -E 'from_version|to_version|step' "$R/journal.json"
   ```

2. Put the old binary back:

   ```
   install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/billet
   billet version
   ```

3. In case B, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `billet local up --config /etc/billet/billet.yaml`.

   If it refuses to start the node because its last process `never wrote its ending`, follow [When the node is refused a start](#when-the-node-is-refused-a-start).

4. Record the release, naming the one you went back to, then [check the host](#check-the-host):

   ```
   curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
   BILLET_VERSION=<old release> BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
   ```

### When the node is refused a start

A node that crashed after it started leaves no record of how it ended, and billet does not start another over it until you say you have looked. See what it left running, then acknowledge it with the exact arguments the refusal printed, and run the command that was refused again:

```
billet node ending show --config /etc/billet/billet.yaml --json
pgrep -a firecracker                # or: docker ps
billet node ending acknowledge --config /etc/billet/billet.yaml --invocation <id from the refusal> --json
```

This lets the node start and changes nothing else. The new process takes over whatever is still running.

### Going back on SQLite

billet copied the ledger while the control plane was stopped, just before it installed the new release. Going back puts that copy in place.

**What is lost is everything written to the ledger after the upgrade.** In case B with a server that never started, that is nothing. In case C it is whatever the new release recorded while it ran: jobs, leases, applications, keys, people's sign-ins.

**In case C, make sure nothing that started after the upgrade is still running.** The old ledger has never heard of it, so its node destroys it as an orphan, and GitHub does not run the job again. While the new release still answers, run `billet drain --wait --config /etc/billet/billet.yaml`, and go on when it reports the deployment drained. When it does not answer, look on each node for running jobs, and let them finish first.

1. Stop billet, and find the upgrade's recovery directory. Its journal must name the release you want back in `from_version`, and `ledger.db` must be there:

   ```
   systemctl stop billet-node         # first, on a host with both
   systemctl stop billet-server
   R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -1)
   grep -E 'from_version|to_version|step' "$R/journal.json"
   ls -l "$R/ledger.db" "$R/preserved/billet"
   ```

2. Check that the disk has room. The next step writes two more copies of the ledger, so `Avail` must be well above twice the size of `/var/lib/billet/server`:

   ```
   du -sh /var/lib/billet/server
   df -h /root /var/lib/billet/server
   ```

3. Keep the ledger as it is now, then put the copy and the old binary back. The block stops at the first command that fails, so nothing is removed unless the copy before it is whole. Go on only if it prints `done`:

   ```
   (
     set -eu
     install -d -m 0700 /root/before-recovery
     cp -a /var/lib/billet/server /root/before-recovery/
     cmp /var/lib/billet/server/billet.db /root/before-recovery/server/billet.db
     install -m 0600 -o billet -g billet "$R/ledger.db" /var/lib/billet/server/billet.db.restored
     rm -f /var/lib/billet/server/billet.db-wal /var/lib/billet/server/billet.db-shm
     mv /var/lib/billet/server/billet.db.restored /var/lib/billet/server/billet.db
     install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/billet
     echo done
   )
   billet version
   ```

   The `-wal` and `-shm` files belong to the ledger you are replacing, and must not be left beside the copy.

4. **Abort the rollout again.** The copy was taken while the rollout was open, so the old ledger still asks for the release that failed:

   ```
   sudo -u billet billet rollout abort --reason "<failed release> does not start" --config /etc/billet/billet.yaml
   ```

5. In case B, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `billet local up --config /etc/billet/billet.yaml`.

6. Record the release, naming the one you went back to, then [check the host](#check-the-host):

   ```
   curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
   BILLET_VERSION=<old release> BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
   ```

### Going back on PostgreSQL

**billet takes no copy of a PostgreSQL database when it upgrades.** What going back costs depends on whether the new release has migrated it yet. Stop every control plane of the deployment, then ask the database, with the schema your connection uses in place of `public`:

```
systemctl stop billet-upgrade.timer billet-server
sudo -u postgres psql -d billet -tAc 'select max(version) from public.schema_migrations'
```

Compare the answer with `ledger_schema` in `release-manifest.json` on the old release's GitHub page.

**If the number is still the old release's, nothing is lost.** Put the old binary back **before** you run any other billet command, since the new one migrates the database when it opens it. Then abort the rollout and finish the upgrade:

```
set -a; . /etc/billet/server.env; set +a
R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -1)
grep -E 'from_version|to_version|step' "$R/journal.json"
install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/billet
sudo -u billet --preserve-env=BILLET_STATE_DSN billet rollout abort --reason "<failed release> does not start" --config /etc/billet/billet.yaml
billet host-upgrade --resume --config /etc/billet/billet.yaml
```

`BILLET_STATE_DSN` is the variable your configuration names in `server.state.postgres.dsn_env`, and `/etc/billet/server.env` is where the host role keeps it.

**If the number is higher, going back means restoring a backup, and everything written since that backup is lost.** The packaged timer takes one a day. `billet local recover` does not do this: the old release's refuses the migrated database, and the new release's restores the backup and then migrates it again. Move the migrated tables aside, and let the old release restore into an empty schema:

1. Find the newest backup from before the upgrade, and check that the old release made it: `ls /var/lib/billet/backups`, then `grep -i version` in its manifest. If the bucket holds a newer one, use that ([Backup, restore and recover](backup-restore-recover.md)).

2. As in case C on SQLite, make sure no job that started after that backup is still running, because its node will destroy it.

3. Put the old binary back, and move the migrated schema aside. This deletes nothing:

   ```
   set -a; . /etc/billet/server.env; set +a
   R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -1)
   install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/billet
   sudo -u postgres psql -d billet -v ON_ERROR_STOP=1 -1 \
     -c 'ALTER SCHEMA public RENAME TO public_after_upgrade' \
     -c 'CREATE SCHEMA public AUTHORIZATION billet'
   ```

4. Restore. `--old-controller-fenced` is you saying that no other control plane of this deployment can start:

   ```
   billet local restore --from /var/lib/billet/backups/<archive> --old-controller-fenced --config /etc/billet/billet.yaml
   ```

5. In case B, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `billet local up --config /etc/billet/billet.yaml`.

6. Record the release with the installer, as in the SQLite steps, then [check the host](#check-the-host).

Keep `public_after_upgrade` until you are sure you need nothing from it.

## Check the host

```
billet version
billet host-upgrade --status --config /etc/billet/billet.yaml        # no upgrade has claimed this machine, and the release you installed
systemctl is-active billet-server billet-node
billet status --config /etc/billet/billet.yaml                       # on the control plane: the nodes are back
systemctl start billet-upgrade.timer        # on a control plane, last
```

Once the timer runs again, the host follows the `stable` channel. billet never starts a release again after you aborted its rollout, so going back to the old release holds until a newer one is out.

## What was rehearsed

On 2026-12-27, on throwaway hosts running Ubuntu 24.04 under systemd, from the published v0.91.0 package to a build of `main` made to fail at the point named. The commands were the ones on this page.

| Host | Failure | Way out | Result |
|---|---|---|---|
| Control plane, SQLite | A: the candidate's migration | the old release came back, the abort stopped the retries | worked |
| Control plane, SQLite | B: the server does not start | forward; back | both worked |
| Control plane, SQLite | C: the server dies after it has served | forward; back | both worked: forward kept what was written after the upgrade, back lost it |
| Control plane, PostgreSQL | A: the candidate's probe | the old release came back, the abort stopped the retries | worked |
| Control plane, PostgreSQL | B: the server does not start | forward; back with the schema not yet migrated; back from a backup | all three worked |
| Control plane, PostgreSQL | C: the server dies after it has served | forward; back from a backup | both worked: forward kept what was written after the upgrade, back lost what was written after the backup |
| Node, Docker | A: the candidate's probe | the old release came back, and a newer one installed over it | worked |
| Node, Docker | B: the node does not start | forward; back | both worked |
| Control plane and node on one host, SQLite | B: the server does not start | forward; back | both worked |

**Not rehearsed:**

- A node with a job running. By default an upgrade waits until its jobs have finished, so a failure after the commit finds none. A node with `node.stop: handoff` leaves its jobs running across the upgrade, and these steps have not been tried on one.
- A Firecracker, Tart, EC2 or CodeBuild node. A Mac's services are launch agents, so these commands do not apply to it.
- Going back on a node with a job that the new release itself started. The old release has only been seen taking over jobs it started.
- A PostgreSQL deployment with a standby.
- An upgrade the control plane sent to its node. The node's upgrades above were run on the node with `billet host-upgrade`, which is the program the control plane starts there.
- Release signatures. The test builds are not signed, so the upgrades ran with `--skip-signature-verification`.
