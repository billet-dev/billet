package ceph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// DiscardLostRoot removes the root disk a lost host's compute left in the cache pool (#2336), asked of another
// host of its store: billet-<compute> to the trash, once nothing about it says it may still be wanted. The caller
// holds the ledger's word that the compute is gone and that generations, the suspensions the disk may carry, are
// finished with; this holds the store's.
//
// EVERY REFUSAL IS BEFORE THE FIRST REMOVAL, and anything unread is could-not-tell, which refuses:
//   - a watcher, which is a VMM still running on it: `rbd trash mv` ignores one, so a host whose operator was
//     wrong that it is gone would lose its disk under it;
//   - a clone of any snapshot of it, which reads it;
//   - a snapshot that is not one of generations, which nobody said is finished with;
//   - a suspension's stamp that is another deployment's, or of a generation not named.
//
// A HOST CUT OFF FROM THE STORE HAS NO WATCHER, its watch having lapsed, though its VMM may still run: this cannot
// see it, and the operator's assertion is what says it does not.
//
// ONE PIN FOR THE WHOLE OF IT (#2369), what is read, what is removed and the listing that proves it gone. A disk
// already gone, by the pool's own listing, is success, so an ask whose answer was lost is asked again.
func (c *Client) DiscardLostRoot(ctx context.Context, compute, deployment string, generations []string) error {
	ctx, err := c.pinOperation(ctx)
	if err != nil {
		return err
	}

	if !isLeaseID(compute) {
		return fmt.Errorf("ceph: %s does not name a compute whose root disk is discarded", bounded(compute))
	}

	if strings.TrimSpace(deployment) == "" {
		return errors.New("ceph: a lost root is always discarded for the deployment that made it")
	}

	for _, g := range generations {
		if !isLeaseID(g) {
			return fmt.Errorf("ceph: %s does not name a suspension's generation", bounded(g))
		}
	}

	name := "billet-" + compute
	handle := c.cfg.CachePool + "/" + name

	switch listed, err := c.imageExists(ctx, handle); {
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether the lost root %s is still in the pool: %w", handle, err)
	case !listed:
		return nil
	}

	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, nil); err != nil {
		return err
	}

	switch children, err := c.everyChild(ctx, handle); {
	case err != nil:
		return fmt.Errorf("ceph: could not tell whether anything was cloned from the lost root %s: %w", handle, err)
	case len(children) > 0:
		return fmt.Errorf("ceph: the lost root %s is read by its clones %s, so it is not discarded", handle,
			strings.Join(children, ", "))
	}

	if err := c.stampedOnlyBy(ctx, handle, deployment, generations); err != nil {
		return err
	}

	held, err := c.lostRootSnapshots(ctx, handle, generations)
	if err != nil {
		return err
	}

	for _, g := range held {
		if err := c.removeSuspensionFrom(ctx, handle, deployment, g); err != nil {
			return err
		}
	}

	// READ AGAIN BEFORE THE MOVE, which ignores a watcher: the snapshots' removal took time.
	if err := c.workspaceVolumeWatchedOnlyBy(ctx, handle, nil); err != nil {
		return err
	}

	if err := c.removeClone(ctx, name); err != nil {
		return err
	}

	if gone, err := c.goldenGone(ctx, handle); !gone {
		return err
	}

	return nil
}

// everyChild lists every clone that reads any snapshot of handle, those in the trash included, which rbd leaves out
// unless asked for all of them (measured on Ceph 20.2.0, suspended.go) and which still read it.
func (c *Client) everyChild(ctx context.Context, handle string) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "children", "--all", handle)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the clones of %s: %w", handle, err)
	}

	var children []struct {
		Pool  string `json:"pool"`
		Image string `json:"image"`
	}

	// NOTHING PRINTED IS NO CLONES; json null is no answer, never "none".
	if len(trimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &children); err != nil || children == nil {
			return nil, fmt.Errorf("ceph: %s did not answer with a json list of the clones of %s", c.bin, handle)
		}
	}

	names := make([]string, 0, len(children))
	for _, child := range children {
		names = append(names, bounded(child.Pool+"/"+child.Image))
	}

	return names, nil
}

// stampedOnlyBy refuses a disk whose metadata carries a suspension's stamp that is not deployment's, or whose
// generation is none of generations. A stamp left partway with no generation in it is held to its other keys;
// the snapshot it stands for is held by name.
func (c *Client) stampedOnlyBy(ctx context.Context, handle, deployment string, generations []string) error {
	meta, err := c.rawMeta(ctx, handle)
	if err != nil {
		return fmt.Errorf("ceph: read what suspension the lost root %s carries: %w", handle, err)
	}

	if !stamped(meta) {
		return nil
	}

	if d := meta[suspendedDeploymentKey]; d != "" && d != deployment {
		return fmt.Errorf("ceph: the lost root %s carries a suspension of deployment %s, so it is not discarded",
			handle, bounded(d))
	}

	if g := meta[suspendedGenerationKey]; g != "" && !slices.Contains(generations, g) {
		return fmt.Errorf("ceph: the lost root %s carries the suspension %s, which was not named as finished with, "+
			"so it is not discarded", handle, bounded(g))
	}

	return nil
}

// lostRootSnapshots is the snapshots handle holds, refused unless every one is one of generations: the trash never
// deletes an image that has a snapshot, and one nobody named may still be wanted.
func (c *Client) lostRootSnapshots(ctx context.Context, handle string, generations []string) ([]string, error) {
	out, err := c.rbdCmd(ctx, true, "snap", "ls", handle)
	if err != nil {
		return nil, fmt.Errorf("ceph: list the snapshots of the lost root %s: %w", handle, err)
	}

	var snaps []snapshot
	if err := json.Unmarshal(trimSpace(out), &snaps); err != nil || snaps == nil {
		return nil, fmt.Errorf("ceph: %s did not answer with a json snapshot list for %s", c.bin, handle)
	}

	var held, unnamed []string

	for _, s := range snaps {
		switch {
		case s.Name == "":
			return nil, fmt.Errorf("ceph: %s listed a snapshot of %s with no name", c.bin, handle)
		case slices.Contains(generations, s.Name):
			held = append(held, s.Name)
		default:
			unnamed = append(unnamed, bounded(s.Name))
		}
	}

	if len(unnamed) > 0 {
		return nil, fmt.Errorf("ceph: the lost root %s holds the snapshot(s) %s, which nothing named as finished "+
			"with, so it is not discarded", handle, strings.Join(unnamed, ", "))
	}

	return held, nil
}
