package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// HomesHostLoss is what losing any one of the cluster's hosts would do to the homes (#1156). A MACHINE,
// never a CRUSH bucket: each daemon's host is the hostname it reported, since a bucket is a name an
// operator may give two of on one machine.
type HomesHostLoss struct {
	// Judged is set once every question was asked, whatever each answered: the zero value is a judgement
	// never made, which is could-not-tell.
	Judged bool
	Pools  []HomesPoolCopies
	// Lost says why a host's loss could lose homes, each a sentence of its own; none only where every
	// pool of the volume was judged and keeps a copy on another host.
	Lost []string
	// Stopped says why a host's loss would leave homes unserved, or unable to be given to a start,
	// until the host is back or an operator acts.
	Stopped []string
	// Unread is what could not be told, nil when everything was. Neither list being empty is a
	// promise while it is set.
	Unread error
}

// HomesPoolCopies is a pool of the homes volume: how many copies it keeps, how many of them a write waits
// for, and the kind of CRUSH bucket its rule keeps them apart by.
type HomesPoolCopies struct {
	Name    string
	Size    int
	MinSize int
	Apart   string
}

// homesOSDDump is the part of `ceph osd dump` a pool's copies are read from.
type homesOSDDump struct {
	Pools []homesDumpPool `json:"pools"`
	// Flags and the two maps are what holds OSDs up: the whole cluster's, a CRUSH bucket's by its name and
	// a device class's by its. An OSD's own are among its states.
	Flags      []string            `json:"flags_set"`
	NodeFlags  map[string][]string `json:"crush_node_flags"`
	ClassFlags map[string][]string `json:"device_class_flags"`
	OSDs       []struct {
		State []string `json:"state"`
	} `json:"osds"`
}

type homesDumpPool struct {
	Name      string `json:"pool_name"`
	Type      *int   `json:"type"`
	Size      *int   `json:"size"`
	MinSize   *int   `json:"min_size"`
	CrushRule *int   `json:"crush_rule"`
	Stretch   bool   `json:"is_stretch_pool"`
}

// crushRule is one rule of `ceph osd crush rule dump`.
type crushRule struct {
	ID    *int `json:"rule_id"`
	Steps []struct {
		Op       string `json:"op"`
		Num      int    `json:"num"`
		Type     string `json:"type"`
		ItemName string `json:"item_name"`
	} `json:"steps"`
}

