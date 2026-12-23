package guesthome

import (
	"context"
	"regexp"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/kmsg"
)

const (
	// watchEvery is how often the kernel's log is read.
	watchEvery = 5 * time.Second
	// watchStale is how old the last read may be for the watch to say anything.
	watchStale = 30 * time.Second
	// deniedSettles is how long after the metadata server refused a client's old session the
	// kernel may still say the client was blocklisted: 0.3 s, measured 2026-12-23.
	deniedSettles = 3 * time.Second
)

// What the kernel's CephFS client logs of its session, each measured on 2026-12-23 against a
// cluster cut off from its client (docs/reference/records/credential-homes.md), but reconnect
// success, a metadata server's restart, read in fs/ceph/mds_client.c. From Linux 6.8 it names
// its client in brackets first.
var (
	rankLine = regexp.MustCompile(`^ceph: (?:\[[^\]]*\]: )?(mds\d+) ` +
		`(caps stale|caps renewed|reconnect success|reconnect denied|session blocklisted)$`)
	backLine = regexp.MustCompile(`^ceph: (?:\[[^\]]*\]: )?auto reconnect after blocklisted$`)
	// mountLine is a new client's first session, a mount's.
	mountLine = regexp.MustCompile(`^libceph: client\d+ fsid `)
)

// Watch is what the kernel's log has said of the guest's home. The zero value has read
// nothing and says so.
type Watch struct {
	mu sync.Mutex
	// read says the log was read once, seq the last record read, and at when, by this
	// process's own clock, which a suspension does not move.
	read bool
	seq  uint64
	at   time.Time
	// lost says records went unread, so no home is said to answer until its client is replaced
	// whole or it is mounted afresh.
	lost bool
	// stale is when each metadata server's session stopped answering, by its rank; denied when
	// each refused the client's old session, until what followed is known; and back when the
	// client last came back having dropped what it held.
	stale  map[string]time.Time
	denied map[string]time.Time
	back   time.Time
}

// Observe takes in one read of the kernel's log, made at now with the guest up for up.
func (w *Watch) Observe(log kmsg.Log, now time.Time, up time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()

	// A READ THAT SAW NOTHING, OR LOST A RECORD ON ITS WAY, may have missed an outage's beginning:
	// nothing is said until a whole one, which begins at the log's oldest record again.
	if !log.Read || log.Lost {
		w.at = time.Time{}

		return
	}

	if w.stale == nil {
		w.stale, w.denied = map[string]time.Time{}, map[string]time.Time{}
	}

	// RECORDS GONE BEFORE THEY WERE READ, since the last read or, at the first, since the boot,
	// may hold the line that began an outage or ended one, or what followed a refusal, of any
	// server: what was known of each is known no longer.
	if first := w.seq + 1; (w.read && log.First > first) || (!w.read && log.First > 0) {
		w.lost = true

		clear(w.stale)
		clear(w.denied)
	}

	wall := now.Round(0)

	for _, r := range log.Records {
		if w.read && r.Seq <= w.seq {
			continue
		}

		// THE KERNEL DATES A RECORD FROM ITS BOOT, and a suspension stops that clock: a record is
		// dated once, at the first read that holds it.
		w.take(r.Message, wall.Add(min(0, time.Duration(r.Micros)*time.Microsecond-up)))
	}

	w.settle(wall)
	w.read, w.seq, w.at = true, max(w.seq, log.Last), now
}

// take is one record's message, logged at t.
func (w *Watch) take(message string, t time.Time) {
	if m := rankLine.FindStringSubmatch(message); m != nil {
		w.settle(t)

		switch rank, said := m[1], m[2]; said {
		case "caps stale":
			// AN OUTAGE SAID AFTER A REFUSAL is not one the refusal ends, and what the refusal
			// dropped is dropped.
			w.judged(rank)
			w.gone(rank, t)
		case "caps renewed", "reconnect success":
			// A SESSION AFTER A REFUSAL is a new one, what the old one held dropped.
			w.judged(rank)
			delete(w.stale, rank)
		case "reconnect denied":
			// GONE UNTIL IT IS JUDGED, whether or not its caps were said to be.
			w.gone(rank, t)
			w.denied[rank] = t
		case "session blocklisted":
			// NOT BACK YET: every operation on the home waits until the client replaces itself.
			delete(w.denied, rank)

			w.gone(rank, t)
		}

		return
	}

	switch {
	case backLine.MatchString(message):
		// THE WHOLE CLIENT REPLACED, its session with every server.
		clear(w.stale)
		clear(w.denied)

		w.back, w.lost = t, false
	case mountLine.MatchString(message):
		// A HOME MOUNTED AFRESH: whatever became of an earlier mount's client went with it, and
		// the agent that held its files with the suspension that unmounted it.
		clear(w.stale)
		clear(w.denied)

		w.back, w.lost = time.Time{}, false
	}
}

// gone is rank's server not answering since t, or since it was first said not to.
func (w *Watch) gone(rank string, t time.Time) {
	if _, already := w.stale[rank]; !already {
		w.stale[rank] = t
	}
}

// settle takes a session refused and not then blocklisted as the client back at once: a
// cluster that blocklists nobody opens it another session, what it held dropped all the same.
func (w *Watch) settle(now time.Time) {
	for rank, t := range w.denied {
		if now.Sub(t) >= deniedSettles {
			w.judged(rank)
		}
	}
}

// judged takes rank's refusal, where one waits, as the client back when it was refused.
func (w *Watch) judged(rank string) {
	t, waits := w.denied[rank]
	if !waits {
		return
	}

	delete(w.denied, rank)
	delete(w.stale, rank)

	if t.After(w.back) {
		w.back = t
	}
}

// Say is what the guest says of its home at now, its agent last started at started, zero for
// never, and whether it can tell: a home is mounted, as its caller read, and the log was read
// lately with nothing of it missed.
func (w *Watch) Say(now, started time.Time) (Record, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.read || now.Sub(w.at) > watchStale {
		return Record{}, false
	}

	var since time.Time

	for _, t := range w.stale {
		if since.IsZero() || t.Before(since) {
			since = t
		}
	}

	switch wall := now.Round(0); {
	case !since.IsZero():
		return Record{State: StateNotAnswering, At: since.UTC().Format(time.RFC3339)}, true
	case w.lost:
		// ONE SERVER'S WORD IS NOT EVERY SERVER'S: only a client replaced whole, or a home mounted
		// afresh, says a home answers once records were missed.
		return Record{}, false
	case !w.back.IsZero() && wall.Sub(w.back) < Told && !started.After(w.back):
		return Record{State: StateReconnected, At: w.back.UTC().Format(time.RFC3339)}, true
	}

	return Record{State: StateAnswering}, true
}

// Run reads the kernel's log every few seconds until ctx ends. A read that failed says
// nothing, and the watch says nothing once its last is too old.
func (w *Watch) Run(ctx context.Context) {
	w.run(ctx, readKernel)
}

func (w *Watch) run(ctx context.Context, read func() (kmsg.Log, time.Duration, error)) {
	for {
		// A FAILED READ THAT LOST RECORDS BEFORE IT FAILED is taken in as one that lost them.
		if log, up, err := read(); err == nil || log.Lost {
			w.Observe(log, time.Now(), up)
		}

		wait := time.NewTimer(watchEvery)

		select {
		case <-ctx.Done():
			wait.Stop()

			return
		case <-wait.C:
		}
	}
}
