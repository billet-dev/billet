package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
)

// A PINNED OPERATION RUNS EVERY COMMAND AGAINST ONE CLUSTER (#2369). Each `ceph` and `rbd` subprocess reads its
// configuration when it starts, so an operation of several commands has no cluster it is bound to: a node's
// configuration pointed at another cluster and back while it runs has its steps answered by both. The binding is
// the monitors, not a copy of the configuration or the keyring: measured on Ceph 20.2.0 (2026-12-21, two
// throwaway clusters on loopback), a client given `--fsid A` connects to B and answers B's fsid, and so does one
// whose configuration holds A's fsid and B's mon_host, so Ceph never holds a client to an fsid; while `-m` with
// a cluster's monitor addresses overrides the configuration's mon_host for `ceph` and `rbd` alike, takes several
// address vectors (a dead one first is passed over), and fails bounded when none answers. A keyring swapped
// under a pin can only fail authentication, which is a refusal, never another cluster's answer.
//
// So a pin is taken by one `ceph mon dump`, whose fsid names the operation's store and whose every monitor's
// address vector is then given as `-m` to each command the operation runs under the pinned context.

// pinned is one operation's binding of one client to one cluster: its fsid and the `-m` that reaches its
// monitors alone.
type pinned struct {
	owner any
	fsid  string
	mons  string
}

// pinsKey is the context key under which an operation's pins are held, one per client.
type pinsKey struct{}

// pinOf is ctx's pin of owner, nil where it holds none.
func pinOf(ctx context.Context, owner any) *pinned {
	pins, ok := ctx.Value(pinsKey{}).([]*pinned)
	if !ok {
		return nil
	}

	for _, p := range pins {
		if p.owner == owner {
			return p
		}
	}

	return nil
}

// withPin is ctx holding p beside the pins it holds already.
func withPin(ctx context.Context, p *pinned) context.Context {
	pins, ok := ctx.Value(pinsKey{}).([]*pinned)
	if !ok {
		pins = nil
	}

	return context.WithValue(ctx, pinsKey{}, append(slices.Clip(pins), p))
}

// monMap is `ceph mon dump --format json` as a pin reads it.
type monMap struct {
	FSID string `json:"fsid"`
	Mons []struct {
		Name        string `json:"name"`
		PublicAddrs struct {
			Addrvec []struct {
				Type string `json:"type"`
				Addr string `json:"addr"`
			} `json:"addrvec"`
		} `json:"public_addrs"`
	} `json:"mons"`
}

// errNotAMonMap is an answer to `mon dump` a pin cannot be taken from.
var errNotAMonMap = errors.New("ceph: the monitor map is not what `mon dump` prints")

// pinFrom is the pin out, a `mon dump --format json`'s answer, takes for owner: its fsid, and every monitor's
// address vector, each address an address and a port of the msgr1 or msgr2 protocol, as `-m` takes them. An
// answer naming no fsid, no monitor, a monitor with no address, or anything else is none.
func pinFrom(owner any, out []byte) (*pinned, error) {
	var m monMap
	if err := json.Unmarshal(out, &m); err != nil {
		return nil, errNotAMonMap
	}

	if !isFSID(m.FSID) {
		return nil, fmt.Errorf("%w: it names no fsid", errNotAMonMap)
	}

	if len(m.Mons) == 0 {
		return nil, fmt.Errorf("%w: it names no monitor", errNotAMonMap)
	}

	vecs := make([]string, 0, len(m.Mons))

	for _, mon := range m.Mons {
		addrs := make([]string, 0, len(mon.PublicAddrs.Addrvec))

		for _, a := range mon.PublicAddrs.Addrvec {
			if a.Type != "v1" && a.Type != "v2" {
				return nil, fmt.Errorf("%w: monitor %s has an address of a protocol %s", errNotAMonMap,
					bounded(mon.Name), bounded(a.Type))
			}

			if _, err := netip.ParseAddrPort(a.Addr); err != nil {
				return nil, fmt.Errorf("%w: monitor %s's address is not an address and port", errNotAMonMap,
					bounded(mon.Name))
			}

			addrs = append(addrs, a.Type+":"+a.Addr)
		}

		if len(addrs) == 0 {
			return nil, fmt.Errorf("%w: monitor %s has no address", errNotAMonMap, bounded(mon.Name))
		}

		vecs = append(vecs, "["+strings.Join(addrs, ",")+"]")
	}

	return &pinned{owner: owner, fsid: m.FSID, mons: strings.Join(vecs, ",")}, nil
}

