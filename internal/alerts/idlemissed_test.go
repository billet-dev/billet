package alerts

import (
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/config"
)

// WHAT AN IDLE DEPLOYMENT'S NOTICES SAY, in both kinds: the JSON is a receiver's contract, a time
// not known is empty in it and said in a channel, and a channel is never handed markup.
func TestAnIdleDeploymentsNoticesAreWhatTheyWere(t *testing.T) {
	due, now := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC), time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		notice     IdleMissedNotice
		hook, chat string
	}{
		"a failed wake": {
			notice: NewWakeFailedNotice("dev-wake-1", due, "UnauthorizedOperation", now),
			hook: `{"billet_alert":1,"condition":"wake-failed","missed":1,"due_at":"2026-12-22T06:00:00Z",` +
				`"schedule":"dev-wake-1","error_code":"UnauthorizedOperation","fired_at":"2026-12-22T09:00:00Z"}`,
			chat: `{"text":"billet: the scheduled wake dev-wake-1, due at 2026-12-22T06:00:00Z, could not start this ` +
				`deployment's host (UnauthorizedOperation)"}`,
		},
		"a failed wake that says little": {
			notice: NewWakeFailedNotice("<!channel>", time.Time{}, "", now),
			hook: `{"billet_alert":1,"condition":"wake-failed","missed":1,"due_at":"","schedule":"\u003c!channel\u003e",` +
				`"error_code":"","fired_at":"2026-12-22T09:00:00Z"}`,
			chat: `{"text":"billet: the scheduled wake \u0026lt;!channel\u0026gt;, due at a time its record does not say, ` +
				`could not start this deployment's host"}`,
		},
		"late slots": {
			notice: NewKeepAlivesLateNotice(3, due, now),
			hook: `{"billet_alert":1,"condition":"keep-alives-late","missed":3,"due_at":"2026-12-22T06:00:00Z",` +
				`"schedule":"","error_code":"","fired_at":"2026-12-22T09:00:00Z"}`,
			chat: `{"text":"billet: 3 browser keep-alive slot(s) came due while the control plane was down and run late, ` +
				`the earliest due at 2026-12-22T06:00:00Z"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for kind, want := range map[config.AlertDestinationKind]string{config.AlertWebhook: tc.hook, config.AlertSlack: tc.chat} {
				got, err := tc.notice.Render(kind)
				if err != nil {
					t.Fatalf("Render: %v", err)
				}

				if string(got) != want {
					t.Errorf("%s is sent\n%s\nwant\n%s", kind, got, want)
				}
			}
		})
	}
}
