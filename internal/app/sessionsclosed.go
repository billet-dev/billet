package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/billet-dev/billet/internal/durablefile"
	"github.com/billet-dev/billet/internal/regularfile"
	"github.com/billet-dev/billet/internal/server"
)

const (
	sessionsClosedName   = "sessions-closed.json"
	sessionsClosedSchema = 1
	sessionsClosedLimit  = 1 << 20
)

// sessionsClosed keeps, in the identity directory, when this host's last planned stop closed
// its message sessions (#2629). A FILE AND NOT THE LEDGER: it speaks for this boot of this host, and
// a start that finds none, a controller on another host among them, takes the gap as long.
//
// DATED BY THE KERNEL'S UPTIME AND NEVER THE CLOCK, which can be set back over a long stop and make
// it look short. A host that reboots, or says no uptime, as a Mac does not, proves nothing short.
type sessionsClosed struct {
	dir    string
	uptime func() (string, time.Duration, error)
}

type sessionsClosedRecord struct {
	Schema int `json:"schema"`
	// Boot is the boot the uptimes are of, or empty where they could not be read.
	Boot     string              `json:"boot,omitempty"`
	Sessions []sessionClosedJSON `json:"sessions"`
}

type sessionClosedJSON struct {
	Tier       string `json:"tier"`
	ScaleSetID int64  `json:"scale_set_id"`
	// ClosedUptime is the host's uptime at the close, in nanoseconds.
	ClosedUptime time.Duration `json:"closed_uptime"`
	Owed         bool          `json:"owed,omitempty"`
	Runner       string        `json:"runner,omitempty"`
	Tried        bool          `json:"tried,omitempty"`
	GivenBack    []string      `json:"given_back,omitempty"`
}

// hostUptime is this boot's id and how long it has run, suspended or not.
func hostUptime() (string, time.Duration, error) {
	boot, err := thisBootID()
	if err != nil {
		return "", 0, err
	}

	raw, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return "", 0, fmt.Errorf("read this host's uptime: %w", err)
	}

	first, _, _ := strings.Cut(string(raw), " ")

	up, err := time.ParseDuration(first + "s")
	if err != nil || up <= 0 {
		return "", 0, fmt.Errorf("/proc/uptime holds no uptime: %q", first)
	}

	return boot, up, nil
}

func (s sessionsClosed) LastClosed() ([]server.ClosedSession, error) {
	path := filepath.Join(s.dir, sessionsClosedName)

	f, _, err := regularfile.Open(path, regularfile.Options{NoFollow: true})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("app: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	body, err := regularfile.ReadAllLimited(f, path, sessionsClosedLimit)
	if err != nil {
		return nil, fmt.Errorf("app: read %s: %w", path, err)
	}

	var rec sessionsClosedRecord

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(&rec); err != nil {
		return nil, fmt.Errorf("app: %s is not a record of closed sessions: %w", path, err)
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("app: %s holds more than one record of closed sessions", path)
	}

	if rec.Schema != sessionsClosedSchema {
		return nil, fmt.Errorf("app: %s is of schema %d, and this billet reads %d", path, rec.Schema,
			sessionsClosedSchema)
	}

	// READ AFTER THE RECORD, and a close not proved of this boot has no time, which is a long gap.
	boot, up, err := s.uptime()
	dated := err == nil && boot != "" && boot == rec.Boot
	now := time.Now()

	closed := make([]server.ClosedSession, 0, len(rec.Sessions))
	seen := make(map[string]bool, len(rec.Sessions))

	for _, c := range rec.Sessions {
		if seen[c.Tier] {
			return nil, fmt.Errorf("app: %s names the tier %q twice", path, c.Tier)
		}

		seen[c.Tier] = true

		last := server.ClosedSession{Tier: c.Tier, ScaleSetID: c.ScaleSetID, Owed: c.Owed, Runner: c.Runner,
			Tried: c.Tried, GivenBack: c.GivenBack}
		if dated && c.ClosedUptime > 0 && c.ClosedUptime <= up {
			last.ClosedAt = now.Add(c.ClosedUptime - up)
		}

		closed = append(closed, last)
	}

	return closed, nil
}

func (s sessionsClosed) SaveClosed(closed []server.ClosedSession) error {
	rec := sessionsClosedRecord{Schema: sessionsClosedSchema, Sessions: make([]sessionClosedJSON, 0, len(closed))}

	// SAVED WITHOUT ITS TIMES where the host says none: what the next start is owed still counts.
	boot, up, err := s.uptime()
	if err == nil {
		rec.Boot = boot
	}

	for _, c := range closed {
		entry := sessionClosedJSON{Tier: c.Tier, ScaleSetID: c.ScaleSetID, Owed: c.Owed, Runner: c.Runner,
			Tried: c.Tried, GivenBack: c.GivenBack}
		if err == nil && !c.ClosedAt.IsZero() {
			entry.ClosedUptime = up - time.Since(c.ClosedAt)
		}

		rec.Sessions = append(rec.Sessions, entry)
	}

	body, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("app: encode the closed sessions: %w", err)
	}

	if _, err := (durablefile.Installer{}).Install(s.dir, sessionsClosedName, 0o600, func(w io.Writer) error {
		_, err := w.Write(append(body, '\n'))

		return err
	}); err != nil {
		return fmt.Errorf("app: write %s in %s: %w", sessionsClosedName, s.dir, err)
	}

	return nil
}
