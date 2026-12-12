package alloc

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
	"github.com/billet-dev/billet/internal/workspace"
)

// THE HOST CHOICES ARE THE CREATE'S OWN JUDGEMENT (#519): every host a create naming it would place on
// or refuse full or without its golden, by name, each in the state that create gets; a host it would
// find unavailable (running none, never asked its fingerprint, below the wire a task needs) left out;
// and a host's state moves with the room a create spends.
func TestTheHostChoicesAreTheCreatesOwnJudgement(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	g := publishedGolden(t, a, epoch)
	if g.Shared {
		t.Fatal("the test's golden is shared through its store; the copies this test reads say nothing")
	}

	register := func(name, store string, runs bool, wire int, fingerprint string, copied bool) {
		t.Helper()

		reg := testRegistration(name, config.ProviderFirecracker)
		reg.VCPU, reg.Memory = 8, 16*config.GiB
		reg.WireMax, reg.WireVersion = wire, wire
		reg.RunsWorkspaces, reg.GoldenStore = runs, store

		next, err := a.RegisterNode(t.Context(), reg)
		if err != nil {
			t.Fatalf("RegisterNode %s: %v", name, err)
		}
		if fingerprint != "" {
			if err := a.RecordNodeFingerprint(t.Context(), name, next, wsImage, fingerprint); err != nil {
				t.Fatalf("RecordNodeFingerprint %s: %v", name, err)
			}
		}
		if copied {
			if err := a.MarkGoldenCopy(t.Context(), g.ID, name, workspace.CopyPresent); err != nil {
				t.Fatalf("MarkGoldenCopy %s: %v", name, err)
			}
		}
	}
	register("ws-2", wsStore, true, WorkspaceWireVersion, wsFingerprint, true)
	register("ws-new", wsStore, true, TaskWireVersion, wsFingerprint, true)
	register("no-copy", wsStore, true, WorkspaceWireVersion, wsFingerprint, false)
	register("other-store", "another-store", true, WorkspaceWireVersion, wsFingerprint, true)
	register("other-print", wsStore, true, WorkspaceWireVersion, "sha256:another", true)
	register("never-asked", wsStore, true, WorkspaceWireVersion, "", true)
	register("runs-none", wsStore, false, WorkspaceWireVersion, wsFingerprint, true)

	choices := func(task bool) string {
		t.Helper()

		got, err := a.HostChoices(t.Context(), ChoiceRequest{Repository: "acme/test", RepositoryID: 7777, Task: task})
		if err != nil {
			t.Fatalf("HostChoices: %v", err)
		}

		out := ""
		for _, c := range got {
			state := string(c.Refusal)
			if state == "" {
				state = "room"
			}
			out += fmt.Sprintf("%s=%s ", c.Name, state)
		}

		return out
	}

	const room = "no-copy=host_no_golden other-print=host_no_golden other-store=host_no_golden " +
		"ws-2=room ws-host=room ws-new=room "
	if got := choices(false); got != room {
		t.Errorf("the choices:\n got %s\nwant %s", got, room)
	}

	// A TASK'S WIRE LEAVES OUT EVERY HOST BELOW IT.
	if got := choices(true); got != "ws-new=room " {
		t.Errorf("the choices for a create with a task: %s; want ws-new alone", got)
	}

	// EVERY HOST SHOWN IS JUDGED AS A CREATE NAMING IT IS: placed where it has room, refused as it says.
	n := 0
	create := func(host string) (workspace.Compute, error) {
		n++
		_, c, err := a.CreateWorkspace(t.Context(), CreateRequest{
			Owner: "octocat", Organisation: "acme", OwnerID: 583231, OrganisationID: 9919, RepositoryID: 7777,
			Repository: "acme/test", Name: fmt.Sprintf("chosen-%d", n), GoldenID: g.ID, CreatedBy: "test", Host: host,
		})

		return c, err
	}
	for _, host := range []string{"no-copy", "other-print", "other-store"} {
		if _, err := create(host); !errors.Is(err, ErrHostRefused) || err.Error() != (&HostRefusedError{Reason: HostNoGolden}).Error() {
			t.Errorf("a create naming %s, shown no_golden: %v", host, err)
		}
	}

	// THE DEPLOYMENT'S 8 vCPU hold four of 2: every host that had room is full once they are spent.
	for _, host := range []string{wsHost, "ws-2", "ws-new", wsHost} {
		if c, err := create(host); err != nil || c.Node != host {
			t.Fatalf("a create naming %s, shown room: on %q, %v", host, c.Node, err)
		}
	}
	const full = "no-copy=host_no_golden other-print=host_no_golden other-store=host_no_golden " +
		"ws-2=host_full ws-host=host_full ws-new=host_full "
	if got := choices(false); got != full {
		t.Errorf("the choices with no room left:\n got %s\nwant %s", got, full)
	}
	if _, err := create("ws-2"); err == nil || err.Error() != (&HostRefusedError{Reason: HostFull}).Error() {
		t.Errorf("a create naming ws-2, shown full: %v", err)
	}
}

