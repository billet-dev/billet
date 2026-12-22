package ceph

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/billet-dev/billet/internal/config"
)

// threeHosts is what a cluster of three hosts answers, each with a monitor, a manager, an MDS and an OSD,
// cut to what the judgement reads from Ceph 20.2.0's own answers (2026-12-22).
func threeHosts() map[string]string {
	daemons := `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h3"}]`

	return map[string]string{
		"osd dump": `{"pools":[` +
			`{"pool":1,"pool_name":"cephfs.homes.meta","type":1,"size":3,"min_size":2,"crush_rule":0},` +
			`{"pool":2,"pool_name":"cephfs.homes.data","type":1,"size":3,"min_size":2,"crush_rule":0}]}`,
		"osd crush rule dump": `[{"rule_id":0,"rule_name":"replicated_rule","type":1,"steps":[` +
			`{"op":"take","item":-1,"item_name":"default"},{"op":"chooseleaf_firstn","num":0,"type":"host"},{"op":"emit"}]},` +
			`{"rule_id":1,"rule_name":"byosd","type":1,"steps":[` +
			`{"op":"take","item":-1,"item_name":"default"},{"op":"choose_firstn","num":0,"type":"osd"},{"op":"emit"}]},` +
			`{"rule_id":2,"rule_name":"byclass","type":1,"steps":[` +
			`{"op":"take","item":-2,"item_name":"default~hdd"},{"op":"chooseleaf_firstn","num":0,"type":"host"},{"op":"emit"}]}]`,
		"osd tree": `{"nodes":[{"id":-1,"name":"default","type":"root","type_id":11,"children":[-7,-5,-3]},` +
			`{"id":-3,"name":"h1","type":"host","type_id":1,"children":[0]},` + treeOSD(0) + `,` +
			`{"id":-5,"name":"h2","type":"host","type_id":1,"children":[1]},` + treeOSD(1) + `,` +
			`{"id":-7,"name":"h3","type":"host","type_id":1,"children":[2]},` + treeOSD(2) + `],"stray":[]}`,
		"osd metadata": `[{"id":0,"hostname":"h1"},{"id":1,"hostname":"h2"},{"id":2,"hostname":"h3"}]`,
		"mon metadata": daemons,
		"mds metadata": daemons,
		"mgr metadata": daemons,
		"mgr dump":     `{"available":true,"active_name":"h1","standbys":[{"name":"h2"},{"name":"h3"}]}`,
		"quorum_status": `{"quorum_names":["h1","h2","h3"],` +
			`"monmap":{"mons":[{"name":"h1"},{"name":"h2"},{"name":"h3"}]}}`,
		"fs dump": `{"standbys":[{"name":"h1","state":"up:standby"},{"name":"h3","state":"up:standby"}],` +
			`"filesystems":[{"id":1,"mdsmap":{"fs_name":"homes","info":{"gid_4278":{"name":"h2","rank":0,"state":"up:active"}}}}]}`,
		"status": `{"pgmap":{"num_pgs":41,"pgs_by_state":[{"state_name":"active+clean","count":40},` +
			`{"state_name":"active+clean+scrubbing","count":1}]}}`,
	}
}

func treeOSD(id int) string {
	return fmt.Sprintf(`{"id":%d,"device_class":"hdd","name":"osd.%d","type":"osd","type_id":0,"crush_weight":0.00099,`+
		`"status":"up","reweight":1}`, id, id)
}

// hostLossOf judges a cluster answering as answers does.
func hostLossOf(t *testing.T, answers map[string]string) HomesHostLoss {
	t.Helper()

	f := newHomesFake()
	for key, out := range answers {
		f.answer[key] = reply{out: []byte(out)}
	}

	return newTestHomes(t, f).HostLoss(t.Context())
}

// A CLUSTER WHOSE POOLS, MONITORS, MDS AND MANAGERS EACH OUTLIVE ANY ONE HOST is said to: nothing lost, nothing
// stopped and nothing unread.
func TestHomesOnThreeWholeHostsOutliveAnyOne(t *testing.T) {
	t.Parallel()

	loss := hostLossOf(t, threeHosts())
	if len(loss.Lost) != 0 || len(loss.Stopped) != 0 || loss.Unread != nil {
		t.Errorf("three whole hosts: %+v", loss)
	}

	want := []HomesPoolCopies{{"cephfs.homes.meta", 3, 2, "host"}, {"cephfs.homes.data", 3, 2, "host"}}
	if !slices.Equal(loss.Pools, want) {
		t.Errorf("pools %+v, want %+v", loss.Pools, want)
	}
}

