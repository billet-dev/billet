package alloc

import (
	"testing"
	"time"
)

// A LOCAL APPLICATION IS OWNED BY A LOCAL NAME, NEVER A GITHUB ACCOUNT (#1031): only
// CreateLocalApplication makes one, of type Local with LocalOwnerID, which CreateApplication refuses
// whatever id it is given; and the ledger says it holds one from its first, standing or removed,
// and none before.
func TestALocalApplicationIsALocalNamesAndTheLedgerSaysSo(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()

	if holds, err := HoldsLocalApplications(ctx, a.db); err != nil || holds {
		t.Fatalf("an empty ledger holds local applications: %v, %v", holds, err)
	}

	// A GITHUB APPLICATION IS NO LOCAL ONE.
	newApp(t, a)

	if holds, err := HoldsLocalApplications(ctx, a.db); err != nil || holds {
		t.Fatalf("a ledger holding a GitHub-owned application holds local ones: %v, %v", holds, err)
	}

	for _, id := range []int64{LocalOwnerID, 4242} {
		if _, err := a.CreateApplication(ctx, NewApplication{Name: "sneak",
			Owner:  ApplicationOwner{ID: id, Login: "dev", Type: LocalOwnerType},
			Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"}); err == nil {
			t.Errorf("CreateApplication made an application of type Local with id %d", id)
		}
	}

	for _, login := range []string{"", "a-name-far-longer-than-github-ever-allows-one", "two\nlines"} {
		if _, err := a.CreateLocalApplication(ctx, "bad", login, appQuotas, appCeilings, "dev"); err == nil {
			t.Errorf("a local application owned by %q was made", login)
		}
	}

	app, err := a.CreateLocalApplication(ctx, "dev", "developer", appQuotas, appCeilings, "billet dev browsers")
	if err != nil {
		t.Fatalf("CreateLocalApplication: %v", err)
	}

	got, err := a.Application(ctx, app.ID)
	if err != nil || got.Owner != (ApplicationOwner{ID: LocalOwnerID, Login: "developer", Type: LocalOwnerType}) {
		t.Fatalf("the local application reads %+v, %v", got.Owner, err)
	}

	if holds, err := HoldsLocalApplications(ctx, a.db); err != nil || !holds {
		t.Fatalf("a ledger holding a local application says %v, %v", holds, err)
	}

	// REMOVED, IT IS STILL A DEVELOPER'S LEDGER.
	if _, err := a.RemoveApplication(ctx, app.ID, "billet dev browsers"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	if holds, err := HoldsLocalApplications(ctx, a.db); err != nil || !holds {
		t.Errorf("a ledger whose local application was removed says %v, %v", holds, err)
	}
}

// A LEDGER THAT CANNOT SAY WHETHER IT HOLDS A LOCAL APPLICATION SAYS SO, never that it holds none.
func TestALedgerThatCannotSayHoldsLocalApplicationsSaysSo(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)

	if err := a.db.Close(); err != nil {
		t.Fatal(err)
	}

	if holds, err := HoldsLocalApplications(t.Context(), a.db); err == nil || holds {
		t.Errorf("a closed ledger answered %v, %v; want could-not-tell", holds, err)
	}
}
