package fleetops

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/state"
)

// A DAMAGED LIST OF EMBED ORIGINS IS SHOWN UNREADABLE, NEVER AS NONE (#1348): a row billet did
// not write reads as unreadable in `show`'s text, which says how to set it again, and in its
// JSON, where it carries no list.
func TestADamagedEmbedOriginsRowIsShownUnreadable(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")
	apps(t, cfg, "", "embed", "backend", "--origin", "https://a.example")

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE applications SET embed_origins = ? WHERE name = ?`,
			"https://a.example\nhttps://b.example", "backend")

		return err
	})
	_ = db.Close()

	if err != nil {
		t.Fatalf("damage the row: %v", err)
	}

	if text, _ := apps(t, cfg, "", "show", "backend"); !strings.Contains(text,
		"embeds: unreadable: the ledger holds a list billet did not write") ||
		!strings.Contains(text, "billet applications embed") {
		t.Errorf("show printed %q; want the list said unreadable and how to set it again", text)
	}

	shown, _ := apps(t, cfg, "", "show", "backend", "--json")

	var got struct {
		EmbedOrigins           []string `json:"embed_origins"`
		EmbedOriginsUnreadable bool     `json:"embed_origins_unreadable"`
	}
	if err := json.Unmarshal([]byte(shown), &got); err != nil {
		t.Fatalf("show --json: %v\n%s", err, shown)
	}

	if !got.EmbedOriginsUnreadable || len(got.EmbedOrigins) != 0 {
		t.Errorf("show --json reads origins %q, unreadable %t; want none, said unreadable", got.EmbedOrigins,
			got.EmbedOriginsUnreadable)
	}
}

// recordedSession writes a recording session's record for app at stateDir, as the ledger holds
// one made with its session, and settles it with hosts through the allocator, as its controller
// would.
func recordedSession(t *testing.T, stateDir, cfg, app, session string, hosts []alloc.SessionHost) {
	t.Helper()

	db, err := state.Open(t.Context(), stateDir)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}

	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z07:00")

	err = db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO browser_session_host_records (session_id, application_id,
			created_at) VALUES (?, ?, ?)`, session, app, at)

		return err
	})
	_ = db.Close()

	if err != nil {
		t.Fatalf("write the record: %v", err)
	}

	withLedger(t, cfg, func(a *alloc.Allocator) {
		if err := a.SettleSessionHosts(t.Context(), session, alloc.SessionHostsRead{Hosts: hosts,
			NotHostnames: 2}); err != nil {
			t.Fatalf("SettleSessionHosts: %v", err)
		}
	})
}

// withLedger runs f over the ledger at cfg, closed before it returns, so the next open of its
// state directory is not refused.
func withLedger(t *testing.T, cfg string, f func(a *alloc.Allocator)) {
	t.Helper()

	a, closeDB, err := ControlPlaneAllocator(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open the ledger: %v", err)
	}
	defer closeDB()

	f(a)
}

