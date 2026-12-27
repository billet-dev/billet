package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/server"
)

func TestTheClosedSessionsAreReadBackAsWritten(t *testing.T) {
	t.Parallel()

	s := sessionsClosed{dir: t.TempDir(), uptime: upFor("boot", time.Hour)}

	if got, err := s.LastClosed(); err != nil || len(got) != 0 {
		t.Fatalf("with no record: %v, %v, want none", got, err)
	}

	at := time.Now().Add(-time.Minute)
	want := server.ClosedSession{Tier: "billet-4vcpu", ScaleSetID: 212, ClosedAt: at, Owed: true, Runner: "lease",
		Tried: true, GivenBack: []string{"before", "lease"}}

	// OVER ANOTHER, since a stop replaces the record of the one before it.
	for _, c := range []server.ClosedSession{{Tier: "older", ScaleSetID: 1, ClosedAt: at}, want} {
		if err := s.SaveClosed([]server.ClosedSession{c}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.LastClosed()
	if err != nil || len(got) != 1 || got[0].Tier != want.Tier || got[0].ScaleSetID != want.ScaleSetID ||
		got[0].ClosedAt.Sub(at).Abs() > 10*time.Second || !got[0].Owed || got[0].Runner != want.Runner || !got[0].Tried ||
		!slices.Equal(got[0].GivenBack, want.GivenBack) {
		t.Errorf("read back %v, %v, want %v", got, err, want)
	}
}

func upFor(boot string, up time.Duration) func() (string, time.Duration, error) {
	return func() (string, time.Duration, error) { return boot, up, nil }
}

// noUptime fails beside an answer that would do, so that only its error says not to use it.
func noUptime() (string, time.Duration, error) {
	return "one", time.Hour, errors.New("this host says none")
}

// HOW LONG AGO A SESSION CLOSED IS THE KERNEL'S WORD, which no clock set back can shorten; without
// it, of this boot at both ends, the close is kept with no time, and so proves nothing short.
func TestHowLongAgoASessionClosedIsTheKernelsWord(t *testing.T) {
	t.Parallel()

	type clock = func() (string, time.Duration, error)

	for name, c := range map[string]struct {
		wrote, reads clock
		want         time.Duration
	}{
		"six minutes on": {wrote: upFor("one", time.Hour), reads: upFor("one", time.Hour+6*time.Minute), want: 6 * time.Minute},
		"after a reboot": {wrote: upFor("one", time.Hour), reads: upFor("two", 2*time.Hour)},
		// ANOTHER HOST THAT TOOK OVER, given this one's file, whose uptime happens to look seconds on.
		"on another host":       {wrote: upFor("one", time.Hour), reads: upFor("two", time.Hour+20*time.Second)},
		"an uptime gone back":   {wrote: upFor("one", time.Hour), reads: upFor("one", time.Minute)},
		"none when it stopped":  {wrote: noUptime, reads: upFor("one", time.Hour)},
		"none when it started":  {wrote: upFor("one", time.Hour), reads: noUptime},
		"no boot named by both": {wrote: upFor("", time.Hour), reads: upFor("", time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := (sessionsClosed{dir: dir, uptime: c.wrote}).SaveClosed([]server.ClosedSession{
				{Tier: "a", ScaleSetID: 1, ClosedAt: time.Now(), Owed: true},
			}); err != nil {
				t.Fatal(err)
			}

			got, err := (sessionsClosed{dir: dir, uptime: c.reads}).LastClosed()
			if err != nil || len(got) != 1 || !got[0].Owed {
				t.Fatalf("read %v, %v, want the close and what it owes", got, err)
			}

			if c.want == 0 {
				if !got[0].ClosedAt.IsZero() {
					t.Errorf("dated a close nothing proves, %s ago", time.Since(got[0].ClosedAt))
				}

				return
			}
			if ago := time.Since(got[0].ClosedAt); (ago - c.want).Abs() > 10*time.Second {
				t.Errorf("read a close %s ago, want %s", ago, c.want)
			}
		})
	}
}

// THIS HOST'S OWN UPTIME, where the kernel gives one.
func TestTheHostsUptimeIsRead(t *testing.T) {
	t.Parallel()

	if runtime.GOOS != "linux" {
		t.Skip("only Linux names its boot and its uptime in /proc")
	}

	boot, up, err := hostUptime()
	if err != nil || boot == "" || up <= 0 {
		t.Errorf("read %q, %s, %v", boot, up, err)
	}
}

// A RECORD THAT CANNOT BE BELIEVED IS AN ERROR, never a short gap and never "none".
func TestAClosedSessionsRecordOfAnotherShapeIsRefused(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"another schema": `{"schema":2,"sessions":[]}`,
		"unknown field":  `{"schema":1,"sessions":[],"more":1}`,
		"cut short":      `{"schema":1,"sess`,
		"a second one":   `{"schema":1,"sessions":[]}{"schema":1,"sessions":[]}`,
		"something more": `{"schema":1,"sessions":[]} more`,
		"a tier twice": `{"schema":1,"sessions":[{"tier":"a","scale_set_id":1,"closed_uptime":1},` +
			`{"tier":"a","scale_set_id":1,"closed_uptime":2}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, sessionsClosedName), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			if got, err := (sessionsClosed{dir: dir, uptime: upFor("boot", time.Hour)}).LastClosed(); err == nil {
				t.Errorf("read %v, want a refusal", got)
			}
		})
	}
}

// A CLOSE NEVER PROVED keeps what it left, with no time.
func TestAnUnprovedCloseIsKeptWithNoTime(t *testing.T) {
	t.Parallel()

	s := sessionsClosed{dir: t.TempDir(), uptime: upFor("one", time.Hour)}
	if err := s.SaveClosed([]server.ClosedSession{{Tier: "a", GivenBack: []string{"lease"}}}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(filepath.Join(s.dir, sessionsClosedName))
	if err != nil || !strings.Contains(string(body), `"closed_uptime":0,`) {
		t.Errorf("wrote %s, %v, want no uptime", body, err)
	}

	got, err := s.LastClosed()
	if err != nil || len(got) != 1 || !got[0].ClosedAt.IsZero() || !slices.Equal(got[0].GivenBack, []string{"lease"}) {
		t.Errorf("read back %+v, %v, want its lease and no time", got, err)
	}
}

// A CLOSE WITH NO UPTIME OF ITS OWN HAS NO TIME, soon after a boot too, when none would look short.
func TestACloseWithNoUptimeIsNotDated(t *testing.T) {
	t.Parallel()

	for _, up := range []string{"0", "-1000000000"} {
		dir := t.TempDir()
		body := `{"schema":1,"boot":"one","sessions":[{"tier":"a","scale_set_id":1,"closed_uptime":` + up + `}]}`
		if err := os.WriteFile(filepath.Join(dir, sessionsClosedName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		got, err := (sessionsClosed{dir: dir, uptime: upFor("one", 20*time.Second)}).LastClosed()
		if err != nil || len(got) != 1 {
			t.Fatalf("read %v, %v, want the one close", got, err)
		}
		if !got[0].ClosedAt.IsZero() {
			t.Errorf("dated a close at uptime %s, %s ago", up, time.Since(got[0].ClosedAt))
		}
	}
}