// PinStore binds every command ctx's operation runs on c to one cluster (#2369), the one c's configuration names
// now, and answers that context with the store it is bound to, as StoreID names it, for its caller to hold to the
// store it expects: a pin of another store is refused by its caller, never adopted. A context already pinned for
// c answers its pin's store and asks nothing. An answer that cannot be read is could-not-tell, and the context it
// was given comes back unpinned, never used.
func (c *Client) PinStore(ctx context.Context) (context.Context, string, error) {
	if p := pinOf(ctx, c); p != nil {
		return ctx, c.storeIDOf(p.fsid), nil
	}

	read := c.readMonMap
	if read == nil {
		read = func(ctx context.Context) ([]byte, error) { return c.cephCmd(ctx, true, "mon", "dump") }
	}

	out, err := read(ctx)
	if err != nil {
		return ctx, "", fmt.Errorf("ceph: read the monitor map to bind the operation to one cluster: %w", err)
	}

	p, err := pinFrom(c, out)
	if err != nil {
		return ctx, "", err
	}

	return withPin(ctx, p), c.storeIDOf(p.fsid), nil
}

// pinOperation is ctx bound to one cluster for one of c's own operations that removes or discards something,
// whose steps (what it reads, then what it removes) must all be answered by the cluster it began on (#2369); a
// context its caller pinned already is kept.
func (c *Client) pinOperation(ctx context.Context) (context.Context, error) {
	ctx, _, err := c.PinStore(ctx)

	return ctx, err
}

// storeIDOf is StoreID's answer for the cluster fsid names.
func (c *Client) storeIDOf(fsid string) string {
	return "ceph:" + fsid + "/" + c.cfg.CachePool
}

// errUnboundCommand is a command of a pinned operation not built from its client's identity, which a pin cannot
// vouch for.
var errUnboundCommand = errors.New("ceph: a command of an operation bound to one cluster was not built from its " +
	"client's identity, so it was not run")

// pinnedArgs is args as a command of ctx's operation runs them: under c's pin, reaching only the pinned cluster's
// monitors, and refused unless it begins with c's identity, the only arguments a pin is known to override.
func (c *Client) pinnedArgs(ctx context.Context, args []string) ([]string, error) {
	p := pinOf(ctx, c)
	if p == nil {
		return args, nil
	}

	id := c.identity()
	if len(args) < len(id) || !slices.Equal(args[:len(id)], id) {
		return nil, errUnboundCommand
	}

	return append([]string{"-m", p.mons}, args...), nil
}

// exec runs one ceph or rbd command of ctx's operation: the one place every one of c's commands is started.
func (c *Client) exec(ctx context.Context, bin string, args []string) ([]byte, error) {
	args, err := c.pinnedArgs(ctx, args)
	if err != nil {
		return nil, err
	}

	return c.run(ctx, bin, args)
}

// execStream is exec for a command whose input and output are streams.
func (c *Client) execStream(ctx context.Context, bin string, args []string, in io.Reader, out io.Writer) error {
	args, err := c.pinnedArgs(ctx, args)
	if err != nil {
		return err
	}

	return c.stream(ctx, bin, args, in, out)
}

// fakeMonMapFSID is the cluster a test runner's operations are pinned to (fakeMonMap).
const fakeMonMapFSID = "00000000-0000-4000-8000-000000000000"

// fakeMonMap is a test runner's monitor map: one monitor on loopback of a fixed cluster, answered without asking
// the runner, so a test of what an operation asks sees only what it asked. Only withRunner gives it, to a runner
// that cannot answer `mon dump`; a test of a pin gives its own (withMonMap).
func (c *Client) fakeMonMap(context.Context) ([]byte, error) {
	return fmt.Appendf(nil, `{"fsid":%q,"mons":[{"name":"a","public_addrs":{"addrvec":`+
		`[{"type":"v2","addr":"127.0.0.1:3300"},{"type":"v1","addr":"127.0.0.1:6789"}]}}]}`, fakeMonMapFSID), nil
}

// withMonMap reads the monitor map an operation is pinned to with read, nil asking the runner as the cluster is
// asked; given after withRunner. Only a test of a pin gives it.
func withMonMap(read func(ctx context.Context) ([]byte, error)) Option {
	return func(c *Client) {
		c.readMonMap = read
	}
}
