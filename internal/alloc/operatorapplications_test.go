package alloc

import (
	"fmt"
	"testing"
	"time"
)

// AN OPERATOR OWNER IS A NAME ITS DEPLOYMENT'S OPERATOR GIVES, NEVER A GITHUB ACCOUNT NOR A LOCAL ONE
// (ADR-065, #2199): only CreateOperatorApplication makes one, of type Operator, which CreateApplication
// refuses whatever id it is given; its id is the one the ledger gave the name first, removed or not,
// a new name the next above every operator owner's; and a ledger holding one holds no local application.
func TestAnOperatorOwnerIsANameItsOperatorGivesWithAnIDOfItsOwn(t *testing.T) {
	now := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	a := quarantineFleet(t, &now)
	ctx := t.Context()

	// A GITHUB APPLICATION'S ID IS IN ANOTHER SPACE, never counted among an operator owner's.
	newApp(t, a)

	for _, id := range []int64{1, 4242} {
		if _, err := a.CreateApplication(ctx, NewApplication{Name: "sneak",
			Owner:  ApplicationOwner{ID: id, Login: "platform", Type: OperatorOwnerType},
			Quotas: appQuotas, Ceilings: appCeilings, By: "operator ops"}); err == nil {
			t.Errorf("CreateApplication made an application of type Operator with id %d", id)
		}
	}

	for i, owner := range []string{"", "Platform", "plat--form", "-platform", "platform-", "plat_form", "two\nlines",
		"a-name-far-longer-than-github-ever-allows-one"} {
		if _, err := a.CreateOperatorApplication(ctx, fmt.Sprintf("bad-%d", i), owner, appQuotas, appCeilings,
			"operator ops"); err == nil {
			t.Errorf("an application owned by operator owner %q was made", owner)
		}
	}

	first, err := a.CreateOperatorApplication(ctx, "first", "platform", appQuotas, appCeilings, "operator ops")
	if err != nil {
		t.Fatalf("CreateOperatorApplication: %v", err)
	}

	second, err := a.CreateOperatorApplication(ctx, "second", "research-1", appQuotas, appCeilings, "operator ops")
	if err != nil {
		t.Fatalf("CreateOperatorApplication: %v", err)
	}

	if _, err := a.RemoveApplication(ctx, first.ID, "operator ops"); err != nil {
		t.Fatalf("RemoveApplication: %v", err)
	}

	// THE NAME'S OWN ID, though the application that first had it was removed.
	third, err := a.CreateOperatorApplication(ctx, "third", "platform", appQuotas, appCeilings, "operator ops")
	if err != nil {
		t.Fatalf("CreateOperatorApplication: %v", err)
	}

	// A NEW NAME AFTER A REUSE IS THE NEXT ABOVE EVERY ID, never counted by the applications held.
	fourth, err := a.CreateOperatorApplication(ctx, "fourth", "ops", appQuotas, appCeilings, "operator ops")
	if err != nil {
		t.Fatalf("CreateOperatorApplication: %v", err)
	}

	for _, tc := range []struct {
		id   string
		want ApplicationOwner
	}{
		{fourth.ID, ApplicationOwner{ID: 3, Login: "ops", Type: OperatorOwnerType}},
		{first.ID, ApplicationOwner{ID: 1, Login: "platform", Type: OperatorOwnerType}},
		{second.ID, ApplicationOwner{ID: 2, Login: "research-1", Type: OperatorOwnerType}},
		{third.ID, ApplicationOwner{ID: 1, Login: "platform", Type: OperatorOwnerType}},
	} {
		got, err := a.Application(ctx, tc.id)
		if err != nil || got.Owner != tc.want {
			t.Errorf("application %s's owner reads %+v (%v), want %+v", tc.id, got.Owner, err, tc.want)
		}
	}

	if holds, err := HoldsLocalApplications(ctx, a.db); err != nil || holds {
		t.Errorf("a ledger holding operator owners' applications holds local ones: %v, %v", holds, err)
	}
}
