package e2e

import (
	"context"

	"github.com/billet-dev/billet/internal/schedule"
	"github.com/billet-dev/billet/internal/schedulectl"
)

// stackStart is the commit the stack's scheduled runs start from.
const stackStart = "5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a"

// stackPulls is the schedule controller's GitHub for a stack that runs no GitHub of workspaces
// (#1425): a run's start is GitHub's word, as a stack whose owner's write access is granted
// (grantedWriteAccess) has it, and a run's branch is never read, could-not-tell, so nothing is
// published. internal/github and internal/app test the reads themselves.
type stackPulls struct{}

func (stackPulls) Find(context.Context, string, int64, string) schedulectl.PullRequest {
	return schedulectl.PullRequest{Pushed: schedule.Unknown}
}

func (stackPulls) Open(context.Context, schedulectl.OpenAsk) schedulectl.Opened {
	return schedulectl.Opened{}
}

func (stackPulls) StartOf(context.Context, string, int64, string) schedulectl.Start {
	return schedulectl.Start{Told: true, Commit: stackStart}
}

func (stackPulls) Compare(context.Context, string, int64, string, string) schedulectl.Compared {
	return schedulectl.Compared{}
}
