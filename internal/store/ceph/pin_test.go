package ceph

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	pinFSIDA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	pinFSIDB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	pinMonsA = "[v2:10.0.0.1:3300,v1:10.0.0.1:6789],[v2:10.0.0.2:3300,v1:10.0.0.2:6789]"
	pinMonsB = "[v2:10.0.1.1:3300,v1:10.0.1.1:6789]"
)

// twoClusters is a host whose configuration names one of two clusters, live, and which answers a command given
// -m from the cluster those monitors are, as Ceph does (measured on 20.2.0, 2026-12-21).
type twoClusters struct {
	mu    sync.Mutex
	live  string
	calls [][]string
	// moved is each cluster whose monitors moved (moveMonitors).
	moved map[string]bool
}

// pinMonsAMoved is A's monitors once they moved.
const pinMonsAMoved = "[v2:10.0.0.9:3300,v1:10.0.0.9:6789]"

func (h *twoClusters) answering(args []string) string {
	if i := slices.Index(args, "-m"); i >= 0 && i+1 < len(args) {
		switch args[i+1] {
		case pinMonsA:
			if h.moved["A"] {
				return "nowhere"
			}

			return "A"
		case pinMonsAMoved:
			return "A"
		case pinMonsB:
			return "B"
		default:
			return "nowhere"
		}
	}

	return h.live
}

func (h *twoClusters) run(_ context.Context, _ string, args []string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.calls = append(h.calls, slices.Clone(args))

	cluster := h.answering(args)

	switch {
	case slices.Contains(args, "mon") && slices.Contains(args, "dump"):
		fsid, mons := pinFSIDA, `[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"},`+
			`{"type":"v1","addr":"10.0.0.1:6789"}]}},{"name":"b","public_addrs":{"addrvec":[{"type":"v2",`+
			`"addr":"10.0.0.2:3300"},{"type":"v1","addr":"10.0.0.2:6789"}]}}]`
		if cluster == "A" && h.moved["A"] {
			mons = `[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.9:3300"},` +
				`{"type":"v1","addr":"10.0.0.9:6789"}]}}]`
		}
		if cluster == "B" {
			fsid, mons = pinFSIDB, `[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.1.1:3300"},`+
				`{"type":"v1","addr":"10.0.1.1:6789"}]}}]`
		}

		return fmt.Appendf(nil, `{"fsid":%q,"mons":%s}`, fsid, mons), nil
	case slices.Contains(args, "fsid"):
		if cluster == "B" {
			return []byte(pinFSIDB + "\n"), nil
		}

		return []byte(pinFSIDA + "\n"), nil
	case slices.Contains(args, "device") && (slices.Contains(args, "list") || slices.Contains(args, "unmap")):
		// THE HOST'S KERNEL'S, whichever cluster answers, and never sent one's monitors.
		if slices.Contains(args, "-m") {
			return nil, fmt.Errorf("a device command was sent monitors: %v", args)
		}

		return []byte("[]"), nil
	case slices.Contains(args, "ls"):
		if cluster == "nowhere" {
			return nil, errors.New("rbd: connect to the cluster timed out")
		}

		return fmt.Appendf(nil, `["image-of-%s"]`, cluster), nil
	}

	return nil, fmt.Errorf("unexpected %v", args)
}

// moveMonitors moves cluster's monitors to new addresses, which its monitor map answers from now on, and which
// a command sent the old ones reaches nothing of.
func (h *twoClusters) moveMonitors(cluster string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.moved == nil {
		h.moved = map[string]bool{}
	}

	h.moved[cluster] = true
}

func (h *twoClusters) moveTo(cluster string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.live = cluster
}

func pinClient(t *testing.T, h *twoClusters) *Client {
	t.Helper()

	return pinClientDeclaring(t, h, "")
}