// THE GOLDEN JUDGED IS THE ONE A CREATE WOULD START FROM (#519): its repository's newest, or one named
// that is the repository's own; a golden recorded without GitHub's id is never chosen, and one of a
// repository whose name another took answers as an unknown id does; no golden is ErrNoChoiceGolden.
func TestTheHostChoicesJudgeTheGoldenACreateWouldStartFrom(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	older := publishedGolden(t, a, epoch)

	// ws-2 IS ASKED ITS FINGERPRINT ONLY FOR THE OLDER GOLDEN'S IMAGE, so it is a choice for the older
	// golden and none for the newer, which is how the two are told apart.
	reg := testRegistration("ws-2", config.ProviderFirecracker)
	reg.VCPU, reg.Memory = 8, 16*config.GiB
	reg.WireMax, reg.WireVersion = WorkspaceWireVersion, WorkspaceWireVersion
	reg.RunsWorkspaces, reg.GoldenStore = true, wsStore
	next, err := a.RegisterNode(t.Context(), reg)
	if err != nil {
		t.Fatalf("RegisterNode: %v", err)
	}
	if err := a.RecordNodeFingerprint(t.Context(), "ws-2", next, wsImage, wsFingerprint); err != nil {
		t.Fatalf("RecordNodeFingerprint: %v", err)
	}
	if err := a.MarkGoldenCopy(t.Context(), older.ID, "ws-2", workspace.CopyPresent); err != nil {
		t.Fatalf("MarkGoldenCopy: %v", err)
	}
	newer := publishedGoldenOf(t, a, epoch, "img@g2")

	names := func(req ChoiceRequest) (string, error) {
		t.Helper()

		got, err := a.HostChoices(t.Context(), req)
		out := ""
		for _, c := range got {
			out += c.Name + " "
		}

		return out, err
	}

	if got, err := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 7777}); err != nil || got != wsHost+" " {
		t.Errorf("the newest golden's choices: %q, %v; want %s alone", got, err, wsHost)
	}
	if got, err := names(ChoiceRequest{Repository: "ACME/test", RepositoryID: 7777, Golden: older.ID}); err != nil ||
		got != "ws-2 "+wsHost+" " {
		t.Errorf("the older golden's choices: %q, %v; want ws-2 and %s", got, err, wsHost)
	}

	// A GOLDEN RECORDED WITHOUT GITHUB'S ID, newer than both, is never chosen; NOR IS ONE OF A
	// REPOSITORY WHOSE NAME ANOTHER TOOK, named by its id.
	legacy := publishedGoldenOf(t, a, epoch, "img@g3")
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET repository_id = 0 WHERE id = '`+legacy.ID+`'`)

		return err
	}); err != nil {
		t.Fatalf("record a golden without its repository's id: %v", err)
	}
	if got, err := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 7777}); err != nil || got != wsHost+" " {
		t.Errorf("with a newer golden recorded without an id: %q, %v; want the newest with one", got, err)
	}
	if _, err := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 7777, Golden: legacy.ID}); !errors.Is(err,
		ErrNoChoiceGolden) {
		t.Errorf("a golden recorded without an id, named: %v; want ErrNoChoiceGolden", err)
	}
	if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET repository_id = 6666 WHERE id = '`+older.ID+`'`)

		return err
	}); err != nil {
		t.Fatalf("record the older golden as another repository's: %v", err)
	}
	_, unknown := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 7777, Golden: strings.Repeat("0", 32)})
	_, taken := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 7777, Golden: older.ID})
	if !errors.Is(unknown, ErrNoChoiceGolden) || !errors.Is(taken, ErrNoChoiceGolden) || unknown.Error() != taken.Error() {
		t.Errorf("an unknown golden: %v; one of a repository whose name another took: %v; want one answer", unknown, taken)
	}
	if _, err := names(ChoiceRequest{Repository: "acme/none", RepositoryID: 8888}); !errors.Is(err, ErrNoChoiceGolden) {
		t.Errorf("a repository with no golden: %v; want ErrNoChoiceGolden", err)
	}

	// A REPLACEMENT REPOSITORY THAT HAS PUBLISHED NOTHING, under the old one's name, chooses none of
	// the old one's goldens, by default or by id.
	if _, err := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 9999}); !errors.Is(err, ErrNoChoiceGolden) {
		t.Errorf("a replacement repository, its golden by default: %v; want ErrNoChoiceGolden", err)
	}
	if _, err := names(ChoiceRequest{Repository: "acme/test", RepositoryID: 9999, Golden: newer.ID}); !errors.Is(err,
		ErrNoChoiceGolden) {
		t.Errorf("a replacement repository naming the old one's golden: %v; want ErrNoChoiceGolden", err)
	}
}

