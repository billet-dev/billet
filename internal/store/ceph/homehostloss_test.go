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
			`{"pool":2,"pool_name":"cephfs.homes.data","type":1,"size":3,"min_size":2,"crush_rule":0}],` +
			`"flags_set":["sortbitwise"],"crush_node_flags":{},"device_class_flags":{},` +
			`"osds":[{"osd":0,"state":["exists","up"]}]}`,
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
		"mgr dump":     `{"available":true,"active_name":"h1","standbys":[` + standbyMgr("h2") + `,` + standbyMgr("h3") + `]}`,
		"quorum_status": `{"quorum_names":["h1","h2","h3"],` +
			`"monmap":{"election_strategy":1,"disallowed_leaders":"","stretch_mode":false,"mons":[{"name":"h1"},{"name":"h2"},{"name":"h3"}]}}`,
		"fs dump": `{"standbys":[{"name":"h1","rank":-1,"state":"up:standby","join_fscid":-1},` +
			`{"name":"h3","rank":-1,"state":"up:standby","join_fscid":-1}],` +
			`"filesystems":[{"id":1,"mdsmap":{"fs_name":"homes","max_mds":1,"in":[0],"failed":[],"damaged":[],` +
			`"flags_state":{"joinable":true,"refuse_standby_for_another_fs":false},"info":{"gid_4278":{"name":"h2","rank":0,"state":"up:active"}}}}]}`,
		"status": `{"pgmap":{"num_pgs":41,"pgs_by_state":[{"state_name":"active+clean","count":40},` +
			`{"state_name":"active+clean+scrubbing","count":1}]}}`,
	}
}

func treeOSD(id int) string {
	return fmt.Sprintf(`{"id":%d,"device_class":"hdd","name":"osd.%d","type":"osd","type_id":0,"crush_weight":0.00099,`+
		`"status":"up","reweight":1}`, id, id)
}

func downOSD(id int) string {
	return strings.Replace(treeOSD(id), `"status":"up","reweight":1`, `"status":"down","reweight":0`, 1)
}