// pinClientDeclaring is pinClient whose configuration declares its cluster (node.ceph.fsid, #2398), or none.
func pinClientDeclaring(t *testing.T, h *twoClusters, fsid string) *Client {
	t.Helper()

	cfg := valid()
	cfg.FSID = fsid

	c, err := New(cfg, WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph"), withRunner(h.run), withMonMap(nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// AN OPERATION PINNED TO ONE CLUSTER IS ANSWERED BY IT ALONE, HOWEVER ITS HOST'S CONFIGURATION MOVES WHILE IT RUNS
// (#2369): its store is the one its monitor map named, read without asking again, and every command it runs is
// sent that map's monitors; an operation not pinned follows the configuration, as before.
func TestAPinnedOperationIsAnsweredByItsClusterAlone(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	h := &twoClusters{live: "A"}
	c := pinClient(t, h)

	pinned, store, err := c.PinStore(ctx, "")
	if err != nil || store != c.storeIDOf(pinFSIDA) {
		t.Fatalf("PinStore = %q, %v; want cluster A's store", store, err)
	}

	// THE CONFIGURATION POINTED AT B.
	h.moveTo("B")

	h.mu.Lock()
	asked := len(h.calls)
	h.mu.Unlock()

	if got, err := c.StoreID(pinned); err != nil || got != c.storeIDOf(pinFSIDA) {
		t.Errorf("the pinned operation's store is %q (%v), want A's", got, err)
	}

	h.mu.Lock()
	if len(h.calls) != asked {
		t.Errorf("the pinned operation's store was asked of the cluster %d times, want its pin's, asking nothing",
			len(h.calls)-asked)
	}
	h.mu.Unlock()

	if n, err := c.list(pinned, "billet-cache"); err != nil || n != 1 {
		t.Fatalf("list: %d, %v", n, err)
	}

	h.mu.Lock()
	last := h.calls[len(h.calls)-1]
	h.mu.Unlock()

	if h.answering(last) != "A" || last[0] != "-m" || last[1] != pinMonsA {
		t.Errorf("the pinned operation's listing ran %v, want it sent A's monitors first", last)
	}

	// AN OPERATION NOT PINNED ASKS THE CONFIGURATION, WHICH NAMES ANOTHER STORE THAN THE CLIENT'S OWN NOW.
	if got, err := c.StoreID(ctx); !errors.Is(err, ErrStoreElsewhere) {
		t.Errorf("an operation not pinned reads store %q (%v), want B's refused as another store", got, err)
	}

	// A CONTEXT PINNED ALREADY ASKS NOTHING AGAIN.
	h.mu.Lock()
	before := len(h.calls)
	h.mu.Unlock()

	again, store, err := c.PinStore(pinned, "")
	if err != nil || store != c.storeIDOf(pinFSIDA) || again != pinned {
		t.Errorf("pinning a pinned context answered %q (%v), want A's, the same context", store, err)
	}

	h.mu.Lock()
	after := len(h.calls)
	h.mu.Unlock()

	if after != before {
		t.Errorf("pinning a pinned context asked %d more commands, want none", after-before)
	}
}

// A PINNED OPERATION RUNS NO COMMAND NOT BUILT FROM ITS CLIENT'S IDENTITY (#2369): its pin overrides only those
// arguments, so anything else is refused, never run.
func TestAPinnedOperationRefusesACommandNotBuiltFromItsIdentity(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "A"}
	c := pinClient(t, h)

	pinned, _, err := c.PinStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	before := len(h.calls)
	h.mu.Unlock()

	if _, err := c.exec(pinned, c.bin, []string{"--id", "someone", "ls"}); !errors.Is(err, errUnboundCommand) {
		t.Errorf("a command not built from the identity answered %v, want it refused", err)
	}

	h.mu.Lock()
	after := len(h.calls)
	h.mu.Unlock()

	if after != before {
		t.Error("a refused command was run")
	}
}

// AN OPERATION THAT REMOVES SOMETHING IS PINNED FROM ITS FIRST COMMAND (#2369): every command a discard runs is
// sent its cluster's monitors.
func TestADiscardIsPinnedFromItsFirstCommand(t *testing.T) {
	t.Parallel()

	f := newCloneFake()

	if err := cloneClient(t, f).DiscardRoot(t.Context(), "billet-abc"); err != nil {
		t.Fatalf("DiscardRoot: %v", err)
	}

	if len(f.calls) == 0 {
		t.Fatal("the discard ran nothing")
	}

	for _, call := range f.calls {
		if len(call) < 2 || call[0] != "-m" || !strings.Contains(call[1], "127.0.0.1:3300") {
			t.Errorf("the discard ran %v, not sent its pinned cluster's monitors", call)
		}
	}
}

// A MONITOR MAP IS PINNED ONLY WHOLE (#2369): its fsid, and every monitor's every address, each a msgr1 or msgr2
// address and port, as -m takes them; anything else is no pin.
func TestAMonitorMapIsPinnedOnlyWhole(t *testing.T) {
	t.Parallel()

	got, err := pinFrom(nil, []byte(`{"fsid":"`+pinFSIDA+`","mons":[{"name":"a","public_addrs":{"addrvec":[`+
		`{"type":"v2","addr":"10.0.0.1:3300"},{"type":"v1","addr":"10.0.0.1:6789"}]}},{"name":"b","public_addrs":`+
		`{"addrvec":[{"type":"v2","addr":"10.0.0.2:3300"},{"type":"v1","addr":"10.0.0.2:6789"}]}}]}`))
	if err != nil || got.fsid != pinFSIDA || got.mons != pinMonsA {
		t.Fatalf("pinFrom = %+v, %v; want A's fsid and monitors", got, err)
	}

	v6, err := pinFrom(nil, []byte(`{"fsid":"`+pinFSIDA+`","mons":[{"name":"a","public_addrs":{"addrvec":[`+
		`{"type":"v2","addr":"[2001:db8::1]:3300"}]}}]}`))
	if err != nil || v6.mons != "[v2:[2001:db8::1]:3300]" {
		t.Errorf("an IPv6 monitor pinned %+v, %v", v6, err)
	}

	for name, out := range map[string]string{
		"not json":            `fsid`,
		"no fsid":             `{"mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}]}`,
		"no monitor":          `{"fsid":"` + pinFSIDA + `","mons":[]}`,
		"a monitor with none": `{"fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[]}}]}`,
		"a name, no address":  `{"fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"mon-a:3300"}]}}]}`,
		"another protocol":    `{"fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v3","addr":"10.0.0.1:3300"}]}}]}`,
		"a word in the addr":  `{"fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300,v1:9.9.9.9:6789"}]}}]}`,
		"the fsid twice":      `{"fsid":"` + pinFSIDB + `","fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}]}`,
		"the fsid in a case":  `{"FSID":"` + pinFSIDB + `","fsid":"` + pinFSIDA + `","mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}]}`,
		"the mons twice":      `{"fsid":"` + pinFSIDA + `","mons":[],"mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}]}`,
		"the mons in a case":  `{"fsid":"` + pinFSIDA + `","Mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}],"mons":[{"name":"a","public_addrs":{"addrvec":[{"type":"v2","addr":"10.0.0.1:3300"}]}}]}`,
	} {
		if p, err := pinFrom(nil, []byte(out)); err == nil {
			t.Errorf("%s: pinned %+v", name, p)
		}
	}
}

// A PIN IS ITS CLIENT'S ALONE (#2369): another client's commands under the same context reach whatever its own
// configuration names, never the first client's pinned monitors.
func TestAPinIsItsClientsAlone(t *testing.T) {
	t.Parallel()

	first, second := &twoClusters{live: "A"}, &twoClusters{live: "B"}

	pinned, _, err := pinClient(t, first).PinStore(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}

	other := pinClient(t, second)

	if got, err := other.StoreID(pinned); err != nil || got != other.storeIDOf(pinFSIDB) {
		t.Errorf("another client under the first's pin reads store %q (%v), want its own cluster's", got, err)
	}

	second.mu.Lock()
	defer second.mu.Unlock()

	for _, call := range second.calls {
		if slices.Contains(call, "-m") {
			t.Errorf("another client ran %v, sent the first client's pinned monitors", call)
		}
	}
}

// A PIN TO A STORE AN OPERATION DOES NOT EXPECT IS REFUSED, NEVER ADOPTED (#2369): its context comes back unbound,
// and a later pin expecting the store it is asks again.
func TestAPinOfAnotherStoreIsRefused(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "B"}
	c := pinClient(t, h)

	ctx := t.Context()

	got, store, err := c.PinStore(ctx, c.storeIDOf(pinFSIDA))
	if !errors.Is(err, ErrStoreElsewhere) || store != "" || pinOf(got, c) != nil {
		t.Fatalf("a pin of B expecting A answered %q, bound %t, %v; want it refused, unbound", store,
			pinOf(got, c) != nil, err)
	}

	if _, store, err := c.PinStore(ctx, c.storeIDOf(pinFSIDB)); err != nil || store != c.storeIDOf(pinFSIDB) {
		t.Errorf("a pin expecting B answered %q, %v; want B", store, err)
	}
}