// chosen is the golden choiceGoldenTx picks for req, read as HostChoices reads it.
func chosen(t *testing.T, a *Allocator, req ChoiceRequest) (string, error) {
	t.Helper()

	var id string

	err := a.db.ViewSnapshot(t.Context(), func(tx querier) error {
		g, _, err := choiceGoldenTx(t.Context(), state.ReadQueries(tx), req)
		id = g.ID

		return err
	})

	return id, err
}

// THE NEWEST IS BY PUBLICATION, never by the order goldens were made, and A PUBLICATION TIME THAT
// DOES NOT READ REFUSES THE READ, whether it is the only one or beside one that reads (#519).
func TestTheHostChoicesTakeTheNewestPublishedAndRefuseAnUnreadableTime(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	first := publishedGolden(t, a, epoch)
	second := publishedGoldenOf(t, a, epoch, "img@g2")

	setPublished := func(id, at string) {
		t.Helper()

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET published_at = '`+at+`' WHERE id = '`+id+`'`)

			return err
		}); err != nil {
			t.Fatalf("set %s's publication time: %v", id, err)
		}
	}

	// THE FIRST MADE, PUBLISHED LAST.
	setPublished(first.ID, "2026-12-12T02:00:00Z")
	setPublished(second.ID, "2026-12-12T01:00:00Z")
	if id, err := chosen(t, a, ChoiceRequest{Repository: "acme/test", RepositoryID: 7777}); err != nil || id != first.ID {
		t.Errorf("chose %s, %v; want %s, published last", id, err, first.ID)
	}

	setPublished(second.ID, "not a time")
	if _, err := chosen(t, a, ChoiceRequest{Repository: "acme/test", RepositoryID: 7777}); err == nil ||
		errors.Is(err, ErrNoChoiceGolden) {
		t.Errorf("an unreadable time beside one that reads: %v; want the read refused", err)
	}

	setPublished(first.ID, "not a time")
	if _, err := chosen(t, a, ChoiceRequest{Repository: "acme/test", RepositoryID: 7777}); err == nil ||
		errors.Is(err, ErrNoChoiceGolden) {
		t.Errorf("every time unreadable: %v; want the read refused", err)
	}
}

// A GOLDEN NAMED IS READ ITSELF, whatever another golden's record says; A BASE GOLDEN CARRYING A
// REPOSITORY'S ID IS NONE, an older base that may be used chosen over it, as a create chooses (#519).
func TestTheHostChoicesReadANamedGoldenItselfAndAUsableBase(t *testing.T) {
	t.Parallel()

	a, epoch := newWorkspaceAllocator(t)
	first := publishedGolden(t, a, epoch)
	second := publishedGoldenOf(t, a, epoch, "img@g2")

	exec := func(stmt string) {
		t.Helper()

		if err := a.db.Tx(t.Context(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), stmt)

			return err
		}); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// ANOTHER GOLDEN'S UNREADABLE TIME refuses a default choice, never a golden named.
	exec(`UPDATE goldens SET published_at = 'not a time' WHERE id = '` + second.ID + `'`)
	if id, err := chosen(t, a, ChoiceRequest{Repository: "acme/test", RepositoryID: 7777, Golden: first.ID}); err != nil ||
		id != first.ID {
		t.Errorf("a golden named beside one whose time does not read: %s, %v; want %s", id, err, first.ID)
	}

	// THE BASE: an older one that may be used, and a newer one recorded with a repository's id.
	b, bEpoch := newWorkspaceAllocator(t)
	usable := publishedBaseGolden(t, b, bEpoch)
	marked := publishedBaseGolden(t, b, bEpoch)
	if err := b.db.Tx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE goldens SET repository_id = 7777, published_at = '2099-01-01T00:00:00Z' WHERE id = '`+marked.ID+`'`)

		return err
	}); err != nil {
		t.Fatalf("record a base golden with a repository's id: %v", err)
	}
	if id, err := chosen(t, b, ChoiceRequest{Repository: "acme/none", RepositoryID: 8888, BaseImage: wsImage}); err != nil ||
		id != usable.ID {
		t.Errorf("the base chosen: %s, %v; want %s, the one that may be used", id, err, usable.ID)
	}
}
