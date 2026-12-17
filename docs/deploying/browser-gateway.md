# The browser gateway

A managed browser session runs in a Lambda MicroVM ([ADR-057](../reference/decisions/adr-057-managed-browser-backend.md)), and the only way out of it is the deployment's gateway: each connection names its session by a credential its node made, and the gateway carries it only to what that session's list of hosts allows, by an address it resolved itself, never a private one or one of the deployment's own. The gateway is `billet gateway serve`, a unit of its own under an account of its own that reads nothing of billet's.

This page sets the gateway up on the host it runs on. A beta deployment runs it beside the control plane and the node on one instance, which is what billet builds today; production runs it on an instance of its own in the sessions' VPC (below).

## What the package installs

The `billet` package installs the two units and an example, and starts nothing:

| What | Where |
|---|---|
| The service | `billet-gateway.service`, run as `billet-gateway` |
| Its control socket, where nodes register sessions | `billet-gateway.socket`, listening on `/run/billet-gateway/control.sock` |
| The account | `billet-gateway`, made by the package; an existing account of that name with another home refuses the install |
| Its configuration directory | `/etc/billet-gateway`, `root:billet-gateway` 0750, empty |
| Its key | `/var/lib/billet-gateway/key.pem`, made at its first start and never replaced, since every session's grant pins it |
| An example file | `/usr/share/billet/gateway.yaml` |

## Configure it

Copy the example and make it true for this host:

```bash
sudo install -o root -g billet-gateway -m 0640 /usr/share/billet/gateway.yaml /etc/billet-gateway/gateway.yaml
sudoedit /etc/billet-gateway/gateway.yaml
```