// dumpsOf counts the monitor maps h was asked for.
func dumpsOf(h *twoClusters) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	n := 0

	for _, call := range h.calls {
		if slices.Contains(call, "dump") {
			n++
		}
	}

	return n
}

// A CLIENT ACTS ON ONE STORE FOR ITS LIFE (#2369): the first its pins find, whatever each expects and whether it
// read a map or inherited one, so what a long-lived client made, marked or holds in one store is never acted on in
// another. Its map is reused within pinReuse, an anonymous pin's too, since each is compared with that store; once
// the configuration moves every pin is refused, a retry and a pin carried in from elsewhere among them, until it
// moves back or the process starts again.
func TestAClientActsOnOneStoreForItsLife(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "A"}
	c := pinClient(t, h)
	ctx := t.Context()
	storeA, storeB := c.storeIDOf(pinFSIDA), c.storeIDOf(pinFSIDB)

	for _, expected := range []string{"", "", storeA} {
		if _, store, err := c.PinStore(ctx, expected); err != nil || store != storeA {
			t.Fatalf("a pin expecting %q answered %q, %v; want A", expected, store, err)
		}
	}

	if dumpsOf(h) != 1 {
		t.Fatalf("three pins of the client's store read the monitor map %d times, want once, then reused", dumpsOf(h))
	}

	// ANOTHER CLIENT'S PIN OF B, CARRIED IN.
	other := pinClient(t, &twoClusters{live: "B"})

	carried, _, err := other.PinStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	h.moveTo("B")
	c.pins.drop()

	b := pinOf(carried, other)
	inherited := withPin(ctx, &pinned{owner: c, fsid: b.fsid, mons: b.mons})

	for name, try := range map[string]func() error{
		"an anonymous pin":    func() error { _, _, err := c.PinStore(ctx, ""); return err },
		"a pin of B":          func() error { _, _, err := c.PinStore(ctx, storeB); return err },
		"an operation's":      func() error { _, err := c.pinOperation(ctx); return err },
		"a pin carried in":    func() error { _, _, err := c.PinStore(inherited, ""); return err },
		"its store's id read": func() error { _, err := c.StoreID(ctx); return err },
	} {
		if err := try(); !errors.Is(err, ErrStoreElsewhere) {
			t.Errorf("%s after the configuration moved to B answered %v, want it refused", name, err)
		}
	}

	h.moveTo("A")

	if _, store, err := c.PinStore(ctx, ""); err != nil || store != storeA {
		t.Errorf("a pin once the configuration is back on A answered %q, %v; want A", store, err)
	}
}

