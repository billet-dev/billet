package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/server"
)

func TestTheClosedSessionsAreReadBackAsWritten(t *testing.T) {
	t.Parallel()

	s := sessionsClosed{dir: t.TempDir()}

	if got, err := s.LastClosed(); err != nil || len(got) != 0 {
		t.Fatalf("with no record: %v, %v, want none", got, err)
	}

	at := time.Date(2026, 12, 26, 20, 0, 0, 123, time.UTC)
	want := server.ClosedSession{Tier: "billet-4vcpu", ScaleSetID: 212, ClosedAt: at, Owed: true, Runner: "lease"}

	// OVER ANOTHER, since a stop replaces the record of the one before it.
	for _, c := range []server.ClosedSession{{Tier: "older", ScaleSetID: 1, ClosedAt: at}, want} {
		if err := s.SaveClosed([]server.ClosedSession{c}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.LastClosed()
	if err != nil || len(got) != 1 || got[0].Tier != want.Tier || got[0].ScaleSetID != want.ScaleSetID ||
		!got[0].ClosedAt.Equal(at) || !got[0].Owed || got[0].Runner != want.Runner {
		t.Errorf("read back %v, %v, want %v", got, err, want)
	}
}

// A RECORD THAT CANNOT BE BELIEVED IS AN ERROR, never a short gap and never "none".
func TestAClosedSessionsRecordOfAnotherShapeIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"another schema": `{"schema":2,"sessions":[]}`,
		"unknown field":  `{"schema":1,"sessions":[],"more":1}`,
		"cut short":      `{"schema":1,"sess`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, sessionsClosedName), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			if got, err := (sessionsClosed{dir: dir}).LastClosed(); err == nil {
				t.Errorf("read %v, want a refusal", got)
			}
		})
	}
}
