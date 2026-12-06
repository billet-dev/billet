package firecracker

import (
	"encoding/json"
	"os"
	"testing"
)

// LIST AND FIND NAME THE INTERFACE A JAIL RECORDED (#1483): a guest's tap as a bridge port, a workspace's
// veth as routed, which the node's egress host closes a guest on when nothing of its own names it; and a
// record that cannot be read fails the list, which must never answer short.
func TestListAndFindNameTheInterfaceAJailRecorded(t *testing.T) {
	h := newHarness(t)
	h.launch(t)

	j := h.p.jailFor(theInstance)

	res, err := resourcesOf(j)
	if err != nil || res.Tap == "" {
		t.Fatalf("the launched jail records no tap: %+v, %v", res, err)
	}

	check := func(want string, routed bool) {
		t.Helper()

		instances, err := h.p.List(t.Context())
		if err != nil {
			t.Fatalf("List: %v", err)
		}

		if len(instances) != 1 || instances[0].Interface != want || instances[0].InterfaceRouted != routed {
			t.Fatalf("List = %+v, want one instance on %q routed %t", instances, want, routed)
		}

		inst, ok, err := h.p.Find(t.Context(), theInstance)
		if err != nil || !ok || inst.Interface != want || inst.InterfaceRouted != routed {
			t.Fatalf("Find = %+v, %t, %v, want it on %q routed %t", inst, ok, err, want, routed)
		}
	}

	check(res.Tap, false)

	res.Workspace = &workspaceRecord{Link: "bw-9"}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(j.resourceFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	check("bw-9", true)

	// A RECORD THAT CANNOT BE READ FAILS THE LIST, never an instance listed without it: whether it runs is
	// read from it too (runState), and a list missing it would answer short.
	if err := os.WriteFile(j.resourceFile(), []byte("not a record"), 0o600); err != nil {
		t.Fatal(err)
	}

	if instances, err := h.p.List(t.Context()); err == nil {
		t.Fatalf("List over a jail whose record cannot be read answered %+v, want an error", instances)
	}
}
