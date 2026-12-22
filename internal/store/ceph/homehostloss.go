package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// HomesHostLoss is what losing any one of the cluster's hosts would do to the homes (#1156). A MACHINE,
// never a CRUSH bucket: each daemon's host is the hostname it reported, since a bucket is a name an
// operator may give two of on one machine.
type HomesHostLoss struct {
	Pools []HomesPoolCopies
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
}

type homesDumpPool struct {
	Name      string `json:"pool_name"`
	Type      *int   `json:"type"`
	Size      *int   `json:"size"`
	MinSize   *int   `json:"min_size"`
	CrushRule *int   `json:"crush_rule"`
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
}

// HostLoss judges what losing one host would do to the homes, from the cluster's maps alone, which the
// provisioning identity's `mon "allow r"` reads (measured on 20.2.0, 2026-12-22, on three containers
// standing for hosts). It asks nothing of a home and changes nothing.
//
// WHAT CEPH LISTS CAN BE A LITTLE OLD: a stopped host's standby MDS was still listed 45 seconds after it
// stopped (the same day), so an empty answer is given only while every placement group is active and clean,
// which a host with an OSD gone is not.
func (h *Homes) HostLoss(ctx context.Context) HomesHostLoss {
	var loss HomesHostLoss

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

		apart, domains, err := copiesApart(*p.CrushRule, rules, tree.Nodes, hosts)
		copies.Apart = apart
		loss.Pools = append(loss.Pools, copies)

		switch {
		// WHATEVER ITS RULE: one copy is on one host.
		case copies.Size < 2:
			loss.Lost = append(loss.Lost, fmt.Sprintf("the pool %s keeps one copy", name))
		case err != nil:
			unread = append(unread, fmt.Errorf("ceph: the pool %s: %w", name, err))
		case apart == "osd":
			loss.Lost = append(loss.Lost, fmt.Sprintf("the pool %s keeps its %d copies on different drives, which "+
				"may be one host's", name, copies.Size))
		case domains < 2:
			loss.Lost = append(loss.Lost, fmt.Sprintf("the pool %s has drives up on one host alone", name))
		case min(copies.Size, domains) <= copies.MinSize:
			loss.Stopped = append(loss.Stopped, fmt.Sprintf("the pool %s would keep %d of its copies and serves "+
				"only with %d (its min_size)", name, min(copies.Size, domains)-1, copies.MinSize))
		}
	}

	status, err := h.cmd(ctx, "status")
	if err != nil {
		unread = append(unread, fmt.Errorf("ceph: could not read the cluster's status: %w", err))
	} else if err := settledPGs(status); err != nil {
		unread = append(unread, fmt.Errorf("ceph: a copy may be missing now: %w", err))
	}

	return errors.Join(unread...)
}

// copiesApart is the kind of bucket rule id keeps copies apart by, and how many of them hold an OSD that is up
// and takes data. For any kind but `osd` it proves the buckets are whole machines apart: none of them holds
// an OSD of a machine another holds. A rule of any other shape than Ceph's own `create-replicated` writes is
// an error, never judged by a part of it.
func copiesApart(id int, rules []crushRule, nodes []crushNode, hosts map[string]string) (string, int, error) {
	i := slices.IndexFunc(rules, func(r crushRule) bool { return r.ID != nil && *r.ID == id })
	if i < 0 {
		return "", 0, fmt.Errorf("its CRUSH rule %d is not listed", id)
	}

	steps := rules[i].Steps
	if len(steps) != 3 || steps[0].Op != "take" || steps[2].Op != "emit" || steps[1].Num != 0 ||
		(steps[1].Op != "chooseleaf_firstn" && (steps[1].Op != "choose_firstn" || steps[1].Type != "osd")) {
		return "", 0, fmt.Errorf("its CRUSH rule %d is not one `ceph osd crush rule create-replicated` writes, so "+
			"what it keeps apart was not judged", id)
	}

	apart := steps[1].Type
	if apart == "osd" {
		return apart, 0, nil
	}

	byID := make(map[int]crushNode, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}

	// A CLASS'S SHADOW ROOT is named `<root>~<class>` and is not in the tree, whose own root holds the
	// same buckets.
	root, class, _ := strings.Cut(steps[0].ItemName, "~")

	r := slices.IndexFunc(nodes, func(n crushNode) bool { return n.Name == root })
	if r < 0 {
		return apart, 0, fmt.Errorf("its CRUSH rule takes %s, which `osd tree` does not list", root)
	}

	holds := map[string]int{}
	domains := 0

	for _, bucket := range within(byID, nodes[r], func(n crushNode) bool { return n.Type == apart }) {
		up := false

		for _, osd := range within(byID, bucket, func(n crushNode) bool { return n.Type == "osd" }) {
			if class != "" && osd.DeviceClass != class {
				continue
			}

			name := fmt.Sprintf("osd.%d", osd.ID)

			host := hosts[name]
			if host == "" {
				return apart, 0, fmt.Errorf("the host of %s is not listed", name)
			}

			if other, seen := holds[host]; seen && other != bucket.ID {
				return apart, 0, fmt.Errorf("the host %s is under two of the CRUSH map's %s buckets, so two copies "+
					"may be on it", host, apart)
			}

			holds[host] = bucket.ID

			if osd.Status == "up" && osd.Reweight != nil && *osd.Reweight > 0 && osd.CrushWeight != nil &&
				*osd.CrushWeight > 0 {
				up = true
			}
		}

		if up {
			domains++
		}
	}

	return apart, domains, nil
}

