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
	// Since is when the record became whole: every start from then on is in it, so an image it
	// does not name was not started by this node since, and before then nothing is known.
	Since  time.Time            `json:"since"`
	Starts map[string]time.Time `json:"starts"`
}

// imageStarts is the record's file and its one writer.
type imageStarts struct {
	mu   sync.Mutex
	path string
}

// note records a start of image now, and answers how long since the last one, in words: a
// duration, none for an image not started since the record began, which it answers beside it, or
// unknown. A record that is there and cannot be used says unknown, and one that does not parse is
// begun again.
func (s *imageStarts) note(image string, now func() time.Time) (string, time.Time, error) {
	if s == nil {
		return notKnown, time.Time{}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	at := now().UTC()
	rec := imageStartsRecord{Schema: imageStartsSchema, Since: at, Starts: map[string]time.Time{}}
	since := noneBefore

	data, err := regularfile.ReadFile(s.path, maxImageStartsFile, regularfile.Options{NoFollow: true})

	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return notKnown, time.Time{}, fmt.Errorf("read when browser images last started: %w", err)
	default:
		var held imageStartsRecord
		if json.Unmarshal(data, &held) != nil || held.Schema != imageStartsSchema || held.Starts == nil ||
			held.Since.IsZero() {
			since = notKnown

			break
		}

		rec = held

		if last, ok := rec.Starts[image]; ok {
			// A CLOCK SET BACK SINCE cannot say how long it was.
			since = notKnown
			if ago := at.Sub(last); ago >= 0 {
				since = ago.Round(time.Second).String()
			}
		}
	}

	rec.Starts[image] = at
	rec.prune()

	if err := s.write(rec); err != nil {
		return since, rec.Since, err
	}

	return since, rec.Since, nil
}

// prune holds the record to maxImageStarts. WHAT IT FORGETS MOVES WHEN IT BEGAN, so an image it no
// longer names is never said to have had no start in the time it speaks for.
func (rec *imageStartsRecord) prune() {
	for len(rec.Starts) > maxImageStarts {
		oldest := ""

		for image, at := range rec.Starts {
			if oldest == "" || at.Before(rec.Starts[oldest]) {
				oldest = image
			}
		}

		if at := rec.Starts[oldest]; at.After(rec.Since) {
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
	// ready is up to the backend's launch: the host's checks and its power restored.
	ready time.Duration
	// launch is the backend's launch, and backend its own steps, where it says them.
	launch  time.Duration
	backend []provider.LaunchStep
	// listening is until the guest's engine answered, engine its start, and passkeys the question
	// asked of it once a golden.
	listening, engine, passkeys time.Duration
	// resumed is a start asked again, which found what an earlier attempt made: its launch is not
	// a whole one's.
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
		kept = t.keptSince.Format(time.RFC3339)
	}

	node := make([]any, 0, len(t.backend)+5)
	node = append(node, slog.Int64("ready_ms", t.ready.Milliseconds()), slog.Int64("launch_ms", t.launch.Milliseconds()))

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
