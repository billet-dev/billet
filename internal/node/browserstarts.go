package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/regularfile"
)

// HOW A BROWSER SESSION'S START SPENT ITS TIME, in one line of the node's log a start: the node's
// own steps, the guest engine's (its word), how long since this node last started its image, and
// how long its host has been up. It decides nothing, and nothing of it fails a start.

// WithBrowserImageStarts keeps when this node last started each browser image in the file at path.
// Without it a start's line says it does not know.
func WithBrowserImageStarts(path string) Option {
	return func(r *Runner) { r.imageStarts = &imageStarts{path: path} }
}

// The words a start's line says for what it has no number for: a first start, and could-not-tell.
const (
	noneBefore = "none"
	notKnown   = "unknown"
)

const (
	// imageStartsSchema is the record's schema.
	imageStartsSchema = 1
	// maxImageStarts bounds the images the record names; the one started longest ago goes first.
	maxImageStarts = 256
	// maxImageStartsFile bounds a read of it.
	maxImageStartsFile = 1 << 20
)

// imageStartsRecord is when this node last started each browser image.
type imageStartsRecord struct {
	Schema int `json:"schema"`
	// Since is when the record became whole: every start after it is in it, so an image it
	// does not name was not started by this node after it, and of a start at it or before nothing
	// is known.
	Since  time.Time             `json:"since"`
	Starts map[string]imageStart `json:"starts"`
}

// imageStart is an image's last start: when, for which compute, and when the one before it was,
// zero for none, so a start asked again is measured from the same one.
type imageStart struct {
	At      time.Time `json:"at"`
	Compute string    `json:"compute"`
	Before  time.Time `json:"before,omitzero"`
}

// imageStarts is the record's file and its one writer.
type imageStarts struct {
	mu   sync.Mutex
	path string
	// lost is the last start that could not be kept, zero for none: the record begins again there
	// once it can be written. THE PROCESS ALONE KNOWS IT, so a node that ends before then forgets
	// that start, and its record says no more of it.
	lost time.Time
}

// lose has the record begin again at at, or at a later start lost already.
func (s *imageStarts) lose(at time.Time) {
	if at.After(s.lost) {
		s.lost = at
	}
}

