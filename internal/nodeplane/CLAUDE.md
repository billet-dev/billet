# internal/nodeplane

The control plane's half of the node wire: routes, guards, dispatch, and the compute barrier loop. Load `billet-node-wire` and `billet-capacity` before changing anything here.

- A registration proves who a node is; only a command proves what it may do. `/v1/register` authenticates before it reads a body.
- The plane decodes bodies strictly (`DisallowUnknownFields`, and one JSON value with nothing after it) and a node decodes responses leniently, so a new field is gated on the protocol version.
- A route a node starts or ends a machine on (a runner's withdrawal, and the mark that a lease is launching, without which the next sweep destroys the machine as an orphan) is wrapped in `answered`: `writeStoreErr` writes nothing for a call that ran out of time, net/http then answers an empty 200, and a node of an earlier release reads that as done. The node takes only 204 for a runner's withdrawal (`withdrawRunner`), which every control plane that has the route answers.
- Commands to a host are a queue with a ten-minute timeout that starts when queued. A node runs one at a time, except launches and browser sessions' starts (#1132), each on a provider that allows several (four on Firecracker), and, from VersionDestroysBeside, destroys there, which run beside its loop one at a time; a tend or a sweep there takes a turn in the destroys' line behind the launches and starts in flight, and every other command waits for all three. A poll names the destroys the node holds, and only those it does not name are given back as lost. `takeLocked` keeps back a launch while a destroy of its request is out to that node, and every destroy past `nodeapi.MaxDestroysRunning` out; a destroy's proof forgets only the ownership records delivered by the time it was taken (`leaseOwner.seq`).
- An inventory is an observation, never permission to claim another node's lease or workspace compute (`alloc.CheckInventoryPlacement`, which refuses with `ErrRefused` a list naming one, #1081), and a proof of absence is two observations spanning the grace.

Gates (CI runs them on every push; locally, `scripts/gates/verify.sh`): `scripts/gates/check.sh`.