// AN OPERATOR RECORDS AN APPLICATION'S SESSIONS' HOSTS FOR A WHILE, AND READS THEM (#1587): a window
// of at most a day, or off, each refused in words otherwise; the records listed with what each
// says, and a list of every answered host to edit and run, never one a request to it went
// unanswered.
func TestAnOperatorRecordsAndReadsAnApplicationsSessionsHosts(t *testing.T) {
	stateDir := t.TempDir()
	cfg := writeJobsConfig(t, stateDir)
	apps(t, cfg, "", "create", "--name", "backend", "--owner", "acme")

	for _, c := range []struct {
		args []string
		why  string
	}{
		{[]string{"record-hosts", "backend"}, "give --for"},
		{[]string{"record-hosts", "backend", "--for", "25h"}, "give --for"},
		{[]string{"record-hosts", "backend", "--for", "500ms"}, "give --for"},
		{[]string{"record-hosts", "backend", "--for", "1h", "--off"}, "not both"},
		{[]string{"record-hosts", "nobody", "--for", "1h"}, "nobody"},
	} {
		if err := appsErr(t, cfg, "", c.args...); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%q answered %v; want a refusal saying %q", c.args, err, c.why)
		}
	}

	if out, _ := apps(t, cfg, "", "hosts", "backend"); !strings.Contains(out, "no recorded session") {
		t.Errorf("hosts with nothing recorded printed %q", out)
	}

	out, _ := apps(t, cfg, "", "record-hosts", "backend", "--for", "2h")
	if !strings.Contains(out, "record the hostnames") || !strings.Contains(out, "kept 7 days") {
		t.Errorf("record-hosts printed %q", out)
	}

	var id string

	withLedger(t, cfg, func(a *alloc.Allocator) {
		ap, err := a.ApplicationNamed(t.Context(), "backend")
		if err != nil {
			t.Fatal(err)
		}

		id = ap.ID

		if w, ok, err := a.HostRecordingOf(t.Context(), id); err != nil || !ok ||
			w.Until.Before(time.Now().Add(119*time.Minute)) || w.Until.After(time.Now().Add(2*time.Hour)) {
			t.Errorf("the window is %+v, %t, %v; want two hours from now", w, ok, err)
		}
	})

	recordedSession(t, stateDir, cfg, id, "s1", []alloc.SessionHost{{Host: "www.example.com", Requests: 4,
		Answered: true}, {Host: "blocked.example.net", Requests: 1}, {Host: "static.example.com", Requests: 2,
		Answered: true}})

	out, _ = apps(t, cfg, "", "hosts", "backend")
	for _, want := range []string{"session s1", "3 hosts, 2 requests named no hostname", "blocked.example.net",
		"never answered",
		"billet applications allowed-hosts backend --host static.example.com --host www.example.com\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("hosts printed %q; want it to say %q", out, want)
		}
	}

	if strings.Contains(out, "--host blocked.example.net") {
		t.Errorf("hosts suggested a host no request to which was answered: %q", out)
	}

	shown, _ := apps(t, cfg, "", "hosts", "backend", "--session", "s1", "--json")

	var got []hostRecordJSON
	if err := json.Unmarshal([]byte(shown), &got); err != nil || len(got) != 1 || got[0].State != "recorded" ||
		len(got[0].Hosts) != 3 || got[0].NotHostnames != 2 {
		t.Errorf("hosts --json printed %s (%v)", shown, err)
	}

	if err := appsErr(t, cfg, "", "hosts", "backend", "--session", "s2"); err == nil ||
		!strings.Contains(err.Error(), "no recorded session s2") {
		t.Errorf("an unknown session answered %v", err)
	}

	// ANOTHER APPLICATION'S SESSION IS ONE IT DOES NOT HAVE, in the same words: nothing of it is
	// read out under this application's name.
	apps(t, cfg, "", "create", "--name", "frontend", "--owner", "acme")

	var other string

	withLedger(t, cfg, func(a *alloc.Allocator) {
		ap, err := a.ApplicationNamed(t.Context(), "frontend")
		if err != nil {
			t.Fatal(err)
		}

		other = ap.ID
	})

	recordedSession(t, stateDir, cfg, other, "s9", []alloc.SessionHost{{Host: "secret.example.org", Requests: 1,
		Answered: true}})

	if err := appsErr(t, cfg, "", "hosts", "backend", "--session", "s9"); err == nil ||
		!strings.Contains(err.Error(), "no recorded session s9") || strings.Contains(err.Error(), "secret") {
		t.Errorf("another application's session read under backend answered %v", err)
	}

	if out, _ := apps(t, cfg, "", "record-hosts", "backend", "--off"); !strings.Contains(out, "goes on until it ends") {
		t.Errorf("--off printed %q", out)
	}

	if out, _ := apps(t, cfg, "", "record-hosts", "backend", "--off"); !strings.Contains(out, "were not recording") {
		t.Errorf("a second --off printed %q", out)
	}
}