// within is every node under from, itself included, that is what is asked for, looking no further below one.
func within(byID map[int]crushNode, from crushNode, is func(crushNode) bool) []crushNode {
	if is(from) {
		return []crushNode{from}
	}

	var found []crushNode

	for _, id := range from.Children {
		if n, ok := byID[id]; ok {
			found = append(found, within(byID, n, is)...)
		}
	}

	return found
}

// monitorsWithoutAHost says which host's loss leaves the monitors without a majority, with which nothing of
// the cluster is served.
func (h *Homes) monitorsWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	var quorum struct {
		Names  []string `json:"quorum_names"`
		MonMap struct {
			Mons []struct {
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

// mdsWithoutAHost says which host's loss takes more of the file systems' MDSes than there are standbys on
// other hosts to take over. A standby serves whichever file system loses one, so all of them are counted.
func (h *Homes) mdsWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	type daemon struct {
		Name  string `json:"name"`
		State string `json:"state"`
	}

	var dump struct {
		Standbys    []daemon `json:"standbys"`
		Filesystems []struct {
			MDSMap struct {
				Name string            `json:"fs_name"`
				Info map[string]daemon `json:"info"`
			} `json:"mdsmap"`
		} `json:"filesystems"`
	}
	if err := h.ask(ctx, &dump, "fs", "dump"); err != nil {
		return err
	}

	hosts, err := h.daemonHosts(ctx, "mds")
	if err != nil {
		return err
	}

	active, spare := map[string]int{}, map[string]int{}
	serving := false

	count := func(d daemon, on map[string]int) error {
		if hosts[d.Name] == "" {
			return fmt.Errorf("ceph: the host of mds.%s is not listed", d.Name)
		}

		on[hosts[d.Name]]++

		return nil
	}

	for _, d := range dump.Standbys {
		if err := count(d, spare); err != nil {
			return err
		}
	}

	for _, fs := range dump.Filesystems {
		for _, d := range fs.MDSMap.Info {
			// A STANDBY-REPLAY follows one rank and takes over that rank alone, so it is no spare here.
			if d.State != "up:active" {
				continue
			}

			serving = serving || fs.MDSMap.Name == h.cfg.FS

			if err := count(d, active); err != nil {
				return err
			}
		}
	}

	if !serving {
		return fmt.Errorf("ceph: no MDS is active for the volume %s now", h.cfg.FS)
	}

	spares := 0
	for _, n := range spare {
		spares += n
	}

	for _, host := range slices.Sorted(maps.Keys(active)) {
		if left := spares - spare[host]; left < active[host] {
			loss.Stopped = append(loss.Stopped, fmt.Sprintf("%s runs %d active MDS, and %d on other hosts stand by "+
				"to take over", host, active[host], left))
		}
	}

	return nil
}

// managersWithoutAHost says whether the active manager's host is the only one with a manager: a home is made
// and its key given through it, so without one no workspace with a home starts, while those running keep
// theirs.
func (h *Homes) managersWithoutAHost(ctx context.Context, loss *HomesHostLoss) error {
	var dump struct {
		Active   string `json:"active_name"`
		Standbys []struct {
			Name string `json:"name"`
		} `json:"standbys"`
	}
	if err := h.ask(ctx, &dump, "mgr", "dump"); err != nil {
		return err
	}

	if dump.Active == "" {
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

	for _, s := range dump.Standbys {
		if other := hosts[s.Name]; other != "" && other != host {
			return nil
		}
	}

	loss.Stopped = append(loss.Stopped, fmt.Sprintf("%s runs the only manager, through which every start is given "+
		"its home", host))

	return nil
}
