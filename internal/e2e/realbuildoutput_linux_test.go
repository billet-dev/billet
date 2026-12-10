package e2e

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/config"
	"github.com/junioryono/billet/internal/goldenspec"
	"github.com/junioryono/billet/internal/provider"
	"github.com/junioryono/billet/internal/workspace"
	"github.com/junioryono/billet/internal/workspacectl"
)

// A BUILD WHOSE WARM-UP FAILS KEEPS WHAT IT SAID BESIDE ITS FAILURE, on a real Firecracker host
// through the control plane: its guest's transcript, its hold's answer after "unfit", its node's
// text on the wire, and the plane's record, which goldens show and the API read. The golden fails
// for its build, and what it kept says the warm-up ran, what it wrote on both its streams, that it
// failed, and why the build did.
//
// It builds BILLET_TEST_APPLICATION_REPOSITORY at BILLET_TEST_APPLICATION_WARMUP_FAILS_REF, a branch
// whose declaration's warm-up writes "billet-e2e: this warm-up fails on purpose" to its standard
// output and "billet-e2e: and says so on its error stream" to its standard error, then exits 3,
// and skips without them or wherever requireRealWorkspaceHost does. Its golden generation's agent
// and billet must be this branch's. Every image, volume, jail and snapshot it makes is named for it
// and removed.
func TestRealFirecrackerApplicationBuildKeepsWhatItsWarmUpSaid(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	repository, ref := os.Getenv("BILLET_TEST_APPLICATION_REPOSITORY"),
		os.Getenv("BILLET_TEST_APPLICATION_WARMUP_FAILS_REF")
	if repository == "" || ref == "" {
		t.Skip("BILLET_TEST_APPLICATION_REPOSITORY and BILLET_TEST_APPLICATION_WARMUP_FAILS_REF name a public " +
			"repository and a branch of it whose warm-up says a known line on each stream and exits 3")
	}

	owner, _, _ := strings.Cut(repository, "/")
	head := lsRemote(t, repository, ref)
	declaration := rawFile(t, repository, head, goldenspec.Path)

	spec, err := goldenspec.Parse(declaration)
	if err != nil {
		t.Fatalf("the repository's declaration: %v", err)
	}

	if len(spec.Build.WarmUp) == 0 {
		t.Fatalf("the declaration at %s runs no warm-up", ref)
	}

	// A LIST THE CEILING HOLDS IT TO, never empty: a build of commands alone reaches GitHub's
	// endpoints and nothing else it does not list.
	allow := spec.Build.Hosts()
	if len(allow) == 0 {
		allow = []string{"pypi.org"}
	}

	access := &publicApplicationAccess{repository: repository, commit: head, declaration: declaration}

	var (
		current provider.Provider
		golden  workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		if golden.BuilderCompute != "" {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(golden.BuilderCompute)); err != nil {
					t.Logf("cleanup: destroy the builder: %v", err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(golden.BuilderCompute))
		}

		if golden.ID != "" {
			env.removeGolden(t, golden)
		}
	})

	build := func(t *testing.T, deployment string) provider.Provider {
		t.Helper()

		current = env.build(t, deployment)

		return current
	}

	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withConfigure(func(c *config.Config) {
			c.GitHub = &config.GitHubConfig{Org: owner, AppID: 12345, InstallationID: 67890}
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, MaxVCPU: 4, MaxMemory: 4 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: allow}},
			}
		}))
	stop := s.run(t)
	defer stop()

	began := time.Now()

	g, err := s.scheduler.Workspaces().BuildGolden(t.Context(), alloc.GoldenBuildRequest{
		Scope: repository, Image: env.image, VCPU: 4, Memory: 4 * config.GiB, RequestedBy: "e2e",
	}, workspacectl.DeclarationRead{Ref: ref})
	if err != nil {
		t.Fatalf("BuildGolden: %v", err)
	}

	golden = g

	waitUntilWithin(t, spec.Build.Timeout+10*time.Minute, "golden "+g.ID+" to fail", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		if got.State == workspace.GoldenPublished {
			t.Fatal("the golden of a build whose warm-up fails was published")
		}

		return got.State == workspace.GoldenFailed
	})

	output, recordedAt, err := s.alloc.GoldenBuildOutput(t.Context(), g.ID)
	if err != nil {
		t.Fatalf("read what the build said: %v", err)
	}

	t.Logf("MEASURED: the build failed in %s: %s; it kept %d bytes at %s:\n%s",
		time.Since(began).Round(time.Second), golden.Detail, len(output), recordedAt, output)

	// ITS BUILD'S REASON FIRST: what follows names any host its resolver refused (#1513), such
	// as the image's own entropy service, which a build's list never names (measured on the
	// reference host, 2026-12-09).
	if !strings.HasPrefix(golden.Detail, "its guest refused at its hold: build") ||
		strings.Contains(golden.Detail, "withheld") {
		t.Errorf("the golden failed saying %q, want its build's reason and its output kept", golden.Detail)
	}

	for _, want := range []string{
		"== running the warm-up\n",
		"billet-e2e: this warm-up fails on purpose\n",
		"billet-e2e: and says so on its error stream\n",
		"== the warm-up failed: ",
		"== the build failed: build, at the step ",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("what the build kept does not say %q", want)
		}
	}
}