// A MONITOR MAP IS DROPPED ON A COMMAND THAT FAILS UNDER IT (#2369), and the next pin reads it again.
func TestAMonitorMapIsDroppedOnAFailure(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "A"}
	c := pinClient(t, h)
	ctx := t.Context()

	pinned, _, err := c.PinStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.exec(pinned, c.bin, append(c.identity(), "unknown")); err == nil {
		t.Fatal("the fake answered a command it does not know")
	}

	if _, _, err := c.PinStore(ctx, ""); err != nil || dumpsOf(h) != 2 {
		t.Errorf("after a command failed under a pin, the next pin read the monitor map %d times in all (%v), want "+
			"afresh", dumpsOf(h), err)
	}
}

// A CLUSTER'S OWN "NO SUCH ENTRY" KEEPS THE MONITOR MAP IT PROVED, AND ANY OTHER FAILURE DROPS IT (#2369): a cache's
// miss at a job's start costs the next job no `mon dump`, and a failure that may be the map's own, or the client's
// (ENOENT's words for a keyring, without its exit status), is never reused.
func TestAMissKeepsTheMonitorMapAndAnyOtherFailureDropsIt(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "A"}
	c := pinClient(t, h)
	store := c.storeIDOf(pinFSIDA)

	pinned, _, err := c.PinStore(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		err  error
		kept bool
	}{
		{"a miss", cacheExitError{code: 2, message: "rbd: failed to get metadata: (2) No such file or directory"}, true},
		{"a refusal", cacheExitError{code: 13, message: "rbd: error connecting: (13) Permission denied"}, false},
		{"ENOENT's words without its status", cacheExitError{code: 1,
			message: "auth: unable to find a keyring: (2) No such file or directory"}, false},
	} {
		c.pins.put(store, pinOf(pinned, c), time.Now())
		c.dropOnFailure(pinned, tc.err)

		if kept := c.pins.get(store, time.Now()) != nil; kept != tc.kept {
			t.Errorf("after %s under a pin the map was kept %t, want %t", tc.name, kept, tc.kept)
		}
	}
}

