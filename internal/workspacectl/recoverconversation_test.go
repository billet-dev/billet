package workspacectl

import (
	"testing"

	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/workspace"
)

// A RECOVERY'S AGENT RESUMES THE CONVERSATION ITS OWNER'S HOME KEPT ONLY WHERE THE DEPLOYMENT STILL
// GIVES THAT HOME AND ITS LAST STOP SETTLED IT (#1688): otherwise it is named no conversation, never
// one begun again over the one the home holds; one kept on the system disk the recovery gave up is
// begun again under its id; and a first start is named its own, resumed only where its create
// resumed it.
func TestARecoveryResumesOnlyAConversationItsHomeSafelyKept(t *testing.T) {
	t.Parallel()

	homes := &config.HomesConfig{Backend: config.HomesCephFS, CephFS: &config.CephFSHomesConfig{FS: "fs", Group: "g"}}
	here := configuredHome(homes)
	c := &Controller{Requests: &Requests{cfg: &config.WorkspacesConfig{Homes: homes}}}

	recovering := func(home, unsettled string) workspace.Workspace {
		return workspace.Workspace{State: workspace.StateCreating, RecoveredAt: "2026-12-08T12:00:00Z",
			Conversation: "conv", ConversationHome: home, HomeUnsettled: unsettled}
	}

	for name, tc := range map[string]struct {
		ws      workspace.Workspace
		named   string
		resumes bool
	}{
		"kept in its home, settled":        {ws: recovering(here, ""), named: "conv", resumes: true},
		"kept in its home, left unsettled": {ws: recovering(here, "the guest did not answer"), named: ""},
		"kept in a home no longer given":   {ws: recovering("efs:us-east-1/fs-1", ""), named: ""},
		"kept on the disk it gave up":      {ws: recovering("", ""), named: "conv"},
		"a first start": {ws: workspace.Workspace{State: workspace.StateCreating, Conversation: "conv",
			ConversationHome: here}, named: "conv"},
		"a first start that resumes": {ws: workspace.Workspace{State: workspace.StateCreating, Conversation: "conv",
			ConversationResumed: true}, named: "conv", resumes: true},
	} {
		if got, resumes := c.startConversation(tc.ws), c.resumesConversation(tc.ws); got != tc.named ||
			resumes != tc.resumes {
			t.Errorf("%s: names %q resuming %t, want %q resuming %t", name, got, resumes, tc.named, tc.resumes)
		}
	}
}
