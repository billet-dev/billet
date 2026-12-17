package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/awss3"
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

	if !strings.Contains(string(own), "app.ContextBucketRetention(ctx, block, deployment)") {
		t.Error("the context bucket's read does not ask the bucket through internal/app")
	}
}

const checkedDeployment = "0123456789abcdef0123456789abcdef"

// BILLET CHECK SAYS WHAT THE CONTEXT BUCKET KEEPS OF A DELETED VERSION (#1185): a warning
// for one that keeps them, a plain line for one that keeps none, could-not-tell as
// UNCHECKED (naming the grant it needs only where S3 itself refused it), never a pass; a line
// saying it was not asked during maintenance; and nothing at all for a deployment with no
// bucket. The deployment's own versions are asked of where its identity is read, every
// deployment's under the prefix where it is not.
func TestCheckSaysWhatTheContextBucketKeeps(t *testing.T) {
	t.Parallel()

	bucketed := func(endpoint string) *config.Config {
		return &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
			Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{
				S3: &config.ObjectStoreS3{Bucket: "billet-contexts", Region: "us-west-2", Endpoint: endpoint}}}}}}
	}

	denied := fmt.Errorf("contextstore: GET ?versioning billet-contexts returned %w",
		&awss3.Refusal{Status: 403, Code: "AccessDenied"})

	for name, c := range map[string]struct {
		cfg         *config.Config
		identity    bool
		damaged     bool
		maintenance bool
		kept        bool
		versioning  string
		notBucket   bool
		err         error
		asked       bool
		want        []string
		never       []string
	}{
		"kept": {cfg: bucketed(""), kept: true, versioning: "Enabled", asked: true,
			want: []string{"contexts warning: billet-contexts is versioned (Enabled)",
				"under billet-browser-contexts/:"},
			never: []string{"UNCHECKED"}},
		"kept, this deployment's": {cfg: bucketed(""), identity: true, kept: true, versioning: "Enabled",
			asked: true, want: []string{"under billet-browser-contexts/" + checkedDeployment + "/browser-contexts/:"},
			never: []string{"could not be read"}},
		"an identity that cannot be read": {cfg: bucketed(""), damaged: true, kept: true, versioning: "Enabled",
			asked: true, want: []string{"deployment identity could not be read",
				"over every deployment's versions under billet-browser-contexts/", "under billet-browser-contexts/:"}},
		"suspended and kept": {cfg: bucketed(""), kept: true, versioning: "Suspended", asked: true,
			want: []string{"contexts warning: billet-contexts is versioned (Suspended)"}},
		"never versioned": {cfg: bucketed(""), asked: true,
			want: []string{"billet-contexts is not versioned"}, never: []string{"warning", "UNCHECKED"}},
		"expired": {cfg: bucketed(""), versioning: "Enabled", asked: true,
			want:  []string{"lifecycle rule expires the noncurrent versions"},
			never: []string{"warning", "UNCHECKED"}},
		"refused by S3": {cfg: bucketed(""), asked: true, err: denied,
			want: []string{"contexts UNCHECKED", "s3:GetBucketVersioning", "s3:GetLifecycleConfiguration",
				"billet init iam"},
			never: []string{"warning", "not versioned", "named endpoint"}},
		"refused by S3 behind an endpoint": {cfg: bucketed("https://objects.example.internal"), asked: true,
			err:   denied,
			want:  []string{"contexts UNCHECKED", "s3:GetBucketVersioning", "named endpoint"},
			never: []string{"billet init iam"}},
		"a credential that says AccessDenied": {cfg: bucketed(""), asked: true,
			err:  errors.New("contextstore: resolve AWS credentials: sts: AccessDenied"),
			want: []string{"contexts UNCHECKED"}, never: []string{"s3:Get", "warning"}},
		"unreached": {cfg: bucketed(""), asked: true, err: errors.New("dial tcp: no route"),
			want: []string{"contexts UNCHECKED", "no route"}, never: []string{"warning", "s3:Get", "not versioned"}},
		"maintenance": {cfg: bucketed(""), maintenance: true,
			want: []string{"not checked during maintenance"}, never: []string{"warning", "UNCHECKED"}},
		"no bucket after all": {cfg: bucketed(""), notBucket: true, asked: true},
		"no browsers":         {cfg: &config.Config{}},
		"no contexts":         {cfg: &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{}}}},
		"a directory": {cfg: &config.Config{Server: &config.ServerConfig{Browsers: &config.BrowsersConfig{
			Contexts: &config.BrowserContextsConfig{Store: config.BrowserContextStore{Directory: "/srv/contexts"}}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if c.cfg.Server != nil {
				c.cfg.Server.IdentityDir = t.TempDir()

				written := map[bool]string{true: checkedDeployment + "\n"}[c.identity]
				if c.damaged {
					written = "not an id\n"
				}

				if written != "" {
					if err := os.WriteFile(filepath.Join(c.cfg.Server.IdentityDir, "deployment-id"),
						[]byte(written), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			var out bytes.Buffer

			asked, handed := false, "unasked"

			reportContextBucket(t.Context(), cli.Env{Stdout: &out}, c.cfg, c.maintenance,
				func(_ context.Context, b *config.BrowserContextsConfig, deployment string) (contextBucketAnswer, error) {
					asked, handed = true, deployment

					// THE SCOPE THE STORE WOULD JUDGE, as its own Retention builds it.
					scope := b.ContextStoreS3().Prefix + "/"
					if deployment != "" {
						scope += deployment + "/browser-contexts/"
					}

					return contextBucketAnswer{kept: c.kept, versioning: c.versioning, scope: scope,
						bucket: !c.notBucket}, c.err
				})

			if asked != c.asked {
				t.Errorf("the bucket was asked: %v, want %v", asked, c.asked)
			}

			if want := map[bool]string{true: checkedDeployment, false: ""}[c.identity]; asked && handed != want {
				t.Errorf("the bucket was asked of deployment %q, want %q", handed, want)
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
