package workspacectl

import (
	"testing"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/workspace"
)

// A RECOVERY RESUMES THE CONVERSATION ITS OWNER'S HOME KEPT ONLY WHERE THE DEPLOYMENT STILL GIVES THAT
// HOME AND ITS LAST STOP SETTLED IT (#1688): recoveryResumes is the controller's decision before the
// recovery is begun, and resumesConversation what its start then does with the conversation the
// recovery recorded, a new one kept nowhere where it decided not to resume; a first start resumes
// only where its create resumed.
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
		ws              workspace.Workspace
		recoveryResumes bool
		resumes         bool
		launchResumes   bool
	}{
		// BEGUN UNDER ITS ID, NEVER RESUMED (#2055): Claude Code may never have kept it, and a begin of one
		// it keeps falls back to its resume in the guest.
		"kept in its home, settled": {ws: recovering(here, ""), recoveryResumes: true, resumes: true},
		"kept in its home, its owner's at its create": {ws: func() workspace.Workspace {
			ws := recovering(here, "")
			ws.ConversationResumed = true

			return ws
		}(), recoveryResumes: true, resumes: true, launchResumes: true},
		// DECIDED NOT TO RESUME, which its recovery then records as a new conversation, kept nowhere yet
		// (alloc.BeginRecover): its start resumes nothing.
		"kept in its home, left unsettled": {ws: recovering(here, "the guest did not answer"), resumes: true},
		"its recovery's new conversation":  {ws: recovering("", "the guest did not answer")},
		"kept in a home no longer given":   {ws: recovering("efs:us-east-1/fs-1", "")},
		"kept on the disk it gave up":      {ws: recovering("", "")},
		"a first start": {ws: workspace.Workspace{State: workspace.StateCreating, Conversation: "conv",
			ConversationHome: here}, recoveryResumes: true},
		"a first start that resumes": {ws: workspace.Workspace{State: workspace.StateCreating, Conversation: "conv",
			ConversationResumed: true}, resumes: true, launchResumes: true},
	} {
		if got, resumes := c.recoveryResumes(tc.ws), c.resumesConversation(tc.ws); got != tc.recoveryResumes ||
			resumes != tc.resumes {
			t.Errorf("%s: a recovery resumes %t and the start resumes %t, want %t and %t", name, got, resumes,
				tc.recoveryResumes, tc.resumes)
		}

		if got := launchResumes(tc.ws); got != tc.launchResumes {
			t.Errorf("%s: the launch asks a resume %t, want %t", name, got, tc.launchResumes)
		}
	}
}
