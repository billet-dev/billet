package e2e

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/guestsetup"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
	"github.com/billet-dev/billet/internal/workspace"
	"github.com/billet-dev/billet/internal/workspacectl"
)

// A REPOSITORY WITH NO GOLDEN OF ITS OWN STARTS FROM THE DEPLOYMENT'S BASE GOLDEN AND RUNS ITS
// OWN SETUP IN ITS GUEST (#1588), on a real Firecracker host through the control plane: the
// base golden is built from the image alone, and each workspace of
// BILLET_TEST_BASE_REPOSITORY (a public repository, billet-testbed/ws-reference-app) at each
// ref BILLET_TEST_BASE_REFS names (ref=state or ref=failed:reason, comma-separated) is created
// with no golden of its own, clones its ref and runs what its .billet/golden.yaml declares
// there, as its account, on the workspace's own network; what its guest records at
// /run/billet/setup.json is read from its own shell and held to the state its ref expects. It
// records how long each took.
// setupRecordLine is the guest's setup record as the real test's shell prints it, behind its
// marker and on a line of its own.
var setupRecordLine = regexp.MustCompile(`BILLET-SETUP-RECORD (\{[^\r\n]*\})`)

func TestRealFirecrackerBaseGoldenSetsUpEachRepository(t *testing.T) {
	env, ok := requireRealWorkspaceHost(t)
	if !ok {
		return
	}

	repository, refs := os.Getenv("BILLET_TEST_BASE_REPOSITORY"), os.Getenv("BILLET_TEST_BASE_REFS")
	if repository == "" || refs == "" {
		t.Skip("BILLET_TEST_BASE_REPOSITORY and BILLET_TEST_BASE_REFS name a public repository and its refs, each " +
			"with the setup it is expected to end in")
	}

	type expect struct {
		ref    string
		state  guestsetup.State
		reason guestsetup.Reason
	}

	var cases []expect

	for _, entry := range strings.Split(refs, ",") {
		ref, want, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			t.Fatalf("BILLET_TEST_BASE_REFS entry %q is not ref=state", entry)
		}

		state, reason, _ := strings.Cut(want, ":")
		cases = append(cases, expect{ref: ref, state: guestsetup.State(state), reason: guestsetup.Reason(reason)})
	}

	owner, _, _ := strings.Cut(repository, "/")
	access := &publicApplicationAccess{repository: repository}

	var (
		current  provider.Provider
		computes []string
		volumes  []string
		golden   workspace.Golden
	)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Minute)
		defer cancel()

		for _, compute := range computes {
			if current != nil {
				if _, err := current.Destroy(ctx, provider.InstanceName(compute)); err != nil {
					t.Logf("cleanup: destroy a workspace's VMM: %v", err)
				}
			}

			env.purgeTrashed(t, ctx, provider.InstanceName(compute))
		}

		for _, volume := range volumes {
			env.tidy(t, ctx, "snap", "purge", env.ceph.CachePool+"/"+volume)
			env.tidy(t, ctx, "rm", env.ceph.CachePool+"/"+volume)
			env.purgeTrashed(t, ctx, volume)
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

	// THE WORKSPACES' OWN NETWORK IS FULL, so a setup's pulls and installs reach what they need
	// as a workspace's own; the setup runs on no build network.
	s := newStack(t, overTheWire, withBackend(config.ProviderFirecracker, build), withWriteAccess(access),
		withConfigure(func(c *config.Config) {
			c.GitHub = &config.GitHubConfig{Org: owner, AppID: 12345, InstallationID: 67890}
			c.Server.Workspaces = &config.WorkspacesConfig{
				GoldenImages: []string{env.image}, BaseImage: env.image, MaxVCPU: 4, MaxMemory: 4 * config.GiB,
				Network: &config.WorkspaceNetwork{Egress: &config.TierEgress{Allow: []string{}},
					Level: config.EgressFull},
			}
		}))
	stop := s.run(t)
	defer stop()

	began := time.Now()

	g, _, err := s.alloc.RequestGoldenBuild(t.Context(), alloc.GoldenBuildRequest{
		Kind: workspace.GoldenBase, Image: env.image, VCPU: 4, Memory: 4 * config.GiB, RequestedBy: "e2e",
	})
	if err != nil {
		t.Fatalf("RequestGoldenBuild: %v", err)
	}

	golden = g
	computes = append(computes, g.BuilderCompute)

	waitUntilWithin(t, 15*time.Minute, "base golden "+g.ID+" to be published", func() bool {
		got, err := s.alloc.Golden(t.Context(), g.ID)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}

		golden = got

		if got.State == workspace.GoldenFailed {
			t.Fatalf("the base golden failed: %s", got.Detail)
		}

		return got.State == workspace.GoldenPublished
	})

	t.Logf("MEASURED: the base golden was built and published in %s", time.Since(began).Round(time.Second))

	waitUntilWithin(t, time.Minute, "the node's fingerprint for "+golden.Image, func() bool {
		known, err := s.alloc.NodeFingerprints(t.Context(), golden.FingerprintKey())
		if err != nil {
			t.Fatalf("read fingerprints: %v", err)
		}

		return known[s.node] == golden.Evidence.Fingerprint
	})

	ctl := s.scheduler.Workspaces()

	for i, tc := range cases {
		requested := time.Now()

		ws, err := ctl.Create(t.Context(), workspacectl.CreateRequest{
			Owner: "octocat", Organisation: owner, Repository: repository, Name: "b0-" + string(rune('a'+i)),
			By: "octocat", Ref: tc.ref,
		})
		if err != nil {
			t.Fatalf("%s: Create: %v", tc.ref, err)
		}

		computes, volumes = append(computes, ws.CurrentCompute), append(volumes, ws.Volume)

		if ws.GoldenID != golden.ID {
			t.Fatalf("%s: the workspace started from %s, not the base golden %s", tc.ref, ws.GoldenID, golden.ID)
		}

		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.ID+" to run", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateRunning
		})

		running := time.Since(requested)
		compute := workspaceIn(t, s, ws.ID).CurrentCompute
		sh := openGuestShell(t, s, compute)

		// WHAT ITS GUEST RECORDS, read where the guest keeps it, until it has ended.
		var rec guestsetup.Record

		waitUntilWithin(t, 25*time.Minute, "workspace "+ws.ID+"'s setup to end", func() bool {
			// THE RECORD BEHIND A MARKER: the terminal's output carries the command it echoed and
			// the prompt around what the guest printed, and only the printed line has the record
			// right after the marker (the echoed command has the format there).
			out, status := sh.output(`printf 'BILLET-SETUP-RECORD %s\n' "$(cat ` + guestsetup.StatusPath + `)"`)
			if status != 0 {
				return false
			}

			m := setupRecordLine.FindStringSubmatch(out)
			if m == nil {
				return false
			}

			if err := json.Unmarshal([]byte(m[1]), &rec); err != nil {
				t.Fatalf("%s: the guest's record %q does not read: %v", tc.ref, m[1], err)
			}

			return rec.State != guestsetup.StateRunning
		})

		// AND AS THE PLANE READS IT: the guest's own agent-state service, over the node's relay,
		// answers the record the guest wrote, whole. ASKED AGAIN UNTIL IT LISTENS: the guest
		// starts the service just after the setup's unit, without waiting for it, so the record
		// can be there a moment before the service answers, which the plane reads as no_service,
		// could-not-tell, and asks again (measured on ubuntu-01, 2026-12-07).
		var (
			answered guestsetup.Record
			lastErr  error
		)

		waitUntilWithin(t, 2*time.Minute, "workspace "+ws.ID+"'s setup to be answered over its stream", func() bool {
			stream, err := s.wire.OpenNodeStream(t.Context(), s.node, nodeapi.StreamOpen{
				Kind: nodeapi.StreamWorkspaceSetup, Compute: compute,
			})
			if err != nil {
				lastErr = err

				return false
			}

			answered, lastErr = guestsetup.ReadAnswer(stream)
			_ = stream.Close()

			return lastErr == nil
		})

		if answered != rec {
			t.Fatalf("%s: the guest's service answered %+v (last error %v), want its record %+v", tc.ref, answered,
				lastErr, rec)
		}

		t.Logf("MEASURED: workspace %s (%s, %s) ran %s after its create and its setup ended %s %s %s in %.0fs, at %s",
			ws.Name, ws.ID, tc.ref, running.Round(time.Second), rec.State, rec.Reason, rec.Step, rec.Seconds,
			rec.Commit)

		if err := rec.Check(); err != nil {
			t.Errorf("%s: the guest recorded what no guest of billet's writes: %v", tc.ref, err)
		}

		if rec.State != tc.state || rec.Reason != tc.reason {
			t.Errorf("%s: the setup ended %s %s, want %s %s", tc.ref, rec.State, rec.Reason, tc.state, tc.reason)
		}

		// A SETUP THAT FAILED LEAVES THE WORKSPACE RUNNING.
		if got := workspaceIn(t, s, ws.ID).State; got != workspace.StateRunning {
			t.Errorf("%s: after its setup the workspace is %s, want running", tc.ref, got)
		}

		// REMOVED BEFORE THE NEXT, so each case finds the host's room: a workspace is the base
		// golden's whole shape, and the host holds only a few (measured on ubuntu-01,
		// 2026-12-07: the third found none with two still running).
		if err := ctl.Remove(t.Context(), ws.ID, "e2e", false); err != nil {
			t.Fatalf("%s: remove the workspace: %v", tc.ref, err)
		}

		waitUntilWithin(t, 5*time.Minute, "workspace "+ws.ID+" to be destroyed", func() bool {
			return workspaceIn(t, s, ws.ID).State == workspace.StateDestroyed
		})
	}
}