func standbyMgr(name string) string {
	return `{"name":"` + name + `","available_modules":[{"name":"status","can_run":true},{"name":"volumes","can_run":true}]}`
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
	if !loss.Judged || len(loss.Lost) != 0 || len(loss.Stopped) != 0 || loss.Unread != nil {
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
		meta     = `"pool_name":"cephfs.homes.meta","type":1,"size":3,"min_size":2,"crush_rule":0`
		data     = `"pool_name":"cephfs.homes.data","type":1,"size":3,"min_size":2,"crush_rule":0`
		standbys = `{"name":"h1","rank":-1,"state":"up:standby","join_fscid":-1},` +
			`{"name":"h3","rank":-1,"state":"up:standby","join_fscid":-1}`
	)

	for name, c := range map[string]struct {
		// in, old and new are an answer's edit, old there exactly once.
		in, old, new string
		// also is more edits, each an old and a new, of the answer named last (a word with no brace or quote).
		also []string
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
		"a rule by drives, each on a host of its own": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":1`, 1),
		},
		"a rule by drives, two of them on one host": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":1`, 1),
			also:    []string{"osd metadata", `{"id":1,"hostname":"h2"}`, `{"id":1,"hostname":"h1"}`},
			stopped: "cephfs.homes.data may be left 1 of the 3 copies it keeps now", unread: "the pool cephfs.homes.meta",
		},
		"a rule by drives, one host's": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":1`, 1),
			also: []string{"osd metadata", `[{"id":0,"hostname":"h1"},{"id":1,"hostname":"h2"},{"id":2,"hostname":"h3"}]`,
				`[{"id":0,"hostname":"h1"},{"id":1,"hostname":"h1"},{"id":2,"hostname":"h1"}]`},
			lost: "one host may hold every copy the pool cephfs.homes.data keeps", unread: "the pool cephfs.homes.meta",
		},
		"a class only one host has": {
			in: "osd dump", old: data, new: strings.Replace(data, `"crush_rule":0`, `"crush_rule":2`, 1),
			also: []string{"osd tree", treeOSD(1), strings.Replace(treeOSD(1), `"hdd"`, `"ssd"`, 1),
				treeOSD(2), strings.Replace(treeOSD(2), `"hdd"`, `"ssd"`, 1)},
			lost: "one host may hold every copy the pool cephfs.homes.data keeps",
		},
		"a child not listed": {
			in: "osd tree", old: `"children":[-7,-5,-3]`, new: `"children":[-9,-7,-5,-3]`,
			unread: "does not list -9, which it puts under default",
		},
		"a tree that turns on itself": {
			in: "osd tree", old: `"children":[2]`, new: `"children":[2,-1]`, unread: "reaches default twice",
		},
		"a bucket under two": {
			in: "osd tree", old: `"children":[2]`, new: `"children":[2,1]`, unread: "twice",
		},
		"a balancer's weight set": {
			in: "osd tree", old: `"name":"osd.1",`, new: `"name":"osd.1","pool_weights":{"-1":0.5},`,
			unread: "a balancer's weight set",
		},
		"a stretch pool": {
			in: "osd dump", old: data, new: data + `,"is_stretch_pool":true`, unread: "cephfs.homes.data is a stretch pool",
		},
		// FOUR DRIVES DOWN OUTSIDE EVERY BUCKET, so the pools' own copies are as before.
		"too few drives up without a host": {
			in: "osd tree", old: `],"stray":[]`, new: `,` + downOSD(3) + `,` + downOSD(4) + `,` + downOSD(5) + `,` + downOSD(6) +
				`],"stray":[]`,
			unread: "without h1, 2 of the cluster's 7 drives would be up",
		},
		"a frozen standby": {
			in: "fs dump", old: `"join_fscid":-1},{`, new: `"join_fscid":-1,"flags":1},{`, unread: "mds.h1 is frozen",
		},
		"a frozen active": {
			in: "fs dump", old: `"state":"up:active"}`, new: `"state":"up:active","flags":1}`, unread: "mds.h2 is frozen",
		},
		"a rank being given up": {
			in: "fs dump", old: `"in":[0]`, new: `"in":[0,1]`, unread: "just the MDSes it asks for",
		},
		"another volume's standby-replay beside the homes' active": {
			in: "fs dump", old: standbys, new: `{"name":"h1","rank":-1,"state":"up:standby","join_fscid":-1}`,
			also: []string{"fs dump", `"filesystems":[`, `"filesystems":[{"id":2,"mdsmap":{"fs_name":"x","max_mds":1,"in":[0],` +
				`"info":{"gid_8":{"name":"h1","rank":0,"state":"up:active"},` +
				`"gid_9":{"name":"h3","rank":0,"state":"up:standby-replay"}}}},`,
				"mds metadata", `{"name":"h3","hostname":"h3"}`, `{"name":"h3","hostname":"h2"}`},
			stopped: "h2 runs MDSes that need 2 standbys to take over, and other hosts have 1",
		},
		"nodown on the cluster": {
			in: "osd dump", old: `["sortbitwise"]`, new: `["nodown","sortbitwise"]`, stopped: "set on the cluster",
		},
		"nodown on a bucket": {
			in: "osd dump", old: `"crush_node_flags":{}`, new: `"crush_node_flags":{"h2":["nodown"]}`, stopped: "set on h2",
		},
		"nodown on a class": {
			in: "osd dump", old: `"device_class_flags":{}`, new: `"device_class_flags":{"hdd":["nodown"]}`,
			stopped: "set on hdd",
		},
		"nodown on an OSD": {
			in: "osd dump", old: `["exists","up"]`, new: `["exists","nodown","up"]`, stopped: "set on an OSD",
		},
		"a leader disallowed": {
			in: "quorum_status", old: `"disallowed_leaders":""`, new: `"disallowed_leaders":"h2"`,
			unread: "leaders disallowed",
		},
		"stretch mode": {
			in: "quorum_status", old: `"stretch_mode":false`, new: `"stretch_mode":true`, unread: "stretch mode",
		},
		"a rank short":    {in: "fs dump", old: `"max_mds":1`, new: `"max_mds":2`, unread: "just the MDSes it asks for"},
		"a rank failed":   {in: "fs dump", old: `"failed":[]`, new: `"failed":[0]`, unread: "just the MDSes it asks for"},
		"no MDS may join": {in: "fs dump", old: `"joinable":true`, new: `"joinable":false`, unread: "let an MDS join"},
		"standbys of another file system, refused": {
			in: "fs dump", old: `"refuse_standby_for_another_fs":false`, new: `"refuse_standby_for_another_fs":true`,
			also:    []string{"fs dump", `"join_fscid":-1},{`, `"join_fscid":7},{`, `"join_fscid":-1}]`, `"join_fscid":7}]`},
			stopped: "h2 runs MDSes that need 1 standbys to take over, and other hosts have 0",
		},
		"standbys of the homes, others refused": {
			in: "fs dump", old: `"refuse_standby_for_another_fs":false`, new: `"refuse_standby_for_another_fs":true`,
			also: []string{"fs dump", `"join_fscid":-1},{`, `"join_fscid":1},{`, `"join_fscid":-1}]`, `"join_fscid":7}]`},
		},
		"standbys not heard from": {
			in: "fs dump", old: `"join_fscid":-1},{`, new: `"join_fscid":-1,"laggy_since":"2026"},{`,
			also:    []string{"fs dump", `"join_fscid":-1}]`, `"join_fscid":-1,"laggy_since":"2026"}]`},
			stopped: "h2 runs MDSes that need 1 standbys to take over, and other hosts have 0",
		},
		"a standby-replay of the homes' rank": {
			in: "fs dump", old: standbys, new: ``,
			also: []string{"fs dump", `"state":"up:active"}`,
				`"state":"up:active"},"gid_9":{"name":"h3","rank":0,"state":"up:standby-replay"}`},
		},
		"another volume's MDS alone on a host": {
			in: "fs dump", old: standbys, new: `{"name":"h1","rank":-1,"state":"up:standby","join_fscid":-1}`,
			also: []string{"fs dump", `"filesystems":[`, `"filesystems":[{"id":2,"mdsmap":{"fs_name":"x","max_mds":1,"in":[0],` +
				`"info":{"gid_9":{"name":"h3","rank":0,"state":"up:active"}}}},`,
				"mds metadata", `{"name":"h1","hostname":"h1"}`, `{"name":"h1","hostname":"h3"}`},
		},
		"another volume's MDS beside the homes'": {
			in: "fs dump", old: standbys, new: `{"name":"h1","rank":-1,"state":"up:standby","join_fscid":-1}`,
			also: []string{"fs dump", `"filesystems":[`, `"filesystems":[{"id":2,"mdsmap":{"fs_name":"x","max_mds":1,"in":[0],` +
				`"info":{"gid_9":{"name":"h3","rank":0,"state":"up:active"}}}},`,
				"mds metadata", `{"name":"h3","hostname":"h3"}`, `{"name":"h3","hostname":"h2"}`},
			stopped: "h2 runs MDSes that need 2 standbys to take over, and other hosts have 1",
		},
		"a manager that cannot serve homes": {
			in: "mgr dump", old: standbyMgr("h3"), new: strings.Replace(standbyMgr("h3"), `"volumes","can_run":true`,
				`"volumes","can_run":false`, 1), unread: "mgr.h3 is not said to be able to run the volumes module",
		},
		"a manager of no known host": {
			in: "mgr metadata", old: `{"name":"h2","hostname":"h2"}`, new: `{"name":"h2"}`,
			unread: "the host of mgr.h2 is not listed",
		},
		"no manager available": {in: "mgr dump", old: `"available":true`, new: `"available":false`, unread: "no manager"},
		"two copies that both must serve": {
			in: "osd dump", old: data, new: strings.Replace(data, `"size":3`, `"size":2`, 1),
			stopped: "cephfs.homes.data may be left 1 of the 2 copies it keeps now, and serves only with 2",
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
			stopped: "may be left 1 of the 2 copies it keeps now",
		},
		"drives out on one host": {
			in: "osd tree", old: treeOSD(2), new: strings.Replace(treeOSD(2), `"reweight":1`, `"reweight":0`, 1),
			stopped: "may be left 1 of the 2 copies it keeps now",
		},
		"drives up on one host alone": {
			in: "osd tree", old: `"children":[-7,-5,-3]`, new: `"children":[-3]`,
			lost: "one host may hold every copy",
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
			in: "fs dump", old: standbys, new: ``,
			stopped: "h2 runs MDSes that need 1 standbys to take over, and other hosts have 0",
		},
		"every standby MDS beside the active one": {
			in: "mds metadata", old: `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h3"}]`,
			new:     `[{"name":"h1","hostname":"h2"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h2"}]`,
			stopped: "h2 runs MDSes that need 1 standbys to take over, and other hosts have 0",
		},
		"no MDS serving the homes": {
			in: "fs dump", old: `"up:active"`, new: `"up:replay"`,
			unread: "does not have just the MDSes it asks for active now",
		},
		"one manager": {
			in: "mgr dump", old: standbyMgr("h2") + `,` + standbyMgr("h3"), new: ``,
			stopped: "every manager is on h1",
		},
		"every manager on one host": {
			in: "mgr metadata", old: `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h2"},{"name":"h3","hostname":"h3"}]`,
			new:     `[{"name":"h1","hostname":"h1"},{"name":"h2","hostname":"h1"},{"name":"h3","hostname":"h1"}]`,
			stopped: "every manager is on h1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			answers, in := threeHosts(), c.in

			edit := func(old, now string) {
				if n := strings.Count(answers[in], old); n != 1 {
					t.Fatalf("the edit's %q is in %q %d times", old, in, n)
				}

				answers[in] = strings.Replace(answers[in], old, now, 1)
			}

			edit(c.old, c.new)

			for more := c.also; len(more) > 0; {
				if _, named := answers[more[0]]; named {
					in, more = more[0], more[1:]

					continue
				}

				edit(more[0], more[1])
				more = more[2:]
			}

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

// WHAT DECIDES THE CHECK IS ASKED FIRST: the judgement is advisory, and a cluster slow to answer it takes no time
// from the rest.
func TestTheCheckAsksOfAHostsLossLast(t *testing.T) {
	t.Parallel()

	f := newHomesFake()
	if _, err := newTestHomes(t, f).Check(t.Context()); err != nil {
		t.Fatal(err)
	}

	first, last := -1, -1

	for i, args := range f.calls {
		switch key := strings.Join(args[slices.Index(args, "json")+1:], " "); {
		case threeHosts()[key] != "" && first < 0:
			first = i
		case strings.HasPrefix(key, "fs subvolume"), strings.HasPrefix(key, "auth "):
			last = i
		}
	}

	if first < 0 || last < 0 || first < last {
		t.Errorf("a host's loss was first asked at %d, and what decides the check last at %d", first, last)
	}
}

// TestRealHomesHostLoss judges a real cluster of a layout the run built, which BILLET_TEST_HOMES_HOST_LOSS_WANT says
// what it should name of: any of `lost`, `stopped` and `unread`, or `nothing`.
func TestRealHomesHostLoss(t *testing.T) {
	conf, want := os.Getenv("BILLET_TEST_HOMES_HOST_LOSS_CONF"), os.Getenv("BILLET_TEST_HOMES_HOST_LOSS_WANT")
	if conf == "" || want == "" {
		t.Skip("set BILLET_TEST_HOMES_HOST_LOSS_CONF to a throwaway cluster's ceph.conf, holding a volume `homes`, " +
			"with client.ro's keyring beside it, and BILLET_TEST_HOMES_HOST_LOSS_WANT to what its layout should name")
	}

	h, err := NewHomes(config.CephFSHomesConfig{FS: "homes", Group: "billet", User: "ro", ConfPath: conf,
		KeyringPath: strings.TrimSuffix(conf, ".conf") + ".client.ro.keyring", Size: config.GiB}, homesDeployment)
	if err != nil {
		t.Fatal(err)
	}

	loss := h.HostLoss(t.Context())
	t.Logf("pools %+v\nlost %q\nstopped %q\nunread %v", loss.Pools, loss.Lost, loss.Stopped, loss.Unread)

	for name, said := range map[string]bool{"lost": len(loss.Lost) > 0, "stopped": len(loss.Stopped) > 0,
		"unread": loss.Unread != nil} {
		if said != strings.Contains(want, name) {
			t.Errorf("%s was named: %t, and the layout should name %s", name, said, want)
		}
	}

	if len(loss.Pools) != 2 {
		t.Errorf("%d pools were judged, want the data and the metadata pool", len(loss.Pools))
	}
}
