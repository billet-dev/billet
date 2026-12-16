package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/awsssm"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/github"
	"github.com/billet-dev/billet/internal/server"
)

// commentsConfig is a control plane with comments enabled or not, its target naming a comments App whose key
// is written unless missing.
func commentsConfig(t *testing.T, enabled, missing bool) *config.Config {
	t.Helper()

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "comments.pem")
	if !missing {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY",
			Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	on := "false"
	if enabled {
		on = "true"
	}
	body := "github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n  private_key_path: " + filepath.Join(dir, "app.pem") +
		"\n  comments_app:\n    app_id: 999\n    installation_id: 1000\n    private_key_path: " + keyPath +
		"\nserver:\n  state_dir: " + filepath.Join(dir, "state") + "\n  max_vcpu: 4\n  max_memory: 8GiB\n" +
		"  pull_request_comments:\n    enabled: " + on + "\n"
	cfg, err := config.Parse("billet.yaml", []byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	return cfg
}

// COMMENTS ARE ASSEMBLED ONLY WHERE THE DEPLOYMENT TURNED THEM ON, each target's App from its own key; a key
// that cannot be read comments on nothing for that target and stops nothing.
func TestPullRequestCommentsAreAssembledFromEachTargetsApp(t *testing.T) {
	t.Parallel()

	if got := BuildPullRequestComments(t.Context(), commentsConfig(t, false, false), slog.Default()); got != nil {
		t.Errorf("comments off assembled %+v", got)
	}

	on := BuildPullRequestComments(t.Context(), commentsConfig(t, true, false), slog.Default())
	if on == nil || len(on.ByTarget) != 1 || on.ByTarget[config.DefaultTargetName].Commenter == nil ||
		on.ByTarget[config.DefaultTargetName].Writer != (alloc.CommentWriter{Path: "acme", AppID: 999}) || on.Edge != "" {
		t.Fatalf("comments on assembled %+v; want the default target's App and no edge", on)
	}

	missing := BuildPullRequestComments(t.Context(), commentsConfig(t, true, true), slog.Default())
	if missing == nil || len(missing.ByTarget) != 0 {
		t.Errorf("a missing key assembled %+v; want no App for its target", missing)
	}
}

// GITHUB'S REFUSALS ARE THE LOOP'S: a refused body, and a pull request the App does not reach.
func TestACommentsAppsRefusalsAreTheLoopsOwn(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		from, want error
	}{
		{github.ErrCommentRefused, server.ErrCommentRefused},
		{github.ErrNoSuchPullRequest, server.ErrCommentNotReached},
		{github.ErrNotCovered, server.ErrCommentNotReached},
		{github.ErrOutsideTarget, server.ErrCommentNotReached},
		{github.ErrScopeMismatch, server.ErrCommentNotReached},
	} {
		if got := commenterError(tc.from); !errors.Is(got, tc.want) || !errors.Is(got, tc.from) {
			t.Errorf("%v became %v; want %v, keeping GitHub's", tc.from, got, tc.want)
		}
	}
	other := errors.New("connection reset")
	if got := commenterError(other); !errors.Is(got, other) || errors.Is(got, server.ErrCommentRefused) ||
		errors.Is(got, server.ErrCommentNotReached) {
		t.Errorf("an error of neither kind became %v", got)
	}
}

// stallingParameters is an identity store that answers nothing until the asker gives up.
type stallingParameters struct{ asked atomic.Int32 }

func (s *stallingParameters) Get(ctx context.Context, _ string) (awsssm.Parameter, error) {
	s.asked.Add(1)
	<-ctx.Done()

	return awsssm.Parameter{}, ctx.Err()
}

// A SLOW STORE DELAYS THE START BY ONE BOUND, HOWEVER MANY TARGETS HOLD A COMMENTS APP (#991): every
// key's read shares commentsKeysRead, and a key not read by then comments on nothing.
func TestCommentsKeysFromASlowStoreShareOneBound(t *testing.T) {
	t.Parallel()

	body := "github:\n  org: acme\n  app_id: 1\n  installation_id: 2\n" +
		"  comments_app:\n    app_id: 999\n    installation_id: 1000\n" +
		"targets:\n  - name: beta\n    org: beta\n    app_id: 3\n    installation_id: 4\n" +
		"    comments_app:\n      app_id: 5\n      installation_id: 6\n" +
		"server:\n  identity_dir: " + t.TempDir() + "\n  identity:\n    backend: aws-ssm\n" +
		"    aws_ssm:\n      region: us-west-2\n      prefix: /billet/prod\n" +
		"  max_vcpu: 4\n  max_memory: 8GiB\n  pull_request_comments:\n    enabled: true\n"

	cfg, err := config.Parse("billet.yaml", []byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		store := &stallingParameters{}
		start := time.Now()

		out := buildPullRequestComments(t.Context(), cfg, slog.New(slog.DiscardHandler),
			func(*config.IdentitySSMConfig) keyParameters { return store })

		if took := time.Since(start); took > commentsKeysRead {
			t.Errorf("two stalled keys held the start %s, want %s at most", took, commentsKeysRead)
		}

		if store.asked.Load() != 2 || out == nil || len(out.ByTarget) != 0 {
			t.Errorf("asked %d times, %d targets commenting, want both asked and none commenting",
				store.asked.Load(), len(out.ByTarget))
		}
	})
}
