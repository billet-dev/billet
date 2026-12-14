# An EC2 node's handover

What a `billet node` on the `ec2` provider with `node.stop: handoff` did with a running job across a restart of its service ([#1880](https://github.com/billet-dev/billet/issues/1880), [#1889](https://github.com/billet-dev/billet/issues/1889)). On EC2 the compute is an instance, not a process on the host, so the next node process adopts it by the provider's list, as after a crash; this is the first time that was done live, on a planned stop, with a job running.

## The run (2026-12-13, billet-ec2-01, billet v0.72.0, wire 119)

The node, billet-ec2-01, had been converged with `stop: handoff` in its configuration, and its process (started 14:31:28 UTC) read it at its start. A guest-image build was dispatched as the work to hand over, `publish=false`: its x86_64 leg ran on one `m7i.4xlarge` instance this node launched at 15:05:04 UTC, and its job started at 15:07:32. Its aarch64 leg never reached the node: the build's target's share of the deployment was spent by the x86_64 leg (the controller said so at 15:05:01, `the allocator has no room: its target's share is spent`), so GitHub offered it again every five minutes and it waited, unrelated to the handover.

At 15:20:51 UTC the node's service was restarted under the converge guard, which held it to exactly one instance and one unfinished job of that run on the node:

- **The old process handed over and did not drain.** Its record in `<node.state_dir>/endings.json` reads `"ending": "handed-off"`, `drain_requested: false`, ended 15:20:52.435. It logged `handing over to the next node process: the compute running here keeps running and is adopted when billet node starts again`, and returned at once rather than after the job.
- **The new process adopted the running job.** Started 15:20:52.509, about 74 ms after the old one ended, it logged `adopted a running job from an earlier run; it will be left to finish and its capacity stays held` for the job's runner and instance, and `reconciled compute left by an earlier run found=1 adopted=1`. Its own ending reads `running`.
- **Nothing about the job changed.** Its lease stayed on billet-ec2-01, unfinished, with the same `launch_incarnation` before (15:20:23) and after (15:20:56) the restart, the same instance id, and the node said it was running one instance both before and after.
- **Every earlier invocation of the node's process had ended `drained`,** including the one whose stop was the converge that set `stop: handoff`: a drain, since the process it stopped read the setting before it existed.

The run was then cancelled and its one uploaded artifact deleted by id; it published nothing.

## What it proves, and what it does not

A node on EC2 with `stop: handoff` hands a running job over on a planned restart: the instance runs on, the next process adopts it by the provider's list and holds its capacity, and nothing drains. The same holds for a Firecracker node, whose guests outlive its process on the host ([Draining and stopping](../../operating/draining-and-stopping.md)).

It does not prove CodeBuild's handover, which no live run has shown: `stop: handoff` on a `codebuild` node is accepted and stays unproven until one is recorded here. Nor does it measure a handover with several jobs running, or one across a host's reboot, which ends the process differently and is not a handover.