// A STORE MEASURED TO BE ANOTHER SAYS SO TO A CALLER THAT CANNOT NAME ITS SENTINEL (#2369): a provider tells it from
// a store that could not be read by its StoreElsewhere, and errors.Is still finds ErrStoreElsewhere.
func TestAStoreElsewhereSaysSo(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "B"}
	c := pinClient(t, h)

	_, _, err := c.PinStore(t.Context(), c.storeIDOf(pinFSIDA))

	var said interface{ StoreElsewhere() bool }
	if !errors.Is(err, ErrStoreElsewhere) || !errors.As(err, &said) || !said.StoreElsewhere() {
		t.Errorf("a pin of B expecting A answered %v, want ErrStoreElsewhere saying StoreElsewhere", err)
	}
}

// A MAP WHOSE MONITORS MOVED FAILS ONCE, IS READ AGAIN, AND THE NEXT OPERATION SUCCEEDS (#2397): a client's own
// store's map is reused for minutes, so monitors that moved are found by the command that fails on them, which
// drops the map, and the pin after it reads the monitors where they are now, of the same store.
func TestAMapWhoseMonitorsMovedFailsOnceAndIsReadAgain(t *testing.T) {
	t.Parallel()

	h := &twoClusters{live: "A"}
	c := pinClient(t, h)
	ctx := t.Context()

	pinned, _, err := c.PinStore(ctx, "")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.list(pinned, "billet-cache"); err != nil {
		t.Fatalf("list under the first map: %v", err)
	}

	// A'S MONITORS MOVE: the reused map now reaches nothing.
	h.moveMonitors("A")

	again, _, err := c.PinStore(ctx, "")
	if err != nil || dumpsOf(h) != 1 {
		t.Fatalf("the second pin answered %v after %d reads, want the map reused", err, dumpsOf(h))
	}

	if _, err := c.list(again, "billet-cache"); err == nil {
		t.Fatal("an operation under monitors that moved succeeded")
	}

	third, store, err := c.PinStore(ctx, "")
	if err != nil || store != c.storeIDOf(pinFSIDA) || dumpsOf(h) != 2 {
		t.Fatalf("the pin after the failure answered %q, %v after %d reads, want A's store read again", store, err,
			dumpsOf(h))
	}

	if n, err := c.list(third, "billet-cache"); err != nil || n != 1 {
		t.Errorf("the operation after the map was read again listed %d, %v; want it to succeed", n, err)
	}
}

// A CLIENT'S OWN MAP IS REUSED FOR TEN MINUTES, AND NO LONGER (#2397): just before the bound it is reused, and at it
// the next pin reads the monitors again.
func TestAClientsOwnMapIsReusedForTenMinutes(t *testing.T) {
	t.Parallel()

	var pc pinCache

	p := &pinned{fsid: pinFSIDA, mons: pinMonsA}
	at := time.Date(2026, 12, 21, 6, 0, 0, 0, time.UTC)

	pc.put("ceph:a/billet-cache", p, at)

	if pc.get("ceph:a/billet-cache", at.Add(10*time.Minute-time.Second)) != p {
		t.Error("the map was not reused a second before ten minutes")
	}

	if pc.get("ceph:a/billet-cache", at.Add(10*time.Minute)) != nil {
		t.Error("the map was reused at ten minutes")
	}
}
