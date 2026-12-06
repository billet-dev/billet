//go:build linux

package realsandbox

import (
	"slices"
	"strings"
	"testing"
)

// ONLY AN IMAGE THE RUNS MADE AND MAPPED IS UNMAPPED, in the order the calls were made:
// by its spec, on the cluster it was made on, as often as it was mapped, with its last
// map's identity. A snapshot's map, an image no call made or made on another cluster,
// an image made by a call that did not end well, an image taken from its name after
// its map, a map that failed, and a call not read are never undone.
func TestOnlyWhatTheRunsMadeAndMappedIsUnmapped(t *testing.T) {
	t.Parallel()

	ended := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, done: true, call: call}
	}
	running := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, ran: true, call: call}
	}
	failed := func(name string, call rbdCall) recordedCall {
		call.understood = true

		return recordedCall{name: name, done: true, status: 1, call: call}
	}

	// THE NAMES ARE THE ORDER: the plan reads them sorted, whatever order they come in.
	plan := planUnmaps([]recordedCall{
		ended("call.09", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "last"}}),
		ended("call.01", rbdCall{created: "cache/billet-a"}),
		running("call.02", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "first"}}),
		failed("call.03", rbdCall{mapped: "cache/billet-a", identity: []string{"--id", "failed"}}),
		failed("call.10", rbdCall{created: "cache/billet-b"}),
		ended("call.11", rbdCall{mapped: "cache/billet-b"}),
		running("call.12", rbdCall{created: "cache/billet-c"}),
		ended("call.13", rbdCall{mapped: "cache/billet-c"}),
		ended("call.14", rbdCall{mapped: "cache/prod-volume"}),
		ended("call.15", rbdCall{mapped: "images/g@1"}),
		{name: "call.16"},
		ended("call.20", rbdCall{created: "cache/billet-d", conf: "/tmp/a.conf"}),
		ended("call.21", rbdCall{mapped: "cache/billet-d", conf: "/etc/ceph/ceph.conf"}),
		ended("call.30", rbdCall{created: "cache/billet-e"}),
		ended("call.31", rbdCall{mapped: "cache/billet-e"}),
		ended("call.32", rbdCall{removed: "cache/billet-e"}),
		ended("call.40", rbdCall{mapped: "cache/billet-f"}),
		ended("call.41", rbdCall{created: "cache/billet-f"}),
		ended("call.50", rbdCall{created: "cache/billet-g"}),
		ended("call.51", rbdCall{removed: "cache/billet-g", renamed: "cache/golden-g"}),
		ended("call.52", rbdCall{mapped: "cache/golden-g", identity: []string{"--id", "g"}}),
	})

	want := map[string]unmap{
		"cache/billet-a": {identity: []string{"--id", "last"}, maps: 2},
		"cache/golden-g": {identity: []string{"--id", "g"}, maps: 1},
	}

	if len(plan.unmap) != len(want) {
		t.Errorf("unmaps %+v, want %+v", plan.unmap, want)
	}

	for spec, w := range want {
		if got := plan.unmap[spec]; got.maps != w.maps || !slices.Equal(got.identity, w.identity) {
			t.Errorf("unmaps %s as %+v, want %+v", spec, got, w)
		}
	}

	report := strings.Join(plan.report, "\n")
	for _, says := range []string{"call.11: ", "call.13: ", "call.14: ", "call.15: a map of the snapshot",
		"call.16: a call this teardown does not read", "call.21: ", "cache/billet-e: mapped by a run and then taken",
		"call.40: "} {
		if !strings.Contains(report, says) {
			t.Errorf("the report does not say %q:\n%s", says, report)
		}
	}
}
