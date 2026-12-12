package node

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/egress"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
)

// egressReportingLedger is the ledger a node reports its workspaces' egress to, keeping each report.
type egressReportingLedger struct {
	workspaceLedger

	mu      sync.Mutex
	reports []alloc.WorkspaceEgressReport
}

func (l *egressReportingLedger) ReportWorkspaceEgress(_ context.Context, r alloc.WorkspaceEgressReport) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.reports = append(l.reports, r)

	return nil
}

func (l *egressReportingLedger) said() []alloc.WorkspaceEgressReport {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.reports)
}

// A SWEEP SAYS WHICH WORKSPACES ITS HOST CLOSED, AND WHICH IT SERVES (#1484), each by its compute and
// its own reason, once it has judged their rules, and nothing of a guest that is no workspace compute;
// a host that cannot say reports nothing at all, never every workspace served.
func TestASweepSaysWhichWorkspacesItsHostClosed(t *testing.T) {
	t.Parallel()

	closedID, unreadID, servedID := strings.Repeat("a", 32), strings.Repeat("c", 32), strings.Repeat("b", 32)

	sweep := func(t *testing.T, eh *fakeEgressHost) []alloc.WorkspaceEgressReport {
		t.Helper()

		a, host := newAllocatorWithHost(t)
		ledger := &egressReportingLedger{workspaceLedger: workspaceLedger{Allocator: a}}
		r := New(ledger, host, &fakeJIT{setID: 7}, &fakeProvider{kind: config.ProviderFirecracker,
			live: map[string]*provider.Instance{}}, nil, WithEgress(eh, false))

		if err := r.Sweep(t.Context()); err != nil {
			t.Fatalf("Sweep: %v", err)
		}

		eh.mu.Lock()
		early := eh.routedBeforeReconcile
		eh.mu.Unlock()

		if early {
			t.Error("the host was asked what it closed before the sweep judged its rules")
		}

		return ledger.said()
	}

	t.Run("said", func(t *testing.T) {
		t.Parallel()

		reports := sweep(t, &fakeEgressHost{routedOK: true, routed: egress.RoutedState{
			Closed: map[string]egress.ClosedWhy{
				provider.InstanceName(closedID):  egress.ClosedUnrestored,
				provider.InstanceName(unreadID):  egress.ClosedUnread,
				provider.InstanceName("lease-1"): egress.ClosedUnread,
			},
			Served: []string{provider.InstanceName(servedID), "not-billets"},
		}})

		if len(reports) != 1 {
			t.Fatalf("a sweep reported %d times, want once", len(reports))
		}

		got := reports[0]
		if !maps.Equal(got.Closed, map[string]workspace.EgressClosedWhy{closedID: workspace.EgressRulesUnrestored,
			unreadID: workspace.EgressRecordUnread}) || !slices.Equal(got.Served, []string{servedID}) {
			t.Fatalf("the sweep reported %+v, want %s and %s closed, each for its reason, and %s served alone", got,
				closedID, unreadID, servedID)
		}
	})

	t.Run("could not tell", func(t *testing.T) {
		t.Parallel()

		if reports := sweep(t, &fakeEgressHost{routed: egress.RoutedState{Served: []string{
			provider.InstanceName(servedID)}}}); len(reports) != 0 {
			t.Fatalf("a host that could not say reported %+v", reports)
		}
	})
}

// WHAT A NODE REPORTS IS WHAT ITS LEDGER READS (#1484): the egress host's closed set and the
// workspace's are one set, each reason spelled alike and worded, so a reason a node reports is one the
// plane takes and its show says.
func TestAnEgressHostsClosedReasonsAreAWorkspaces(t *testing.T) {
	t.Parallel()

	for host, ws := range map[egress.ClosedWhy]workspace.EgressClosedWhy{
		egress.ClosedUnrestored: workspace.EgressRulesUnrestored,
		egress.ClosedUnread:     workspace.EgressRecordUnread,
		egress.ClosedUnproved:   workspace.EgressRulesUnproved,
	} {
		if string(host) != string(ws) || !host.Valid() || !ws.Valid() || ws.Describe() == "" {
			t.Errorf("the egress host's %q is not the workspace's %q", host, ws)
		}
	}
}
