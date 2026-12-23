package ceph

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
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
//
// A CLIENT ACTS ON ONE STORE FOR ITS LIFE: the one its configuration declares (node.ceph.fsid, #2398), or, where it
// declares none, the first its pins find, under one lock, which every later pin of it,
// whatever it expects and whether it read a map or inherited one, is held to. What a long-lived client made,
// marked, holds or recorded is that store's, and a configuration moved to another is refused for every operation,
// a retry among them, until the process starts again on it. So a map read within pinReuse is reused for the
// client's store rather than read again, and dropped on any command that fails under it but with the pinned
// cluster's own word that what it named does not exist: it bounds how often `mon dump` runs (134 ms, 2026-12-21),
// and never stands in for comparing the store, which every pin does itself.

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

// withoutPin is ctx holding no pin of owner.
func withoutPin(ctx context.Context, owner any) context.Context {
	pins, ok := ctx.Value(pinsKey{}).([]*pinned)
	if !ok {
		return ctx
	}

	var kept []*pinned

	for _, p := range pins {
		if p.owner != owner {
			kept = append(kept, p)
		}
	}

	return context.WithValue(ctx, pinsKey{}, kept)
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
// answer naming no fsid, no monitor, a monitor with no address, an fsid or a monitor list named twice or in
// another case (which Go's decoder would take either of), or anything else is none.
func pinFrom(owner any, out []byte) (*pinned, error) {
	fsid, err := oneString(out, "fsid")
	if err != nil || !isFSID(fsid) {
		return nil, fmt.Errorf("%w: it names no one fsid", errNotAMonMap)
	}

	if err := oneMember(out, "mons"); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotAMonMap, err)
	}

	var m monMap
	if err := json.Unmarshal(out, &m); err != nil || m.FSID != fsid {
		return nil, errNotAMonMap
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

// pinReuse is how long a client reuses the monitor map of its own store before reading it again (#2397). The
// store is the client's for its life, every pin compares it, and the map is dropped on any command that fails under
// it, so its age guards only against monitors that moved, which fail and are read again rather than reach another
// cluster: ten minutes, so a launch on any node that launches at least that often asks no `mon dump` of its own.
const pinReuse = 10 * time.Minute

// ErrStoreElsewhere is a pin whose cluster is not the store its operation expects: refused, never adopted.
var ErrStoreElsewhere = errors.New("ceph: this node's store is not the one the operation expects")

// storeElsewhere is the refusal of a cluster that answered as another store than the one expected: errors.Is
// ErrStoreElsewhere, and StoreElsewhere says so to a caller that cannot import this package (a provider's, through
// provider.IsStoreElsewhere), so a store measured to be another is told from one that could not be read.
type storeElsewhere struct {
	found, expected, why string
}

func (e storeElsewhere) Error() string {
	return fmt.Sprintf("%v: it is %s, and %s %s", ErrStoreElsewhere, e.found, e.why, e.expected)
}

func (e storeElsewhere) Is(target error) bool { return target == ErrStoreElsewhere }

// StoreElsewhere says this is a store measured to be another than expected.
func (storeElsewhere) StoreElsewhere() bool { return true }

// pinCache is a client's monitor maps read within pinReuse, by the store each was expected to be, never one read
// expecting none: it bounds how often `mon dump` runs, and is dropped whole on any command that fails under a pin.
type pinCache struct {
	mu      sync.Mutex
	entries map[string]cachedPin
	// own is this client's store for its life (ownStore): the one its configuration declares (node.ceph.fsid,
	// #2398), and otherwise the first its pins find.
	own string
}

type cachedPin struct {
	p  *pinned
	at time.Time
}

func (pc *pinCache) get(expected string, now time.Time) *pinned {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	e, ok := pc.entries[expected]
	if !ok || now.Sub(e.at) >= pinReuse || now.Before(e.at) {
		return nil
	}

	return e.p
}

func (pc *pinCache) put(expected string, p *pinned, now time.Time) {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	if pc.entries == nil {
		pc.entries = map[string]cachedPin{}
	}

	pc.entries[expected] = cachedPin{p: p, at: now}
}

func (pc *pinCache) drop() {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	pc.entries = nil
}

// PinStore binds every command ctx's operation runs on c to one cluster (#2369), the one c's configuration names
// now, and answers that context with the store it is bound to, as StoreID names it. Every pin is held to c's own
// store (ownStore), and where expected names a store, to that too: a cluster that is not it is refused
// (ErrStoreElsewhere), never adopted. A context already pinned for c answers its pin's store, held the same way,
// and asks nothing. An answer that cannot be read is could-not-tell, and the context it was given comes back
// unpinned, never used.
func (c *Client) PinStore(ctx context.Context, expected string) (context.Context, string, error) {
	if p := pinOf(ctx, c); p != nil {
		return c.heldTo(ctx, ctx, p, expected)
	}

	c.pins.mu.Lock()
	reuse := cmp.Or(expected, c.pins.own)
	c.pins.mu.Unlock()

	if reuse != "" {
		if p := c.pins.get(reuse, time.Now()); p != nil {
			return c.heldTo(ctx, withPin(ctx, p), p, expected)
		}
	}

	read := c.readMonMap
	if read == nil {
		read = func(ctx context.Context) ([]byte, error) { return c.cephCmd(ctx, true, "mon", "dump") }
	}

	out, err := read(ctx)
	if err != nil {
		return ctx, "", fmt.Errorf("%w: %w", errPinUnread, err)
	}

	p, err := pinFrom(c, out)
	if err != nil {
		return ctx, "", err
	}

	pinned, store, err := c.heldTo(ctx, withPin(ctx, p), p, expected)
	if err == nil {
		c.pins.put(store, p, time.Now())
	}

	return pinned, store, err
}

// heldTo answers pinned and p's store where p is c's own store and expected's, or "" expects none; the unpinned
// context and a refusal otherwise.
func (c *Client) heldTo(unpinned, pinned context.Context, p *pinned, expected string) (context.Context, string,
	error,
) {
	store := c.storeIDOf(p.fsid)
	if expected != "" && store != expected {
		return unpinned, "", storeElsewhere{found: store, expected: expected, why: "the operation expects"}
	}

	if err := c.ownStore(store); err != nil {
		return unpinned, "", err
	}

	return pinned, store, nil
}

// ownStore holds c to store: the first store c's pins find is its own for its life, decided under one lock so two
// first pins cannot disagree, and every other is refused.
func (c *Client) ownStore(store string) error {
	c.pins.mu.Lock()
	defer c.pins.mu.Unlock()

	if c.pins.own == "" {
		c.pins.own = store
	}

	if c.pins.own != store {
		why := "this client's operations are, until it is started again, in"
		if c.cfg.FSID != "" {
			why = "node.ceph.fsid declares"
		}

		return storeElsewhere{found: store, expected: c.pins.own, why: why}
	}

	return nil
}

// boundStore is the store ctx binds c's operations to, "" where it binds none.
func (c *Client) boundStore(ctx context.Context) string {
	if p := pinOf(ctx, c); p != nil {
		return c.storeIDOf(p.fsid)
	}

	return ""
}

// pinOperation is ctx bound to one cluster for one of c's own operations that removes or discards something,
// whose steps (what it reads, then what it removes) must all be answered by the cluster it began on, c's own store
// (#2369); a context its caller pinned already is kept, held to it.
func (c *Client) pinOperation(ctx context.Context) (context.Context, error) {
	ctx, _, err := c.PinStore(ctx, "")

	return ctx, err
}

// storeIDOf is StoreID's answer for the cluster fsid names.
func (c *Client) storeIDOf(fsid string) string {
	return "ceph:" + fsid + "/" + c.cfg.CachePool
}

// errPinUnread is a pin whose monitor map could not be read, so that nothing its operation asks was asked: never read
// as the answer of a command that did not run, whatever the reading's own status and words (exitedWith,
// isNoSuchFile).
var errPinUnread = errors.New("ceph: read the monitor map to bind the operation to one cluster")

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

// bindDeclared is ctx bound to the cluster c's configuration declares (node.ceph.fsid, #2398) for a command whose
// operation bound it to none, so no command of a client that declares its cluster reaches another. Unbound still:
// what asks which cluster is there (`fsid`, `mon dump`, which a pin is taken by), and what asks and changes only
// this host's kernel (`device list` and `device unmap`), which must work while no cluster answers.
func (c *Client) bindDeclared(ctx context.Context, args []string) (context.Context, error) {
	if c.cfg.FSID == "" || pinOf(ctx, c) != nil || needsNoCluster(args[min(len(c.identity()), len(args)):]) {
		return ctx, nil
	}

	return c.pinOperation(ctx)
}

// needsNoCluster says whether command, an invocation's arguments after its client's identity, asks which cluster is
// there or is this host's kernel's alone.
func needsNoCluster(command []string) bool {
	if len(command) >= 2 && command[0] == "--format" {
		command = command[2:]
	}

	return slices.Equal(command, []string{"fsid"}) || slices.Equal(command, []string{"mon", "dump"}) ||
		(len(command) >= 2 && command[0] == "device" && (command[1] == "list" || command[1] == "unmap"))
}

// exec runs one ceph or rbd command of ctx's operation: the one place every one of c's commands is started. A
// command that fails under a pin drops the client's reused monitor maps, which may be why (dropOnFailure).
func (c *Client) exec(ctx context.Context, bin string, args []string) ([]byte, error) {
	ctx, err := c.bindDeclared(ctx, args)
	if err != nil {
		return nil, err
	}

	args, err = c.pinnedArgs(ctx, args)
	if err != nil {
		return nil, err
	}

	out, err := c.run(ctx, bin, args)
	c.dropOnFailure(ctx, err)

	return out, err
}

// dropOnFailure drops c's reused monitor maps once a command under c's pin failed, unless its failure is the
// pinned cluster's own answer that what it named does not exist: exit status 2 with ENOENT's words, which a
// monitor or an OSD of that cluster, reached and admitting the client, gives, while a keyring the client cannot
// find is exit status 13 (both measured on Ceph 20.2.0, 2026-12-21). A cache's miss, asked at most jobs' start,
// keeps the map it proved.
func (c *Client) dropOnFailure(ctx context.Context, err error) {
	if err == nil || pinOf(ctx, c) == nil {
		return
	}

	if clusterMiss := exitedWith(err, enoent) && isNoSuchFile(err); !clusterMiss {
		c.pins.drop()
	}
}

// execStream is exec for a command whose input and output are streams.
func (c *Client) execStream(ctx context.Context, bin string, args []string, in io.Reader, out io.Writer) error {
	ctx, err := c.bindDeclared(ctx, args)
	if err != nil {
		return err
	}

	args, err = c.pinnedArgs(ctx, args)
	if err != nil {
		return err
	}

	err = c.stream(ctx, bin, args, in, out)
	c.dropOnFailure(ctx, err)

	return err
}

// fakeMonMapFSID is the cluster a test runner's operations are pinned to (fakeMonMap).
const fakeMonMapFSID = "00000000-0000-4000-8000-000000000000"

// fakeMappedFrom is a test runner's host: with no kernel table of its own (withSysfs), every device it lists is mapped
// from fakeMonMapFSID's cluster; anything else is read as it is.
func (c *Client) fakeMappedFrom(path string) ([]byte, error) {
	if c.sysfs == "" && filepath.Base(path) == "cluster_fsid" {
		return []byte(fakeMonMapFSID + "\n"), nil
	}

	return os.ReadFile(path)
}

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

// oneMember refuses out unless it is one JSON object naming member once, and in no other case: Go's decoder takes
// either of two and any case, so an answer naming it twice could be read as whichever it holds.
func oneMember(out []byte, member string) error {
	dec := json.NewDecoder(bytes.NewReader(out))

	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("it is not one JSON object")
	}

	seen := 0

	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return errors.New("a member's name could not be read")
		}

		key, ok := tok.(string)
		if !ok {
			return errors.New("a member's name is not a string")
		}

		if strings.EqualFold(key, member) {
			if key != member {
				return fmt.Errorf("it names %s as %s", member, key)
			}

			seen++
		}

		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return fmt.Errorf("its %s could not be read", key)
		}
	}

	if seen != 1 {
		return fmt.Errorf("it names its %s %d times", member, seen)
	}

	return nil
}
