package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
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
// its message sessions (#2629). A FILE AND NOT THE LEDGER: it speaks for this host's own clock,
// and a start that finds none, a controller on another host among them, takes the gap as long.
type sessionsClosed struct {
	dir string
}

type sessionsClosedRecord struct {
	Schema   int                 `json:"schema"`
	Sessions []sessionClosedJSON `json:"sessions"`
}

type sessionClosedJSON struct {
	Tier       string    `json:"tier"`
	ScaleSetID int64     `json:"scale_set_id"`
	ClosedAt   time.Time `json:"closed_at"`
	Owed       bool      `json:"owed,omitempty"`
	Runner     string    `json:"runner,omitempty"`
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

	if rec.Schema != sessionsClosedSchema {
		return nil, fmt.Errorf("app: %s is of schema %d, and this billet reads %d", path, rec.Schema,
			sessionsClosedSchema)
	}

	closed := make([]server.ClosedSession, 0, len(rec.Sessions))
	for _, c := range rec.Sessions {
		closed = append(closed, server.ClosedSession(c))
	}

	return closed, nil
}

func (s sessionsClosed) SaveClosed(closed []server.ClosedSession) error {
	rec := sessionsClosedRecord{Schema: sessionsClosedSchema, Sessions: make([]sessionClosedJSON, 0, len(closed))}
	for _, c := range closed {
		rec.Sessions = append(rec.Sessions, sessionClosedJSON(c))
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
