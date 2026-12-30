# When an upgrade fails

This page gets a host working again after a release fails on it: on a control plane, on a node, and on a host that runs both. Most failures need nothing but the first two steps, because billet has already put the old release back. The commands are for Linux with the packaged services, and run as root on the host that failed.

**The first failure to rule out is the one still in progress.** An upgrade waits for the host's running jobs before it stops anything, for as long as they take. Run `billet host-upgrade --status --config /etc/billet/billet.yaml`. If it says `ONE IS RUNNING NOW`, let it finish and touch nothing.

## Name the upgrade that failed

Skip this if `billet version` shows the old release and its services run: that is [case A](#a-it-failed-before-the-commit), and only the retries need stopping.

Skip it too on one of two PostgreSQL control planes if `--status` says `reached rolled_back`, and go to [A standby that cannot finish going back](#a-standby-that-cannot-finish-going-back).

Otherwise, fill in the two releases, written as their tags (`vX.Y.Z`), and paste this into the root shell you will work in. Paste it again into every new shell. The steps below use what it sets, and stop if it is missing:

```
FAILED='<failed release>'
OLD='<old release>'            # the one this host ran before
R=$(ls -dt /var/lib/billet/upgrades/upgrade-* | head -n 1)
right() {
  grep -q "\"to_version\": *\"$FAILED\"" "$R/journal.json" &&
  grep -q '"step": *"committed"' "$R/journal.json" &&
  "$R/preserved/billet" version | grep -q "^billet $OLD " &&
  echo "right: $R goes back from $FAILED to $OLD" &&
  grep '"started_at"' "$R/journal.json"
}
right
```

It must print `right:` and the time the failed upgrade began. `R` is the newest upgrade's recovery directory, which holds the old binary and, on a SQLite control plane, the ledger as it was. If it prints nothing, that directory is not the failed upgrade's, or the upgrade never committed. Look at `$R/journal.json` and at [which case it is](#which-case-is-it), and do not go on until you know why.

## If jobs are running on a node with `node.stop: handoff`

Its jobs run on while billet is stopped, so read this before you touch the host. A node without that setting waits for its jobs before it stops, and none of this applies to it.

**First, if the host runs only a node and its new release crashes or does not start, put the old release back.** It is the quickest safe way out, and a node has no ledger, so nothing is lost. **Do not do this on a host that also runs the control plane**: both use the same binary, and the old one cannot open the ledger the new one migrated. Recover that host's control plane instead, starting at [Which case is it](#which-case-is-it).

Do not stop the node first. Put the old binary in place, then restart. `right` comes from [the block above](#name-the-upgrade-that-failed), and nothing is touched if it fails or if the host also runs a control plane:

```
(
  set -eu
  right
  if systemctl is-enabled --quiet billet-server; then echo "this host runs a control plane"; exit 1; fi
  if billet version | grep "^billet $FAILED "; then
    install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/.billet.back
    mv /usr/bin/.billet.back /usr/bin/billet
  fi
  billet version | grep "^billet $OLD "
  PID=$(systemctl show -p MainPID --value billet-node)
  cmp -s "/proc/$PID/exe" /usr/bin/billet || systemctl restart billet-node
  echo "done"
)
```

If it does not end with `done`, or your connection drops, paste both blocks again. It carries on from where it stopped, and does not restart a node that already runs the old release.

Then check that the process running now took the jobs over, since a running service does not prove it:

```
journalctl --no-pager -o cat _SYSTEMD_INVOCATION_ID="$(systemctl show -p InvocationID --value billet-node)" |
  grep -E 'registered with the control plane|adopted a running job|destroying an instance'
```

There must be one `adopted a running job` line for each job still running on the host. A job that finished while no node was running has a `destroying an instance` line with `running=false` instead, which removes its stopped machine. `running=true` there means a running job was ended: find out why before you go on. If the node cannot register, recover the control plane first, because no node can take a job over without it.

Leave the node running, and straight away [stop the retries](#first-stop-the-retries) on the control plane. If `billet host-upgrade --status --config /etc/billet/billet.yaml` says `reached committed`, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`, which finds the node running and lets go of the host. Then record the release, as in the last step of [Going back on a node](#going-back-on-a-node).

**How long you have:**

- **Act at once if `node.monitoring.flows` is on, or a running job's tier has an egress list.** With `flows` on, a node that crashes leaves its jobs unable to look up any name until a node runs again. A tier with an egress list is in that state whenever no node is running, even after a clean stop.
- **Otherwise, aim for 10 minutes.** A `git fetch` from GitHub or a Bazel fetch that starts while the node is down waits up to that long and then fails. One that was already under way when the node stopped can fail at once. The Actions cache and the Go build cache carry on without the node, though a transfer under way can fail.
- **The control plane sets no limit.** It holds the job's place until a node answers for it, and the next node process takes the job over.

**What you see when the new node crashes.** systemd starts it again 5 seconds later and does not give up, so `systemctl is-active billet-node` changes between `active` and `activating`, and each new process that gets as far as registering takes the jobs over again until it crashes. That keeps the gaps short. Stopping the unit makes the gap last until you start a node, which is why the steps above replace the binary first. After a crash, billet's own commands (`billet local up`, `billet host-upgrade --resume`) refuse to start the node until you [acknowledge it](#when-the-node-is-refused-a-start). systemd's restart does not ask.

**A job that finishes while the node is down is not lost.** GitHub has its result, and billet records it. When a node runs again it removes the stopped machine and closes the lease, which may then read `failed` although the job reads `succeeded`. The job's result is the one that counts.

**What would kill or hold up running jobs:**

- **Rebooting the host kills them**, unless they run on EC2 or CodeBuild.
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

A host that runs only one of the two services says `inactive` for the other. The `transaction` line must say `none is running`. If it says it could not be determined, find out why before you change anything.

| `billet version` | `journal` line | Case |
|---|---|---|
| the old release | `no upgrade has claimed this machine` | [**A**: it failed before the commit](#a-it-failed-before-the-commit). billet put the old release back, and nothing is lost. |
| the new release | `... reached committed` | [**B**: it failed after the commit](#b-and-c-it-failed-after-the-commit), and billet kept its claim on the host. Its services may be stopped, restarting or running. |
| the new release | `no upgrade has claimed this machine` | [**C**: the upgrade finished, and the new release failed later](#b-and-c-it-failed-after-the-commit). |
| the old release, on one of two PostgreSQL control planes | `... reached rolled_back` | Perhaps [a standby its ledger refuses](#a-standby-that-cannot-finish-going-back). That section says how to tell. |
| either, or no `billet` at all | `... reached rolled_back`, or any other step | billet was interrupted, or could not finish putting the old release back. This page does not cover it: read [A host that keeps its claim](upgrades.md#when-a-host-fails) first. |

A `claim` line instead of a `journal` line means something else holds the host, such as a converge. Let its owner finish.

The commit is the moment billet stops being able to undo the upgrade by itself. Before it, any failure puts the old release back. After it, nothing is put back, whatever happens.

In B, the `journal` line is followed by `started ... in <directory>`. That directory must be the one `right` printed.

## First, stop the retries

**On a control plane, stop its two timers before anything else.** The updater runs about every five minutes. In case A it tries the same release again, and stops the control plane each time. The other timer takes the daily backup, which must not run while you replace a ledger. If either service is running, wait for it:

```
systemctl stop billet-upgrade.timer billet-backup.timer
systemctl is-active billet-upgrade.service billet-backup.service        # go on when both say inactive or failed
```

**On PostgreSQL in case B or C, stop here if you mean to go back**, and go to [Going back on PostgreSQL](#going-back-on-postgresql). There, a command of the new binary that opens the ledger can migrate the database, **even if the new server has never started**, and the old release cannot open a migrated database. That includes the abort below, the updater and the backup.

Otherwise, check which rollout is open, and abort it if it is to the release that failed:

```
sudo -u billet billet rollout status --config /etc/billet/billet.yaml
sudo -u billet billet rollout abort --reason "<failed release> does not start" --config /etc/billet/billet.yaml
```

The abort ends the decision, not the machines: a host already on the new release stays there, and one that has already begun its upgrade finishes it. Nothing automatic starts that release again while this ledger holds the abort. If the abort is refused because an upgrade still holds the ledger, run it after `--resume` instead.

**If no rollout is open, nothing records that you gave the release up, and the control plane can start it again by itself.** That is so when its rollout had completed, and when you started the upgrade by hand. A rollout completes as soon as its last node has registered on the new release, even if that node crashes a moment later. The control plane looks for a release to start once an hour, so do not leave this for later. Turn automatic updates off in the control plane's `/etc/billet/billet.yaml` until a release with the fix is out:

```
release:
  automatic: false
```

If the file already has a `release:` block, add the line to it. The control plane reads the file when it starts, so if it is running, restart it with one `systemctl restart billet-server`, not a stop and a later start.

The timers come back when you start them, when the host boots, and when you run `billet local up`, so do not rely on them staying stopped.

If your ledger is on PostgreSQL, run these commands as [the PostgreSQL steps](#going-back-on-postgresql) show, so that they get the database's address.

**On a host that runs only a node**, the updater's timer does nothing. The control plane sends it the upgrade, so run the abort there.

## A: it failed before the commit

The old release is running, on the ledger as it was. Nothing is lost. Once the rollout is aborted there is nothing more to do on the host, and a newer release installs in the ordinary way when it is out:

```
systemctl start billet-upgrade.timer billet-backup.timer        # on a control plane
```

**If a converge made the upgrade and changed guest networking too, the node may still be stopped.** The rollback does not put guest networking back, so the converge leaves the node stopped, and its failure says so. Fix what failed and converge again, which starts the node.

## A standby that cannot finish going back

This is for a deployment with two control planes on one PostgreSQL ledger, where the other one already runs the newer release. When this one's upgrade fails, billet puts its old release back, but the ledger now refuses that release. Its server can't start, so billet never finishes and keeps its claim on the host ([#2621](https://github.com/billet-dev/billet/issues/2621)).

**If the old release is v0.94.0 or newer, don't use these steps.** From that release on, billet lets go by itself when the ledger's refusal is all that is left. A claim it still keeps has another reason, for example a node that did not come back, and removing it would hide that. Fix what `billet host-upgrade --resume --config /etc/billet/billet.yaml` reports and run it again.

The way out is to remove the claim by hand. **In any other case that is dangerous: it lets a new upgrade start over one that was never finished.** The steps below check each thing that has to be true, and the last one removes nothing unless all of it still is. Do only these steps here, not the ones for the other cases, and don't abort the rollout. Use one root shell for all of them.

1. **On the other control plane's host,** ask what its server is doing and which release it runs:

   ```
   systemctl show -p StatusText --value billet-server
   /proc/$(systemctl show -p MainPID --value billet-server)/exe version
   ```

   The first must say `controller`, and the second must name the newer release. **If either says anything else, stop here:** the failed host may be the one that serves, and these steps would stop it.

2. **On the failed host,** fix what made the upgrade fail.

3. Stop the updater, and fill in the two releases as their tags (`vX.Y.Z`). The new one is the release this upgrade was to, and the other control plane must run it. If your config names the database with `dsn_ssm_parameter`, leave out the `-p EnvironmentFile=...` part:

   ```
   systemctl stop billet-upgrade.timer
   systemctl is-active billet-upgrade.service        # go on when it says inactive or failed

   NEW='<new release>'
   OLD='<old release>'            # the one this host ran before
   A=/var/lib/billet/upgrades/active
   R=$(readlink $A)
   pgbillet() { systemd-run --quiet --wait --pipe --collect -p EnvironmentFile=/etc/billet/server.env "$@"; }
   before094() { [ "$OLD" != v0.94.0 ] && [ "$(printf '%s\n' "$OLD" v0.94.0 | sort -V | head -n 1)" = "$OLD" ]; }
   stuck() {
     before094 && [ -n "$R" ] && [ "$(readlink $A)" = "$R" ] &&
     grep -q '"step": *"rolled_back"' "$R/journal.json" &&
     grep -q '"ledger": *"external"' "$R/journal.json" &&
     ! grep -q '"untouched": *true' "$R/journal.json" &&
     grep -q "\"from_version\": *\"$OLD\"" "$R/journal.json" &&
     grep -q "\"to_version\": *\"$NEW\"" "$R/journal.json" &&
     billet version | grep -q "^billet $OLD "
   }
   refused() {
     [ -n "$SEEN" ] && journalctl -u billet-server --after-cursor "$SEEN" -o cat --no-pager |
     grep -E "older than the release that last served this ledger: it was last served by v?${NEW#v} .* this binary is v?${OLD#v}\." | tail -n 1 | grep .
   }
   stuck && echo "right: $R went back from $NEW to $OLD"
   ```

   It must print `right:`. **If it prints nothing, this is not that case. Leave the claim in place.**

4. Let billet try once more to finish, and see why the server doesn't start. The server is stopped first, because systemd starts it again every few seconds and only what this try logs counts:

   ```
   SEEN=
   ( exec 9<>/var/lib/billet/upgrades/transaction.lock && flock -n 9 && stuck && systemctl stop billet-server ) &&
   SEEN=$(journalctl -n 1 -q -o cat --show-cursor | sed -n 's/^-- cursor: //p')
   [ -n "$SEEN" ] && echo "stopped"
   ```

   It must print `stopped`. If it doesn't, another upgrade is at work or something has changed: start again at the first step.

   ```
   pgbillet /usr/bin/billet host-upgrade --resume --config /etc/billet/billet.yaml
   refused
   ```

   The resume must fail, and the last command must then print the server's own words, `this billet is older than the release that last served this ledger`, with both releases.

   **If nothing is printed, leave the claim in place** and run `billet host-upgrade --status --config /etc/billet/billet.yaml`. If it says `no upgrade has claimed this machine`, billet did finish going back, even if the resume reported the failed upgrade once more: this is now [case A](#a-it-failed-before-the-commit). Otherwise the server didn't start for another reason, and that is what to look for.

5. Remove the claim and run the upgrade again. This takes the lock every upgrade on this host takes, and checks everything once more before it removes anything:

   ```
   ( exec 9<>/var/lib/billet/upgrades/transaction.lock && flock -n 9 &&
     stuck && refused && rm "$A" && echo "removed the claim of $R" ) &&
   pgbillet /usr/bin/billet host-upgrade --version "$NEW" --config /etc/billet/billet.yaml &&
   systemctl start billet-upgrade.timer
   ```

If this host also runs a node, its node may be stopped until that upgrade finishes. If the upgrade fails again, the timer stays stopped. Fix what failed and look at `--status` again. If it says `no upgrade has claimed this machine`, run only the last two commands again. If it says `reached rolled_back`, start again at the first step. If it says `reached committed`, this is [case B](#b-and-c-it-failed-after-the-commit).

These steps are for Linux. They haven't been tried on a Mac, and these commands don't work there.

## B and C: it failed after the commit

Go forward if a release that fixes the problem is out. It keeps everything the ledger holds. Go back if there is none and you cannot wait.

### Going forward

These steps are the same on a control plane, on a node and on a host with both. The fixed release must be newer than the one that failed. Where the control plane and its nodes all failed, do the control plane first.

1. Stop billet:

   ```
   systemctl stop billet-node         # first, on a host with both
   systemctl stop billet-server
   ```

2. On a control plane with a SQLite ledger, copy the ledger, since these steps take no snapshot of their own. On PostgreSQL, back the database up with your own tool instead:

   ```
   df -h /root && du -sh /var/lib/billet/server        # room for one more copy?
   D=$(mktemp -d /root/before-recovery.XXXXXXXX) && cp -a /var/lib/billet/server "$D/" && echo "copied to $D"
   ```

3. Install the newer release over the one that failed:

   ```
   FIXED='<fixed release>'
   (
     set -eu
     curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
     BILLET_VERSION="$FIXED" BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
     billet version | grep "^billet $FIXED "
   )
   ```

   Go on only if the last line names it. On a node with `provider: firecracker`, check that the new binary can boot your guest images, or the next job cannot start. If it names an image that needs a newer generation, pull that image and ask again ([Guest images](guest-images.md)):

   ```
   billet images compatible --config /etc/billet/billet.yaml
   billet images pull --verify --config /etc/billet/billet.yaml <image>      # only for one it names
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
   BILLET_VERSION="${FIXED:?set it to the fixed release}" BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
   ```

6. [Check the host](#check-the-host).

**Do not remove the claim (`/var/lib/billet/upgrades/active`) to run an ordinary upgrade instead.** On a node, that left the host cordoned with its service stopped, because a release that never started leaves no record of how it ended. `--resume` needs no such step.

### Going back on a node

A node has no ledger, so nothing is lost. Its recovery directory holds the old binary.

1. Stop the node, once `right` still prints its line:

   ```
   right && systemctl stop billet-node
   ```

2. Put the old binary back:

   ```
   (
     set -eu
     right
     install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/.billet.back
     mv /usr/bin/.billet.back /usr/bin/billet
     billet version
   )
   ```

3. In case B, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `billet local up --config /etc/billet/billet.yaml`.

   If it refuses to start the node because its last process `never wrote its ending`, follow [When the node is refused a start](#when-the-node-is-refused-a-start).

4. Record the release, naming the one you went back to, then [check the host](#check-the-host):

   ```
   (
     set -eu
     curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
     BILLET_VERSION="$OLD" BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
     billet version | grep "^billet $OLD "
   )
   ```

### When the node is refused a start

A node that crashed after it started leaves no record of how it ended, or a record that it failed, and billet does not start another over it until you say you have looked. See what it left running, then acknowledge it, and run the command that was refused again. **The command the refusal prints does not work as printed** ([#2672](https://github.com/billet-dev/billet/issues/2672)): it needs `--config` and `--json` as well. Take the id from it and run it like this:

```
billet node ending show --config /etc/billet/billet.yaml --json
pgrep -a firecracker                # or: docker ps
billet node ending acknowledge --config /etc/billet/billet.yaml --invocation <id from the refusal> --json
```

If the refusal printed `--unrecorded` instead of an id, use that in its place.

This lets the node start and changes nothing else. The new process takes over whatever is still running.

### Going back on SQLite

billet copied the ledger while the control plane was stopped, just before it installed the new release. Going back puts that copy in place.

**What is lost is everything written to the ledger after the upgrade.** In case B with a server that never started, that is only what somebody's own commands wrote, such as the abort. In case C it is whatever the new release recorded while it ran: jobs, leases, applications, keys, people's sign-ins.

**Before you put the old ledger back, make sure no job that started after the upgrade is still running.** This applies in case C, and in case B if the new server started at all, as it can on a host that also runs a node. The old ledger has never heard of such a job, so its node destroys it as an orphan, and GitHub does not run the job again. While the new release still answers, run `sudo -u billet billet drain --wait --config /etc/billet/billet.yaml` and let the command finish. Read its last lines, not only `Drained`: they name any host it could not ask, and you must check those yourself. When the control plane does not answer, stop it first (`systemctl stop billet-server`), because one that keeps crashing can hand out another job between your check and the next step. Then look on each node for running jobs, and let them finish.

1. Stop billet, and keep every other billet command, and any automation that runs one, off this host until step 5:

   ```
   systemctl stop billet-node         # first, on a host with both
   systemctl stop billet-server
   ```

2. Check that the disk has room. The next step writes two more copies of the ledger, so `Avail` must be well above twice the size of `/var/lib/billet/server`:

   ```
   du -sh /var/lib/billet/server
   df -h /root /var/lib/billet/server
   ```

3. Keep the ledger as it is now, then put the copy and the old binary back. `S` is `server.state_dir`, so change it if yours is elsewhere. The block stops at the first command that fails, and removes nothing before the copy is whole and nothing else has the ledger open:

   ```
   (
     set -eu
     S=/var/lib/billet/server
     right
     test -s "$R/ledger.db"
     billet host-ledger holders --state-dir "$S"
     D=$(mktemp -d /root/before-recovery.XXXXXXXX)
     echo "copying the ledger to $D"
     cp -a "$S" "$D/server"
     diff -r "$S" "$D/server"
     sync
     echo "copied whole"
     install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/.billet.back
     install -m 0600 -o billet -g billet "$R/ledger.db" "$S/billet.db.restored"
     sync
     rm -f "$S/billet.db-wal" "$S/billet.db-shm"
     sync
     mv "$S/billet.db.restored" "$S/billet.db"
     mv /usr/bin/.billet.back /usr/bin/billet
     sync
     billet version
     echo "done"
   )
   ```

   Go on only if it ends with `done`. If it stops, fix the cause and run it again: each try makes a copy of its own. **Keep the first copy it called whole.** It is the ledger as the new release left it, and a later one may no longer be.

   The `-wal` and `-shm` files belong to the ledger you are replacing, and must not be left beside the copy. If the block was interrupted, start no service until it has ended with `done`.

4. **Abort the rollout again.** The copy was taken while the rollout was open, so the old ledger still asks for the release that failed. If you started the upgrade by hand, there is none, and the command says so. Automatic updates must then be off, as in [stopping the retries](#first-stop-the-retries):

   ```
   sudo -u billet billet rollout abort --reason "<failed release> does not start" --config /etc/billet/billet.yaml
   ```

5. In case B, run `billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `billet local up --config /etc/billet/billet.yaml`.

6. Record the release, naming the one you went back to, then [check the host](#check-the-host):

   ```
   (
     set -eu
     curl -fsSL https://raw.githubusercontent.com/billet-dev/billet/main/scripts/install.sh -o /root/install.sh
     BILLET_VERSION="$OLD" BILLET_INSTALL_DIR=/usr/bin sh /root/install.sh
     billet version | grep "^billet $OLD "
   )
   ```

### Going back on PostgreSQL

**billet takes no copy of a PostgreSQL database when it upgrades.** What going back costs depends on whether the new release has migrated it yet.

These commands are for a database called `billet` on this host that holds nothing but this deployment, in the schema `public`. For any other, use your own administrator's connection and your own names. Never run the schema steps on a schema that something else uses too.

First define a shell function that gives a billet command the database's address the way the services get it. `/etc/billet/server.env` is where the host role keeps the variable that `server.state.postgres.dsn_env` names:

```
pgbillet() { systemd-run --quiet --wait --pipe --collect -p EnvironmentFile=/etc/billet/server.env "$@"; }
```

**First, make sure no job is running that started after the backup you may have to restore**, because its node will destroy it. The SQLite steps above say how, with `pgbillet -p User=billet /usr/bin/billet` in place of `sudo -u billet billet`. This covers jobs that started before the upgrade too, if they are newer than the backup.

Then stop every control plane of the deployment and both its timers, and ask the database whose it is and how far it has been migrated:

```
systemctl stop billet-upgrade.timer billet-backup.timer billet-server
sudo -u postgres psql -d billet -tAc 'select deployment_id from public.deployment_binding'
cat /var/lib/billet/server/deployment-id; echo                  # must be the same id
sudo -u postgres psql -d billet -tAc 'select max(version) from public.schema_migrations'
```

Compare the last answer with `ledger_schema` in `release-manifest.json` on the old release's GitHub page.

**If the number is still the old release's, nothing is lost.** Put the old binary back **before** you run any other billet command:

```
(
  set -eu
  right
  install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/.billet.back
  mv /usr/bin/.billet.back /usr/bin/billet
  billet version
  echo "done"
)
```

Only if it ends with `done`, abort the rollout and finish the upgrade:

```
pgbillet -p User=billet /usr/bin/billet rollout abort --reason "$FAILED does not start" --config /etc/billet/billet.yaml
pgbillet /usr/bin/billet host-upgrade --resume --config /etc/billet/billet.yaml
```

Then record the release with the installer, as in the SQLite steps, and [check the host](#check-the-host).

**If the number is higher, going back means restoring a backup, and everything written since that backup is lost.** The packaged timer takes one a day. `billet local recover` does not do this: the old release's refuses the migrated database, and the new release's restores the backup and then migrates it again. Move the migrated tables aside, and let the old release restore into an empty schema:

1. Find the newest backup from before the upgrade. It must hold the database, and the old release must have made it. If the bucket holds a newer one, use that ([Backup, restore and recover](backup-restore-recover.md)):

   ```
   ls /var/lib/billet/backups
   A=/var/lib/billet/backups/<archive>
   grep -iE 'version|deployment' "$A/manifest.json"
   ls -l "$A/ledger/billet.pgdump"        # without this file the backup cannot bring the ledger back
   ```

2. **Turn automatic updates off** in `/etc/billet/billet.yaml`, as in [stopping the retries](#first-stop-the-retries), even if you aborted the rollout. The backup has never heard of your abort, so the deployment would start the failed release again.

3. Put the old binary back, and move the migrated schema aside. This deletes nothing. It stops before it moves anything if the backup or the database is not this deployment's:

   ```
   (
     set -eu
     right
     ID=$(cat /var/lib/billet/server/deployment-id)
     printf '%s\n' "$ID" | grep -xE '[0-9a-f]{32}'
     grep -q "$ID" "$A/manifest.json"
     test -s "$A/ledger/billet.pgdump"
     install -m 0755 -o root -g root "$R/preserved/billet" /usr/bin/.billet.back
     mv /usr/bin/.billet.back /usr/bin/billet
     billet version
     sudo -u postgres psql -d billet -v ON_ERROR_STOP=1 -1 \
       -c "DO \$\$ BEGIN IF (SELECT deployment_id FROM public.deployment_binding) IS DISTINCT FROM '$ID' THEN RAISE EXCEPTION 'this database belongs to another deployment'; END IF; END \$\$" \
       -c 'ALTER SCHEMA public RENAME TO public_after_upgrade' \
       -c 'CREATE SCHEMA public AUTHORIZATION billet'
     echo "done"
   )
   ```

   If it says `public.deployment_binding` does not exist, an earlier try already moved the schema: check that `public_after_upgrade.deployment_binding` holds this deployment's id, and go on. If it says `public_after_upgrade` already exists, stop and find out what each of the two schemas holds. It may be your only copy of the migrated ledger, so do not drop it.

4. Ask for the plan first. `--old-controller-fenced` is you saying that no other control plane of this deployment can start:

   ```
   pgbillet /usr/bin/billet local restore --from "$A" --old-controller-fenced --dry-run --config /etc/billet/billet.yaml
   ```

   If it says that it installs the ledger from the backup, restore:

   ```
   pgbillet /usr/bin/billet local restore --from "$A" --old-controller-fenced --config /etc/billet/billet.yaml
   ```

5. If the backup holds an open rollout to the failed release, abort it, or the hosts go on with it. If none is open, the second command says so:

   ```
   pgbillet -p User=billet /usr/bin/billet rollout status --config /etc/billet/billet.yaml
   pgbillet -p User=billet /usr/bin/billet rollout abort --reason "$FAILED does not start" --config /etc/billet/billet.yaml
   ```

6. In case B, run `pgbillet /usr/bin/billet host-upgrade --resume --config /etc/billet/billet.yaml`. In case C, run `pgbillet /usr/bin/billet local up --config /etc/billet/billet.yaml`.

7. Record the release with the installer, as in the SQLite steps, then [check the host](#check-the-host).

Turn automatic updates back on when a release with the fix is out. Keep `public_after_upgrade` until you are sure you need nothing from it.

## Check the host

```
billet version
billet host-upgrade --status --config /etc/billet/billet.yaml        # no claim, and `installed` names the release you put here
systemctl is-active billet-server billet-node
sudo -u billet billet status --config /etc/billet/billet.yaml        # on the control plane: the nodes are back
```

On PostgreSQL, run that last one as `pgbillet -p User=billet /usr/bin/billet status --config /etc/billet/billet.yaml`.

**If jobs stay queued at GitHub after the control plane was down**, queue any one job in the same organization. When no control plane has been connected for longer than about 45 seconds, waiting jobs can get stuck there until another one is queued ([#2629](https://github.com/billet-dev/billet/issues/2629)).

When all of this is right, start a control plane's timers again:

```
systemctl start billet-upgrade.timer billet-backup.timer
```

If you turned automatic updates off, start only `billet-backup.timer`. Until the node next restarts, the control plane may go on showing the manifest of the release that failed for it, because a node reads that once, when it starts.

The host then follows its release settings again, which by default means the `stable` channel. billet never starts a release again after you aborted its rollout in this ledger, so going back holds until a newer one is out. If you turned automatic updates off instead, turn them on again, and start `billet-upgrade.timer`, once a release with the fix is out.

## What was rehearsed

On 2026-12-27, on throwaway hosts running Ubuntu 24.04 under systemd, from the published v0.91.0 package to a build of `main` made to fail at the point named. The table says what each way out did.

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
| Node, Docker, handoff, one GitHub job running | B: the node does not start | forward; back; back the quick way | all worked: the job succeeded and its lease closed once. In one forward run the job finished while the node was down, so its lease reads `failed` |
| Node, Docker, handoff, one GitHub job running | C: the node crashes 25 seconds after each start | forward; back; back the quick way | all worked: the job ran on in the same container and succeeded, and its lease closed once. Only the quick way needed no acknowledgement |
| Node, Docker, handoff, one GitHub job running | B: the node crashes 6 seconds after each start | back the quick way | worked, in the same way |
| Control plane and node on one host, SQLite | B: the server does not start | forward; back | both worked |

The handoff rows used test builds, because billet refuses `node.stop: handoff` on Docker. Going forward and back, the node was stopped first and stayed down for about three minutes. The quick way stopped nothing first, and the old release had the job again within seconds.

The steps for going back were run as they are printed here, except for recording the release, which used a local copy of the installer. The ones that replace a ledger were also run with the wrong old release named, with the ledger held open, and against another deployment's id: each stopped and left the ledger as it was. The quick way was pasted into a root shell over SSH and the connection cut at 30 different moments. The binary was always whole, and pasting the block again always finished the job.

[The steps for a standby that cannot finish going back](#a-standby-that-cannot-finish-going-back) were run as printed on 2026-12-28, on two packaged control planes sharing one PostgreSQL 18 ledger and running no node, between two test builds of one commit. The standby then ran the new release and took over within seconds of the other one stopping. The same steps left the claim in place with the wrong old release named, with an upgrade that had stopped nothing yet, with a server that a unit assertion kept from starting, with a masked server whose log still held an earlier refusal, with another process holding the upgrade lock before the server was stopped and again before the last step, and with the claim changed to another upgrade's. A new release that also changed the ledger's schema was not tried: its server's log says something else, so the steps stop there.

**Not rehearsed:**

- Handoff on Firecracker, the backend it is for. What this page says about running jobs losing name lookups, with `node.monitoring.flows` or an egress list, comes from reading the code.
- A Firecracker, Tart, EC2 or CodeBuild node. A Mac's services are launch agents, so these commands do not apply to it.
- Going back on a node with a job that the new release itself started. The old release has only been seen taking over jobs it started.
- A PostgreSQL deployment with a standby, apart from the one below.
- An upgrade the control plane sent to its node. The node's upgrades above were run on the node with `billet host-upgrade`, which is the program the control plane starts there.
- Release signatures. The test builds are not signed, so the upgrades ran with `--skip-signature-verification`.
