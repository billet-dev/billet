package host

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/cli"
	"github.com/billet-dev/billet/internal/config"
)

// BILLET CHECK ASKS THE BUCKET ITSELF: the report is called from the check, with the bucket's
// own read through internal/app, and the network skipped where the check skips it.
func TestCheckAsksTheContextBucket(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("check.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(src), "reportContextBucket(ctx, env, cfg, skipNetworkProbes, readContextBucket)") {
		t.Error("billet check does not report the context bucket through its own read")
	}

	own, err := os.ReadFile("contextbucketcheck.go")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(own), "app.ContextBucketRetention(ctx, block)") {
		t.Error("the context bucket's read does not ask the bucket through internal/app")
	}
}

// BILLET CHECK SAYS WHAT THE CONTEXT BUCKET KEEPS OF A DELETED VERSION (#1185): a warning
// for one that keeps them, a plain line for one that keeps none, could-not-tell as
// UNCHECKED (with the grant it needs where S3 refused it), never a pass; and nothing at all,
// the bucket never asked, for a deployment with no bucket or during maintenance.
func TestCheckSaysWhatTheContextBucketKeeps(t *testing.T) {
	t.Parallel()

	bucketed := func() *config.Config {
		return &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
			Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{
				S3: &config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-west-2"}}}}}}
	}

	for name, c := range map[string]struct {
		cfg         *config.Config
		maintenance bool
		kept        bool
		versioning  string
		err         error
		asked       bool
		want        []string
		never       []string
	}{
		"kept": {cfg: bucketed(), kept: true, versioning: "Enabled", asked: true,
			want:  []string{"contexts warning: billet-contexts is versioned (Enabled)", "billet-browser-contexts/"},
			never: []string{"UNCHECKED"}},
		"suspended and kept": {cfg: bucketed(), kept: true, versioning: "Suspended", asked: true,
			want: []string{"contexts warning: billet-contexts is versioned (Suspended)"}},
		"never versioned": {cfg: bucketed(), asked: true,
			want: []string{"billet-contexts is not versioned"}, never: []string{"warning", "UNCHECKED"}},
		"expired": {cfg: bucketed(), versioning: "Enabled", asked: true,
			want:  []string{"lifecycle rule expires its noncurrent versions"},
			never: []string{"warning", "UNCHECKED"}},
		"refused": {cfg: bucketed(), asked: true,
			err:   errors.New("contextstore: GET ?versioning billet-contexts returned AccessDenied"),
			want:  []string{"contexts UNCHECKED", "s3:GetBucketVersioning", "s3:GetLifecycleConfiguration"},
			never: []string{"warning", "not versioned"}},
		"unreached": {cfg: bucketed(), asked: true, err: errors.New("dial tcp: no route"),
			want: []string{"contexts UNCHECKED", "no route"}, never: []string{"warning", "s3:Get", "not versioned"}},
		"maintenance": {cfg: bucketed(), maintenance: true,
			want: []string{"not checked during maintenance"}, never: []string{"warning", "UNCHECKED"}},
		"no browsers": {cfg: &config.Config{}},
		"no contexts": {cfg: &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{}}}},
		"a directory": {cfg: &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
			Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/srv/contexts"}}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			asked := false

			reportContextBucket(t.Context(), cli.Env{Stdout: &out}, c.cfg, c.maintenance,
				func(context.Context, *config.BrowserContextsConfig) (bool, string, bool, error) {
					asked = true

					return c.kept, c.versioning, true, c.err
				})

			if asked != c.asked {
				t.Errorf("the bucket was asked: %v, want %v", asked, c.asked)
			}

			got := out.String()

			if len(c.want) == 0 && got != "" {
				t.Errorf("printed %q, want nothing", got)
			}

			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("printed %q, want it to say %q", got, w)
				}
			}

			for _, n := range c.never {
				if strings.Contains(got, n) {
					t.Errorf("printed %q, which says %q", got, n)
				}
			}
		})
	}
}