| Key | What it is |
|---|---|
| `listen` | where sessions reach it: an IP literal of this host and a port, never every address. Its own address is always denied to the sessions it carries |
| `state_dir` | `/var/lib/billet-gateway`, the unit's state directory |
| `control_socket` | `/run/billet-gateway/control.sock`, the path `billet-gateway.socket` listens on, byte for byte: the gateway refuses a socket handed it at another path |
| `node_uid` | the one account whose registrations it takes: `0` for a node run as root, as `billet-node.service` runs it. Always written out |
| `resolvers` | public resolvers it asks every name of, fully qualified, as `IP:port`. Never the host's stub, a link-local, private or shared address, or a VPC's resolver, which a security group does not govern |
| `deny` | prefixes no session reaches, beside every address that is not public: the deployment's own public addresses (its control plane's, its nodes', its Elastic IP) |
| `edge_origin` | the control plane's edge, as an `https` origin with no path (a name or a public IPv4 address, the default port left out), at which the gateway presents its sessions' egress probes: the one place its own probe may reach though `deny` names it. Leave it out and the gateway presents none (see below) |
| `control_listen` | for nodes on other hosts ([below](#nodes-on-other-hosts)): an IP literal of this host and a port, never `listen`'s. Leave it out and the gateway takes registrations on its socket alone |
| `nodes` | the nodes `control_listen` admits, each a `name` (lower-case letters, digits, `.`, `-`, `_`) and the `keys` it may present, the SHA-256 of each in lower-case hex as `billet node gateway-key` prints it: one, or two while it rotates |
| `public_addresses` | this host's public addresses (its Elastic IP), as IP literals: a node on another host cannot read them, so the gateway proves itself unable to reach these for it |

Then deny it this host's own addresses, which only this host can name: its private address and, where it holds one, its Elastic IP. systemd judges what reaches the gateway by its source and what leaves by its destination, so sessions, which come from the VPC's other addresses, still reach it, and the gateway can no longer dial this host (the node's and the control plane's listeners among them). Anything on this host that dials the gateway's own `listen` address is refused as well, which nothing of billet's does.

```bash
sudo systemctl edit billet-gateway.service
```

```ini
[Service]
IPAddressDeny=10.0.1.5/32 203.0.113.7/32
```

The packaged test does not apply this drop-in: these addresses are each host's own. `billet check` on the node's host proves it is in force: the gateway dials, from inside its own unit, the instance metadata service, loopback, every address of this host's own and its public address, and reads billet's state directories, and the check fails while any of them answers. The check dials the same targets itself, from outside the unit, and counts which the unit holds (this host reaches them) and which nothing on this host reaches at all (an Elastic IP its own security group drops, say), which the gateway cannot reach either. Each is counted, never named, since a host's own address is named nowhere off it. The drop-in names every address on the host's interfaces, an IPv6 address among them, since the check dials each.

Put the Elastic IP in `gateway.yaml`'s `deny` as well. Then start it:

```bash
sudo systemctl enable --now billet-gateway.socket billet-gateway.service
```

A package upgrade restarts a running gateway onto the new binary, and `billet host-upgrade` (the upgrade timer's rollouts among them) a running, enabled one; its sessions' nodes register them again.

The service reports ready only once both its listeners are bound. `journalctl -u billet-gateway` names its identity, the SHA-256 of its key's public key, which each session's grant pins.

## What the unit refuses it

On a host that also runs the node, any account could ask the instance's metadata service for the node's role, and the gateway parses every session's traffic. So the unit takes from it everything it does not need. `scripts/test-unit-sandboxes.sh` starts the packaged unit under real systemd and proves the first three by their effect, then removes each one's directive and requires the proof to fail for that reason:

- **None of billet's state.** `/var/lib/billet`, `/etc/billet`, `/run/billet` and `/srv/jailer` are absent in its namespace: the control plane's ledger, App key, wire CA and sealing keys, and the node's identity.
- **No name of the host's.** It reads an empty `/etc/hosts`, so a session's name is only ever what its public resolvers answered.
- **None of the host's own addresses by IP**, in or out: loopback (proved), link-local (the metadata service, the VPC's resolver at 169.254.169.253, the time service) and multicast, and EC2's IPv6 metadata, DNS and time addresses, and the host's private address and Elastic IP by the drop-in above. A private range is not denied there, since sessions arrive from the VPC's private addresses; the gateway's own rule admits a session only to a public address, never its own `listen` address, and nothing in `deny`.
- **No privilege.** No capabilities, no new privileges, a system-call filter, and a read-only system.

The gateway refuses to start as root or as the node's account, with a key another account may read, or in a state directory another account may change. A socket systemd hands it is held to its configured path; one it binds itself, to directories no other account could change. Each node holds the socket to the same rule before it asks the gateway anything.

## Measuring a session's address

Where `server.browsers.egress_probe` is set, a session's node asks this gateway, on its control channel, to present the session's egress probe at the control plane's edge before the session's MicroVM runs ([#1565](https://github.com/billet-dev/billet/issues/1565), [ADR-062](../reference/decisions/adr-062-measured-session-egress.md)), so the edge records the address a session's traffic leaves from. Name the edge in `edge_origin`, its `server.edge.public_url` as an origin: `https`, the host in lower case and its port if it names one other than 443, with no path; a name or a public IPv4 address, never IPv6, since the probe is presented over IPv4. The gateway presents a probe there alone, at the edge's probe route, by POST, following no redirect and reading nothing of the answer but its status. That is its one exception to `deny`, which keeps every session from the control plane: the probe may reach whatever address the `edge_origin`'s name resolves to through `resolvers` though `deny` names it, and sends the probe only once the edge's certificate is verified as that name; it is still refused an address that is not public, and the drop-in above still refuses it this host's own. A session is held to `deny` as before. With no `edge_origin` the gateway presents no probe, and a gateway on the control plane's own host cannot reach its edge at all, so in either case its sessions' addresses are unknown.

## Nodes on other hosts

A node reaches a gateway on its own host through its socket. A gateway on a host of its own takes nodes on other hosts at `control_listen` instead (#2200): the same requests as its socket, over TLS 1.3, each side held to a key the other names, and no authority trusted.

On each such node, make the key it presents and read its digest:

```bash
sudo billet node gateway-key
```

The key is made once under `node.state_dir`, in `gateway-key/`, and printed again at every asking. List it in the gateway's file, with this host's Elastic IP:

```yaml
control_listen: 10.0.1.5:7443
nodes:
  - name: browser-node-1
    keys: [3f1c…]
public_addresses: [203.0.113.7]
```

Then `sudo systemctl reload billet-gateway`. Point the node at the gateway's address and identity, which `journalctl -u billet-gateway` names at every start, in place of `control_socket` and `account`:

```yaml
node:
  lambda_microvm:
    gateway:
      address: 10.0.1.5:3128
      control:
        address: 10.0.1.5:7443
        identity: 9a4e…
```

A node's sessions are held under its name, and no node reads, forgets or takes over another's. The gateway's security group admits `control_listen`'s port from its nodes alone.

**A reload revokes.** `systemctl reload billet-gateway` reads the file again: a node no longer named has every session it registered forgotten and each connection they held closed, and its next request is refused as not admitted. A request admitted before the reload is answered before its sessions are forgotten, so nothing it registered survives. A file that cannot be read, or is not one, leaves the nodes admitted as they were, and the journal says so. Every other key in the file waits for a restart, and the journal names any that changed.

**Rotating a node's key.** `billet node gateway-key rotate` makes the next key and prints its digest. List it beside the current one (a node names at most two) and reload, then `billet node gateway-key rotate --promote`, which asks the gateway with the next key first and makes it the node's own only once the gateway admits it. List the next key alone and reload again.

`billet check` on such a node proves the gateway at `control.address` presents the key the node pins and answers that identity, that it admits the node's key, and that it reaches none of its refusals from inside its own unit, its file's `public_addresses` among them: a gateway whose file names none fails the check. The check dials nothing itself, since this host's reach says nothing of the gateway's.

## Production

On an instance of its own the gateway holds the deployment's Elastic IP, its fixed egress address, and its security group admits the sessions' connector on `listen`'s port and its nodes on `control_listen`'s.