// note records that compute asks a start of image now, before its backend is asked, so a launch that
// fails after it loaded the image is counted; and answers how long since the start before it, in
// words: a duration, none for an image not started since the record began, which it answers beside
// it, or unknown. A record that is there and cannot be used says unknown, and one that does not
// parse is begun again.
//
// A START ASKED AGAIN IS MEASURED FROM WHAT ITS FIRST WAS, never from itself; and one whose guest
// already runs (running) loads nothing, so it moves nothing and answers only what its first did.
func (s *imageStarts) note(image, compute string, running bool, now func() time.Time) (string, time.Time, error) {
	if s == nil {
		return notKnown, time.Time{}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	at := now().UTC()

	rec, whole, err := s.read(at)
	if err != nil {
		s.lose(at)

		return notKnown, time.Time{}, err
	}

	// WHAT IT HELD SAYS NOTHING OF A START LOST SINCE, an image's own last among them.
	if !s.lost.IsZero() {
		rec = imageStartsRecord{Schema: imageStartsSchema, Since: s.lost, Starts: map[string]imageStart{}}
	}

	last, started := rec.Starts[image]
	again := started && last.Compute == compute

	if running {
		if !again {
			return notKnown, rec.Since, nil
		}

		return ago(last.Before, last.At), rec.Since, nil
	}

	start := imageStart{At: at, Compute: compute}

	switch {
	case again:
		start.Before = last.Before
	case started:
		start.Before = last.At
	}

	since := ago(start.Before, at)
	if !whole {
		since = notKnown
	}

	rec.Starts[image] = start
	rec.prune(image)

	if err := s.write(rec); err != nil {
		s.lose(at)

		return since, rec.Since, err
	}

	s.lost = time.Time{}

	return since, rec.Since, nil
}

// ago is how long before at the start before it was, in words: none for no start, and unknown where
// a clock set back since cannot say.
func ago(before, at time.Time) string {
	switch {
	case before.IsZero():
		return noneBefore
	case at.Before(before):
		return notKnown
	default:
		return at.Sub(before).Round(time.Second).String()
	}
}

// read is the record held, or one begun at now where none is, and whether nothing before it was
// lost: false for one that did not parse, which is begun again.
func (s *imageStarts) read(now time.Time) (imageStartsRecord, bool, error) {
	fresh := imageStartsRecord{Schema: imageStartsSchema, Since: now, Starts: map[string]imageStart{}}

	data, err := regularfile.ReadFile(s.path, maxImageStartsFile, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return fresh, true, nil
	}

	if err != nil {
		return imageStartsRecord{}, false, fmt.Errorf("read when browser images last started: %w", err)
	}

	var held imageStartsRecord
	if json.Unmarshal(data, &held) == nil && held.Schema == imageStartsSchema && held.Starts != nil &&
		!held.Since.IsZero() {
		return held, true, nil
	}

	return fresh, false, nil
}

// prune holds the record to maxImageStarts, never forgetting noted. WHAT IT FORGETS MOVES WHEN IT
// BEGAN, so an image it no longer names is never said to have had no start in the time it speaks for.
func (rec *imageStartsRecord) prune(noted string) {
	for len(rec.Starts) > maxImageStarts {
		oldest := ""

		for image, start := range rec.Starts {
			if image != noted && (oldest == "" || start.At.Before(rec.Starts[oldest].At)) {
				oldest = image
			}
		}

		if at := rec.Starts[oldest].At; at.After(rec.Since) {
			rec.Since = at
		}

		delete(rec.Starts, oldest)
	}
}

func (s *imageStarts) write(rec imageStartsRecord) error {
	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode when browser images last started: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(filepath.Dir(s.path), filepath.Base(s.path), 0o600,
		func(w io.Writer) error {
			_, err := w.Write(append(body, '\n'))

			return err
		}); err != nil {
		return fmt.Errorf("record when browser images last started: %w", err)
	}

	return nil
}

// uptimePath is how long the host has been up, as its kernel says.
const uptimePath = "/proc/uptime"

// hostUptime reads path as the kernel writes it, in words: a duration, or unknown, as on every host
// but Linux.
func hostUptime(path string) string {
	// A PLAIN OPEN: the kernel's own file, which regularfile refuses as no ordinary filesystem's.
	data, err := os.ReadFile(path)
	if err != nil {
		return notKnown
	}

	up, _, _ := strings.Cut(string(data), " ")

	seconds, err := strconv.ParseFloat(up, 64)
	if err != nil || !(seconds >= 0 && seconds < 1e10) {
		return notKnown
	}

	return (time.Duration(seconds) * time.Second).String()
}

// startTimes is what one browser session's start spent, step by step on the node.
type startTimes struct {
	began time.Time
	// profile is reading and verifying the profile the start restores, and ready from there to the
	// backend's launch: the host's checks, the image's start noted, its power restored.
	profile, ready time.Duration
	// launch is the backend's launch, and backend its own steps, where it says them.
	launch  time.Duration
	backend []provider.LaunchStep
	// listening is until the guest's engine answered, engine its start, and passkeys the question
	// asked of it once a golden.
	listening, engine, passkeys time.Duration
	// resumed is a start whose backend answered the guest an earlier one made, still running: its
	// launch is not a whole one's.
	resumed bool
	// lastStarted is how long since this node last started the image, in words, and keptSince
	// when the record that says so began.
	lastStarted string
	keptSince   time.Time
}

// startStepsBound bounds the node's question of how a session's engine started.
const startStepsBound = 5 * time.Second

// logStart writes session's start as one line. The engine is asked its steps last, after everything
// the line times, and an engine that cannot say them is said so; a session is never failed for it.
func (r *Runner) logStart(ctx context.Context, host provider.BrowserHost, name, session, golden, launch string,
	t *startTimes,
) {
	total := time.Since(t.began)

	ctx, cancel := context.WithTimeout(ctx, startStepsBound)
	defer cancel()

	steps, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.StartSteps, error) {
		return guestbrowser.StepsOf(ctx, conn, launch)
	})

	var guest slog.Attr

	switch {
	case errors.Is(err, guestbrowser.ErrEngineTooOld):
		guest = slog.String("guest", "engine_too_old")
	case err != nil:
		guest = slog.String("guest", notKnown)
	default:
		guest = guestStepsAttr(steps)
	}

	kept := notKnown
	if !t.keptSince.IsZero() {
		kept = t.keptSince.Format(time.RFC3339Nano)
	}

	node := make([]any, 0, len(t.backend)+6)
	node = append(node, slog.Int64("profile_ms", t.profile.Milliseconds()),
		slog.Int64("ready_ms", t.ready.Milliseconds()), slog.Int64("launch_ms", t.launch.Milliseconds()))

	for _, s := range t.backend {
		node = append(node, slog.Int64("launch_"+s.Name+"_ms", s.Took.Milliseconds()))
	}

	node = append(node, slog.Int64("listening_ms", t.listening.Milliseconds()),
		slog.Int64("engine_ms", t.engine.Milliseconds()), slog.Int64("passkeys_ms", t.passkeys.Milliseconds()))

	r.log.Info("a browser session's start", slog.String("session", session), slog.String("golden", golden),
		slog.Int64("total_ms", total.Milliseconds()), slog.Bool("resumed", t.resumed),
		slog.String("image_last_started", t.lastStarted), slog.String("image_starts_kept_since", kept),
		slog.String("host_up", hostUptime(uptimePath)), slog.Group("node", node...), guest)
}

// guestStepsAttr is the engine's steps as the line says them, a counter the guest could not read said
// so.
func guestStepsAttr(steps guestbrowser.StartSteps) slog.Attr {
	counter := func(n *int64) any {
		if n == nil {
			return notKnown
		}

		return *n
	}

	var guest []any

	steps.Each(func(name string, s guestbrowser.StartStep) {
		guest = append(guest, slog.Group(name, "ms", s.Millis, "major_faults", counter(s.MajorFaults), "read_kib",
			counter(s.ReadKiB)))
	})

	return slog.Group("guest", guest...)
}