// EACH THING A HOST'S LOSS WOULD TAKE IS NAMED, and what could not be told is said apart from both.
func TestWhatLosingAHostWouldTakeIsNamed(t *testing.T) {
	t.Parallel()

	const (
		meta = `"pool_name":"cephfs.homes.meta","type":1,"size":3,"min_size":2,"crush_rule":0`
		data = `"pool_name":"cephfs.homes.data","type":1,"size":3,"min_size":2,"crush_rule":0`
	)

	for name, c := range map[string]struct {
		// in, old and new are an answer's edit, old there exactly once.
		in, old, new string
		// lost, stopped and unread are what each says; empty is nothing said.
		lost, stopped, unread string
	}{
		"one copy of the metadata": {
			in: "osd dump", old: meta, new: strings.Replace(meta, `"size":3,"min_size":2`, `"size":1,"min_size":1`, 1),
			lost: "the pool cephfs.homes.meta keeps one copy",
		},
		"one copy under a rule not judged": {
			in: "osd dump", old: data, new: strings.Replace(data, `"size":3,"min_size":2,"crush_rule":0`,
				`"size":1,"min_size":1,"crush_rule":9`, 1),
			lost: "the pool cephfs.homes.data keeps one copy",
		},
		"copies on different drives": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":1`, 1),
			lost: "cephfs.homes.data keeps its 3 copies on different drives",
		},
		"two copies that both must serve": {
			in: "osd dump", old: data, new: strings.Replace(data, `"size":3`, `"size":2`, 1),
			stopped: "cephfs.homes.data would keep 1 of its copies and serves only with 2",
		},
		"a class's rule": {in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":2`, 1)},
		"an erasure-coded pool": {
			in: "osd dump", old: data, new: strings.Replace(data, `"type":1`, `"type":3`, 1),
			unread: "cephfs.homes.data is not a replicated one",
		},
		"a pool not described": {
			in: "osd dump", old: data, new: strings.Replace(data, `"min_size":2,`, ``, 1),
			unread: "does not say how the pool cephfs.homes.data is kept",
		},
		"a rule not listed": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":9`, 1),
			unread: "CRUSH rule 9 is not listed",
		},
		"a rule of another shape": {
			in: "osd crush rule dump", old: `{"op":"chooseleaf_firstn","num":0,"type":"host"},{"op":"emit"}]},{"rule_id":1`,
			new:    `{"op":"chooseleaf_firstn","num":1,"type":"host"},{"op":"emit"}]},{"rule_id":1`,
			unread: "is not one `ceph osd crush rule create-replicated` writes",
		},
		"two buckets on one machine": {
			in: "osd metadata", old: `{"id":1,"hostname":"h2"}`, new: `{"id":1,"hostname":"h1"}`,
			unread: "the host h1 is under two of the CRUSH map's host buckets",
		},
		"an OSD of no known host": {
			in: "osd metadata", old: `{"id":1,"hostname":"h2"}`, new: `{"id":1}`,
			unread: "the host of osd.1 is not listed",
		},
		"drives down on one host": {
			in: "osd tree", old: treeOSD(2), new: strings.Replace(treeOSD(2), `"up"`, `"down"`, 1),
			stopped: "would keep 1 of its copies and serves only with 2",
		},
		"drives out on one host": {
			in: "osd tree", old: treeOSD(2), new: strings.Replace(treeOSD(2), `"reweight":1`, `"reweight":0`, 1),
			stopped: "would keep 1 of its copies and serves only with 2",
		},
		"drives up on one host alone": {
			in: "osd tree", old: `"children":[-7,-5,-3]`, new: `"children":[-3]`,
			lost: "has drives up on one host alone",
		},
		"copies missing now": {
			in: "status", old: `"active+clean+scrubbing"`, new: `"active+undersized"`,
			unread: "40 of 41 placement groups are active and clean",
		},
		"two monitors on one host": {
			in: "mon metadata", old: `{"name":"h2","hostname":"h2"}`, new: `{"name":"h2","hostname":"h1"}`,
			stopped: "without h1, 1 of the cluster's 3 monitors would be left",
		},
		"a monitor out of quorum": {
			in: "quorum_status", old: `"quorum_names":["h1","h2","h3"]`, new: `"quorum_names":["h1","h2"]`,
			stopped: "without h1, 1 of the cluster's 3 monitors would be left",
		},
		"no standby MDS on another host": {
			in: "fs dump", old: `{"name":"h1","state":"up:standby"},{"name":"h3","state":"up:standby"}`, new: ``,
			stopped: "h2 runs 1 active MDS, and 0 on other hosts",
		},
		"every standby MDS beside the active one": {
			in: "mds metadata", old: `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h3"}]`,
			new:     `[{"name":"h1","hostname":"h2"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h2"}]`,
			stopped: "h2 runs 1 active MDS, and 0 on other hosts",
		},
		"no MDS serving the homes": {
			in: "fs dump", old: `"up:active"`, new: `"up:replay"`,
			unread: "no MDS is active for the volume homes now",
		},
		"one manager": {
			in: "mgr dump", old: `[{"name":"h2"},{"name":"h3"}]`, new: `[]`,
			stopped: "h1 runs the only manager",
		},
		"every manager on one host": {
			in: "mgr metadata", old: `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h3"}]`,
			new:     `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h1"},{"name":"h3","hostname":"h1"}]`,
			stopped: "h1 runs the only manager",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answers := threeHosts()
			if n := strings.Count(answers[c.in], c.old); n != 1 {
				t.Fatalf("the edit's %q is in %q %d times", c.old, c.in, n)
			}

			answers[c.in] = strings.Replace(answers[c.in], c.old, c.new, 1)
			loss := hostLossOf(t, answers)

			unread := ""
			if loss.Unread != nil {
				unread = loss.Unread.Error()
			}

			for _, said := range []struct{ of, got, want string }{
				{"lost", strings.Join(loss.Lost, "\n"), c.lost},
				{"stopped", strings.Join(loss.Stopped, "\n"), c.stopped},
				{"unread", unread, c.unread},
			} {
				if (said.want == "") != (said.got == "") || !strings.Contains(said.got, said.want) {
					t.Errorf("%s says %q, want %q", said.of, said.got, said.want)
				}
			}
		})
	}
}