// crushNode is one node of `ceph osd tree`.
type crushNode struct {
	ID          int      `json:"id"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	TypeID      int      `json:"type_id"`
	Children    []int    `json:"children"`
	DeviceClass string   `json:"device_class"`
	CrushWeight *float64 `json:"crush_weight"`
	Reweight    *float64 `json:"reweight"`
	Status      string   `json:"status"`
	// PoolWeights is what a balancer places by instead of the CRUSH weight, where it set any.
	PoolWeights map[string]any `json:"pool_weights"`
}

// hostLossTime bounds everything HostLoss asks together: it is advisory, and a cluster answering slowly must not
// spend what the rest of `billet check` has.
const hostLossTime = 30 * time.Second

// HostLoss judges what losing one host would do to the homes, from the cluster's maps alone, which the
// provisioning identity's `mon "allow r"` reads (measured on 20.2.0, 2026-12-22, on three containers
// standing for hosts). It asks nothing of a home and changes nothing.
//
// WHAT CEPH LISTS CAN BE A LITTLE OLD: a stopped host's standby MDS was still listed 45 seconds after it
// stopped (the same day), so an empty answer is given only while every placement group is active and clean,
// which a host with an OSD gone is not.
//
// NOT JUDGED, because no map says it: whether a standby MDS of another Ceph release can take over, and a
// CRUSH bucket's own weight.
func (h *Homes) HostLoss(ctx context.Context) HomesHostLoss {
	ctx, cancel := context.WithTimeout(ctx, hostLossTime)
	defer cancel()

	loss := HomesHostLoss{Judged: true}

	ctx, _, err := h.PinWhere(ctx)
	if err != nil {
		loss.Unread = err

		return loss
	}

	loss.Unread = errors.Join(h.poolsWithoutAHost(ctx, &loss), h.monitorsWithoutAHost(ctx, &loss),
		h.mdsWithoutAHost(ctx, &loss), h.managersWithoutAHost(ctx, &loss))

	return loss
}

// ask runs command and decodes its answer into v.
func (h *Homes) ask(ctx context.Context, v any, command ...string) error {
	what := strings.Join(command, " ")

	out, err := h.cmd(ctx, command...)
	if err != nil {
		return fmt.Errorf("ceph: `%s` could not be read: %w", what, err)
	}

	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("ceph: `%s` did not answer as it prints json", what)
	}

	return nil
}

// daemonHosts is the hostname each daemon of a kind reported, by its name, or its id for an OSD.
func (h *Homes) daemonHosts(ctx context.Context, kind string) (map[string]string, error) {
	var daemons []struct {
		ID       *int   `json:"id"`
		Name     string `json:"name"`
		Hostname string `json:"hostname"`
	}
	if err := h.ask(ctx, &daemons, kind, "metadata"); err != nil {
		return nil, err
	}

	hosts := make(map[string]string, len(daemons))

	for _, d := range daemons {
		name := d.Name
		if d.ID != nil {
			name = fmt.Sprintf("osd.%d", *d.ID)
		}

		if name != "" && d.Hostname != "" {
			hosts[name] = d.Hostname
		}
	}

	return hosts, nil
}

// poolsWithoutAHost judges every pool of the homes volume, its metadata pool among them, whose loss loses
// the homes as surely as their data's.
func (h *Homes) poolsWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	data, meta, err := h.volumePools(ctx)
	if err != nil {
		return err
	}

	var (
		dump  homesOSDDump
		rules []crushRule
		tree  struct {
			Nodes []crushNode `json:"nodes"`
		}
	)

	if err := errors.Join(h.ask(ctx, &dump, "osd", "dump"), h.ask(ctx, &rules, "osd", "crush", "rule", "dump"),
		h.ask(ctx, &tree, "osd", "tree")); err != nil {
		return err
	}

	hosts, err := h.daemonHosts(ctx, "osd")
	if err != nil {
		return err
	}

	var unread []error

	for _, name := range append([]string{meta}, data...) {
		i := slices.IndexFunc(dump.Pools, func(p homesDumpPool) bool { return p.Name == name })
		if i < 0 || dump.Pools[i].Type == nil || dump.Pools[i].Size == nil || dump.Pools[i].MinSize == nil ||
			dump.Pools[i].CrushRule == nil {
			unread = append(unread, fmt.Errorf("ceph: `osd dump` does not say how the pool %s is kept", name))

			continue
		}

		p := dump.Pools[i]
		copies := HomesPoolCopies{Name: name, Size: *p.Size, MinSize: *p.MinSize}

		if *p.Type != cephReplicatedPool {
			unread = append(unread, fmt.Errorf("ceph: the pool %s is not a replicated one, so what a host's loss "+
				"leaves of it was not judged", name))

			continue
		}

		if p.Stretch {
			unread = append(unread, fmt.Errorf("ceph: the pool %s is a stretch pool, which serves only with hosts "+
				"this does not judge", name))
		}

		apart, kept, left, err := copiesLeft(copies.Size, *p.CrushRule, rules, tree.Nodes, hosts)
		copies.Apart = apart
		loss.Pools = append(loss.Pools, copies)

		switch {
		// WHATEVER ITS RULE: one copy is on one host.
		case copies.Size < 2:
			loss.Lost = append(loss.Lost, fmt.Sprintf("the pool %s keeps one copy", name))
		case err != nil:
			unread = append(unread, fmt.Errorf("ceph: the pool %s: %w", name, err))
		case left < 1:
			loss.Lost = append(loss.Lost, fmt.Sprintf("one host may hold every copy the pool %s keeps (its rule "+
				"keeps them on another %s each)", name, apart))
		case left < copies.MinSize:
			loss.Stopped = append(loss.Stopped, fmt.Sprintf("the pool %s may be left %d of the %d copies it keeps "+
				"now, and serves only with %d (its min_size)", name, left, kept, copies.MinSize))
		}
	}

	if err := markableDown(tree.Nodes, hosts); err != nil {
		unread = append(unread, err)
	}

	if held := heldUp(dump); held != "" {
		loss.Stopped = append(loss.Stopped, fmt.Sprintf("`nodown` is set on %s, so a lost host's drives would stay "+
			"up in the map and what they serve would wait for them", held))
	}

	status, err := h.cmd(ctx, "status")
	if err != nil {
		unread = append(unread, fmt.Errorf("ceph: could not read the cluster's status: %w", err))
	} else if err := settledPGs(status); err != nil {
		unread = append(unread, fmt.Errorf("ceph: a copy may be missing now: %w", err))
	}

	return errors.Join(unread...)
}

// minUpPercent is Ceph's default mon_osd_min_up_ratio: the monitors stop marking OSDs down once fewer than
// this share are up.
const minUpPercent = 30

// markableDown says Ceph would mark every OSD of any one lost host down, by how many of the cluster's would
// still be up without it.
func markableDown(nodes []crushNode, hosts map[string]string) error {
	on := map[string]int{}
	all, up := 0, 0

	for i := range nodes {
		if nodes[i].Type != "osd" {
			continue
		}

		all++

		if nodes[i].Status == "up" {
			up++
			on[hosts[fmt.Sprintf("osd.%d", nodes[i].ID)]]++
		}
	}

	for _, host := range slices.Sorted(maps.Keys(on)) {
		if left := up - on[host]; left*100 < all*minUpPercent {
			return fmt.Errorf("ceph: without %s, %d of the cluster's %d drives would be up, and Ceph may stop "+
				"marking drives down before all of a lost host's are", host, left, all)
		}
	}

	return nil
}

// heldUp names what `nodown` is set on, none being empty: Ceph then never marks a lost host's OSDs down.
func heldUp(dump homesOSDDump) string {
	if slices.Contains(dump.Flags, "nodown") {
		return "the cluster"
	}

	for _, flags := range []map[string][]string{dump.NodeFlags, dump.ClassFlags} {
		for _, name := range slices.Sorted(maps.Keys(flags)) {
			if slices.Contains(flags[name], "nodown") {
				return name
			}
		}
	}

	for _, osd := range dump.OSDs {
		if slices.Contains(osd.State, "nodown") {
			return "an OSD"
		}
	}

	return ""
}

// copiesLeft is the kind of bucket rule id keeps copies apart by, how many of size copies it can place now, and
// how many of those the loss of the worst host leaves. For any kind but `osd` it proves the buckets are whole
// machines apart: none of them holds an OSD of a machine another holds. A rule of any other shape than Ceph's
// own `create-replicated` writes is an error, never judged by a part of it.
func copiesLeft(size, id int, rules []crushRule, nodes []crushNode, hosts map[string]string) (string, int, int, error) {
	i := slices.IndexFunc(rules, func(r crushRule) bool { return r.ID != nil && *r.ID == id })
	if i < 0 {
		return "", 0, 0, fmt.Errorf("its CRUSH rule %d is not listed", id)
	}

	steps := rules[i].Steps
	if len(steps) != 3 || steps[0].Op != "take" || steps[2].Op != "emit" || steps[1].Num != 0 ||
		(steps[1].Op != "chooseleaf_firstn" && (steps[1].Op != "choose_firstn" || steps[1].Type != "osd")) {
		return "", 0, 0, fmt.Errorf("its CRUSH rule %d is not one `ceph osd crush rule create-replicated` writes, "+
			"so what it keeps apart was not judged", id)
	}

	apart := steps[1].Type

	// A CLASS'S SHADOW ROOT is named `<root>~<class>` and is not in the tree, whose own root holds the
	// same buckets.
	root, class, _ := strings.Cut(steps[0].ItemName, "~")

	domains, err := crushDomains(nodes, root, apart)
	if err != nil {
		return apart, 0, 0, err
	}

	// serving is each host's domains with an OSD that is up and takes data.
	holds, serving := map[string]int{}, map[string]int{}

	for i, osds := range domains {
		on := ""

		for o := range osds {
			osd := &osds[o]
			if class != "" && osd.DeviceClass != class {
				continue
			}

			name := fmt.Sprintf("osd.%d", osd.ID)

			host := hosts[name]
			if host == "" {
				return apart, 0, 0, fmt.Errorf("the host of %s is not listed", name)
			}

			if other, seen := holds[host]; seen && other != i && apart != "osd" {
				return apart, 0, 0, fmt.Errorf("the host %s is under two of the CRUSH map's %s buckets, so two "+
					"copies may be on it", host, apart)
			}

			holds[host] = i

			if osd.Status == "up" && osd.Reweight != nil && *osd.Reweight > 0 && osd.CrushWeight != nil &&
				*osd.CrushWeight > 0 {
				on = host
			}
		}

		if on != "" {
			serving[on]++
		}
	}

	all, worst := 0, 0
	for _, n := range serving {
		all, worst = all+n, max(worst, n)
	}

	kept := min(size, all)

	return apart, kept, kept - min(kept, worst), nil
}

// crushDomains is the OSDs under each bucket of type apart below root. A tree it cannot walk whole, a child
// not listed, a node listed twice or reached twice, is an error, since a part left out may hold a machine
// already counted.
func crushDomains(nodes []crushNode, root, apart string) ([][]crushNode, error) {
	byID := make(map[int]crushNode, len(nodes))
	top := -1

	for i := range nodes {
		n := nodes[i]
		if _, twice := byID[n.ID]; twice {
			return nil, fmt.Errorf("`osd tree` lists %s twice", n.Name)
		}

		if len(n.PoolWeights) > 0 {
			return nil, errors.New("the CRUSH map holds a balancer's weight set, which `osd tree`'s weights leave out")
		}

		byID[n.ID] = n

		if n.Name == root {
			top = i
		}
	}

	if top < 0 {
		return nil, fmt.Errorf("its CRUSH rule takes %s, which `osd tree` does not list", root)
	}

	var (
		domains [][]crushNode
		walk    func(n crushNode, in int) error
	)

	reached := map[int]bool{}

	walk = func(n crushNode, in int) error {
		if reached[n.ID] {
			return fmt.Errorf("`osd tree` reaches %s twice", n.Name)
		}

		reached[n.ID] = true

		if n.Type == apart && in < 0 {
			domains = append(domains, nil)
			in = len(domains) - 1
		}

		if n.Type == "osd" && in >= 0 {
			domains[in] = append(domains[in], n)
		}

		for _, id := range n.Children {
			child, listed := byID[id]
			if !listed {
				return fmt.Errorf("`osd tree` does not list %d, which it puts under %s", id, n.Name)
			}

			if err := walk(child, in); err != nil {
				return err
			}
		}

		return nil
	}

	if err := walk(nodes[top], -1); err != nil {
		return nil, err
	}

	return domains, nil
}

// monitorsWithoutAHost says which host's loss leaves the monitors without a majority, with which nothing of
// the cluster is served.
func (h *Homes) monitorsWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	var quorum struct {
		Names  []string `json:"quorum_names"`
		MonMap struct {
			DisallowedLeaders string `json:"disallowed_leaders"`
			StretchMode       bool   `json:"stretch_mode"`
			Mons              []struct {
				Name string `json:"name"`
			} `json:"mons"`
		} `json:"monmap"`
	}
	if err := h.ask(ctx, &quorum, "quorum_status"); err != nil {
		return err
	}

	all := len(quorum.MonMap.Mons)
	if all == 0 || len(quorum.Names) == 0 {
		return errors.New("ceph: `quorum_status` names no monitor")
	}

	// A MAJORITY IS NOT ENOUGH where some monitors may not lead, or where a stretched cluster asks for more.
	if quorum.MonMap.DisallowedLeaders != "" || quorum.MonMap.StretchMode {
		return errors.New("ceph: the monitors have leaders disallowed or are in stretch mode, so whether those " +
			"left could lead was not judged")
	}

	hosts, err := h.daemonHosts(ctx, "mon")
	if err != nil {
		return err
	}

	on := map[string]int{}

	for _, name := range quorum.Names {
		if hosts[name] == "" {
			return fmt.Errorf("ceph: the host of mon.%s is not listed", name)
		}

		on[hosts[name]]++
	}

	for _, host := range slices.Sorted(maps.Keys(on)) {
		if left := len(quorum.Names) - on[host]; left*2 <= all {
			loss.Stopped = append(loss.Stopped, fmt.Sprintf("without %s, %d of the cluster's %d monitors would be "+
				"left, which is no majority", host, left, all))
		}
	}

	return nil
}

// homesMDS is one MDS of `ceph fs dump`.
type homesMDS struct {
	Name  string `json:"name"`
	Rank  int    `json:"rank"`
	State string `json:"state"`
	Joins int    `json:"join_fscid"`
	// Flags is not zero for one an operator froze, which neither takes over nor is taken over from.
	Flags int `json:"flags"`
	// Laggy is there only for one the monitors have stopped hearing from.
	Laggy any `json:"laggy_since"`
}

// homesFSDump is the part of `ceph fs dump` the MDSes are judged from.
type homesFSDump struct {
	Standbys    []homesMDS `json:"standbys"`
	Filesystems []struct {
		ID     int `json:"id"`
		MDSMap struct {
			Name    string              `json:"fs_name"`
			MaxMDS  *int                `json:"max_mds"`
			In      []int               `json:"in"`
			Failed  []int               `json:"failed"`
			Damaged []int               `json:"damaged"`
			Info    map[string]homesMDS `json:"info"`
			Flags   map[string]bool     `json:"flags_state"`
		} `json:"mdsmap"`
	} `json:"filesystems"`
}

// mdsWithoutAHost says which host's loss takes one of the homes volume's active MDSes with too few on other
// hosts to take over. A rank's own standby-replay takes that rank; a standby takes any file system's, so
// what the host serves for the others is counted against them too.
func (h *Homes) mdsWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	var dump homesFSDump
	if err := h.ask(ctx, &dump, "fs", "dump"); err != nil {
		return err
	}

	hosts, err := h.daemonHosts(ctx, "mds")
	if err != nil {
		return err
	}

	// homes and all are the actives each host runs with no standby-replay on another.
	homes, all := map[string]int{}, map[string]int{}
	found, refuses, id := false, false, 0

	for _, fs := range dump.Filesystems {
		m := fs.MDSMap
		ours := m.Name == h.cfg.FS

		var actives, replays []homesMDS

		for _, d := range m.Info {
			switch {
			case hosts[d.Name] == "":
				return fmt.Errorf("ceph: the host of mds.%s is not listed", d.Name)
			case d.Flags != 0:
				return fmt.Errorf("ceph: mds.%s is frozen, so what takes over was not judged", d.Name)
			case d.State == "up:active" && d.Laggy == nil:
				actives = append(actives, d)
			case d.State == "up:standby-replay" && d.Laggy == nil:
				replays = append(replays, d)
				// THE PLACE IT LEAVES takes a standby too, and may take it before a lost rank does.
				all[hosts[d.Name]]++
			}
		}

		// A FILE SYSTEM SHORT OF A RANK takes the next standby for it, so none is counted spare; one with a rank
		// more than it asks for is still moving that rank's work off.
		if m.MaxMDS == nil || len(actives) == 0 || len(actives) != *m.MaxMDS || len(m.In) != *m.MaxMDS || len(m.Failed) > 0 || len(m.Damaged) > 0 {
			return fmt.Errorf("ceph: the volume %s does not have just the MDSes it asks for active now", m.Name)
		}

		if ours {
			joinable, said := m.Flags["joinable"]
			if !said || !joinable {
				return fmt.Errorf("ceph: the volume %s is not said to let an MDS join it", m.Name)
			}

			found, refuses, id = true, m.Flags["refuse_standby_for_another_fs"], fs.ID
		}

		for _, d := range actives {
			host := hosts[d.Name]
			if slices.ContainsFunc(replays, func(r homesMDS) bool { return r.Rank == d.Rank && hosts[r.Name] != host }) {
				continue
			}

			all[host]++

			if ours {
				homes[host]++
			}
		}
	}

	if !found {
		return fmt.Errorf("ceph: `fs dump` does not list the volume %s", h.cfg.FS)
	}

	spares := []string{}

	for _, d := range dump.Standbys {
		switch host := hosts[d.Name]; {
		case host == "":
			return fmt.Errorf("ceph: the host of mds.%s is not listed", d.Name)
		case d.Flags != 0:
			return fmt.Errorf("ceph: mds.%s is frozen, so what takes over was not judged", d.Name)
		case d.State != "up:standby" || d.Laggy != nil || (refuses && d.Joins != -1 && d.Joins != id):
		default:
			spares = append(spares, host)
		}
	}

	for _, host := range slices.Sorted(maps.Keys(homes)) {
		left := 0

		for _, s := range spares {
			if s != host {
				left++
			}
		}

		if left < all[host] {
			loss.Stopped = append(loss.Stopped, fmt.Sprintf("%s runs MDSes that need %d standbys to take over, and "+
				"other hosts have %d", host, all[host], left))
		}
	}

	return nil
}

// mgrModule is one module a manager says it has.
type mgrModule struct {
	Name   string `json:"name"`
	CanRun bool   `json:"can_run"`
}

// managersWithoutAHost says whether every manager that could serve homes is on the active one's host: a home is
// made and its key given through a manager's `volumes` module, so without one no workspace with a home starts,
// while those running keep theirs.
func (h *Homes) managersWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	var dump struct {
		Available bool   `json:"available"`
		Active    string `json:"active_name"`
		Standbys  []struct {
			Name    string      `json:"name"`
			Modules []mgrModule `json:"available_modules"`
		} `json:"standbys"`
	}
	if err := h.ask(ctx, &dump, "mgr", "dump"); err != nil {
		return err
	}

	if !dump.Available || dump.Active == "" {
		return errors.New("ceph: no manager is active now")
	}

	hosts, err := h.daemonHosts(ctx, "mgr")
	if err != nil {
		return err
	}

	host := hosts[dump.Active]
	if host == "" {
		return fmt.Errorf("ceph: the host of mgr.%s is not listed", dump.Active)
	}

	others := 0

	for _, s := range dump.Standbys {
		switch hosts[s.Name] {
		case "":
			return fmt.Errorf("ceph: the host of mgr.%s is not listed", s.Name)
		case host:
			continue
		}

		// ANY OF THEM MAY BE THE ONE CEPH PROMOTES, so each has to be able to serve homes.
		if !slices.Contains(s.Modules, mgrModule{Name: "volumes", CanRun: true}) {
			return fmt.Errorf("ceph: mgr.%s is not said to be able to run the volumes module, through which a home "+
				"is given", s.Name)
		}

		others++
	}

	if others == 0 {
		loss.Stopped = append(loss.Stopped, fmt.Sprintf("every manager is on %s, and every start is given its home "+
			"through one", host))
	}

	return nil
}
