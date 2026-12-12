package ceph

import "testing"

// A CLIENT GIVEN A DEPLOYMENT RECORDS FOR IT, WHATEVER ITS OWNERS SAY (#1518): a probe's root-disk
// store, claimed under the probe's identity so the node's sweep leaves its microVM, records its
// discards for the node's deployment, whose purge deletes them.
func TestAGivenDeploymentIsTheOneADiscardIsRecordedFor(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		opts []Option
		want string
	}{
		"given":            {opts: []Option{WithClaimOwner("probehash/node-1/root-disks"), WithDeployment("real")}, want: "real"},
		"a map owner":      {opts: []Option{WithMapOwner("dep-a/node-1")}, want: "dep-a"},
		"a claim owner":    {opts: []Option{WithClaimOwner("dep-b/node-1/root-disks")}, want: "dep-b"},
		"none":             {want: ""},
		"not a deployment": {opts: []Option{WithDeployment("a.b")}, want: ""},
	} {
		client, err := New(valid(), append([]Option{WithBinary("/usr/bin/rbd"), WithCephBinary("/usr/bin/ceph")},
			c.opts...)...)
		if err != nil {
			t.Fatalf("%s: New: %v", name, err)
		}

		if got := client.discardOwner(); got != c.want {
			t.Errorf("%s: discardOwner = %q, want %q", name, got, c.want)
		}
	}
}