// AN ANSWER THAT CANNOT BE READ IS NEVER A CLUSTER THAT OUTLIVES A HOST, whichever one it is.
func TestAHostLossNotReadIsNeverSurvivable(t *testing.T) {
	t.Parallel()

	for _, key := range append(slices.Sorted(func(yield func(string) bool) {
		for k := range threeHosts() {
			if !yield(k) {
				return
			}
		}
	}), "fs ls", "mon dump") {
		for label, out := range map[string]string{"refused": "", "not json": "HEALTH_OK", "null": "null"} {
			t.Run(key+" "+label, func(t *testing.T) {
				t.Parallel()

				f := newHomesFake()
				for k, out := range threeHosts() {
					f.answer[k] = reply{out: []byte(out)}
				}

				f.answer[key] = reply{out: []byte(out)}
				if label == "refused" {
					f.answer[key] = reply{err: cacheExitError{code: exitEACCES, message: "EACCES"}}
				}

				if loss := newTestHomes(t, f).HostLoss(t.Context()); loss.Unread == nil {
					t.Errorf("%s: judged %+v with nothing unread", label, loss)
				}
			})
		}
	}
}

// TestRealHomesHostLoss judges a real cluster, by its ceph.conf, volume and identity, and logs what it said:
// the operator of the run compares it with what they built.
func TestRealHomesHostLoss(t *testing.T) {
	conf := os.Getenv("BILLET_TEST_HOMES_HOST_LOSS_CONF")
	if conf == "" {
		t.Skip("set BILLET_TEST_HOMES_HOST_LOSS_CONF to a throwaway cluster's ceph.conf, holding a volume `homes`, " +
			"with client.ro's keyring beside it")
	}

	h, err := NewHomes(config.CephFSHomesConfig{FS: "homes", Group: "billet", User: "ro", ConfPath: conf,
		KeyringPath: strings.TrimSuffix(conf, ".conf") + ".client.ro.keyring", Size: config.GiB}, homesDeployment)
	if err != nil {
		t.Fatal(err)
	}

	loss := h.HostLoss(t.Context())
	t.Logf("pools %+v\nlost %q\nstopped %q\nunread %v", loss.Pools, loss.Lost, loss.Stopped, loss.Unread)

	if len(loss.Pools) == 0 {
		t.Error("no pool was judged")
	}
}
