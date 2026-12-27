package firecracker

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A CHANGE OF THE HOST'S NETWORKS PUTS THE RULES AROUND RUNNING WORKSPACES BACK AT ONCE (#1467), as
// the sweep would: when the networks read now are not those last written, or a notice was lost,
// which is could-not-tell; never for a notice that changed nothing they refuse.
func TestAHostNetworksChangeRewritesTheRulesOnlyWhenItMatters(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		lost     bool
		stale    bool
		rewrites bool
		// jailless takes the workspace's jail from under it, its VMM running (#2574).
		jailless bool
	}{
		{"nothing they refuse changed", false, false, false, false},
		{"a notice lost", true, false, true, false},
		{"the networks changed", false, true, true, false},
		{"the networks changed around one with no jail", false, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h, w, _ := workspaceHarness(t)
			want := publishWorkspaceGolden(t, h)

			if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
				t.Fatalf("Restore: %v", err)
			}

			h.p.hostRulesMu.Lock()
			written := h.p.onLinkApplied
			if tc.stale {
				h.p.onLinkApplied = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}
			}
			h.p.hostRulesMu.Unlock()

			if written == nil {
				t.Fatal("a restore wrote the host's rules recording no networks, so this proves nothing")
			}

			if tc.jailless {
				if err := os.RemoveAll(h.p.jailFor(theInstance).dir()); err != nil {
					t.Fatal(err)
				}

				h.p.cgroupStateFn = h.p.cgroupStateOf
				cgroupSaying(t, filepath.Join(cgroupBaseOf(t, h), h.p.execName, theInstance), "populated 1\n")
			}

			w.mu.Lock()
			w.host, w.events = nil, nil
			w.mu.Unlock()

			h.p.hostNetworksChanged(t.Context(), tc.lost)

			if got := w.at("host rules") >= 0; got != tc.rewrites {
				t.Fatalf("the host's rules were rewritten: %t, want %t: %q", got, tc.rewrites, w.events)
			}
		})
	}
}

// THE WATCH CARRIES A NOTICE TO THE REWRITE, and ends with its context.
func TestTheHostNetworksWatchCarriesANoticeToTheRewrite(t *testing.T) {
	t.Parallel()

	h, w, _ := workspaceHarness(t)
	want := publishWorkspaceGolden(t, h)

	if _, err := restoreWorkspace(t, h, aWorkspaceSpec(t), want); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	w.mu.Lock()
	w.host, w.events = nil, nil
	w.mu.Unlock()

	h.p.watchNetworks = func(ctx context.Context, changed func(bool)) error {
		changed(true)
		<-ctx.Done()

		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)
		h.p.WatchHostNetworks(ctx)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for w.at("host rules") < 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	<-done

	if w.at("host rules") < 0 {
		t.Fatalf("a lost notice put no host rules back: %q", w.events)
	}
}

// A HOST THAT RUNS NO WORKSPACE WATCHES NOTHING: no range, no watch.
func TestAHostWithNoWorkspaceRangeWatchesNothing(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	h.p.watchNetworks = func(context.Context, func(bool)) error {
		t.Error("a host with no workspace range watched its networks")

		return nil
	}

	h.p.WatchHostNetworks(t.Context())
}
