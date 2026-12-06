package thinpool

import (
	"context"
	"fmt"
	"path/filepath"
)

// DriveState is what a drive was found to be by Inspect.
type DriveState string

const (
	// DriveBlank is a whole drive ProveBlank proves holds nothing billet would erase by
	// making a pool on it.
	DriveBlank DriveState = "blank"
	// DrivePool is a drive that holds billet's pool as `billet node thin-pool init` made it:
	// its two labelled partitions, which udev's links under their labels name, proved by
	// ProveDedicated.
	DrivePool DriveState = "pool"
	// DriveRefused is anything else, could-not-tell among it: a drive neither blank nor the
	// pool's alone is one nothing may make a pool on or start a pool from.
	DriveRefused DriveState = "refused"
)

// Inspection is what Inspect found a drive to be, and why it was refused.
type Inspection struct {
	Drive  string     `json:"drive"`
	State  DriveState `json:"state"`
	Reason string     `json:"reason,omitempty"`
}

// Inspect answers whether the whole drive device is blank, already billet's pool, or
// neither, reading only: what an operator, or the host role, asks before it gives a drive
// to a pool (#707), so a converge makes the pool once and never erases one. A device that
// does not name a block device the kernel lists, or a drive whose partitions cannot be
// read, is an error rather than an answer.
//
// THE POOL BY ITS LABELS' LINKS, which a node's configuration names: the drive is the
// pool's only when both links resolve to its own two partitions and ProveDedicated proves
// the pool over them, so a second drive carrying a label never reads as this one's pool.
func Inspect(ctx context.Context, run Runner, device string) (Inspection, error) {
	name, err := kernelName(device)
	if err != nil {
		return Inspection{}, err
	}

	if disk, err := wholeDisk(name); err != nil {
		return Inspection{}, err
	} else if disk != name {
		return Inspection{Drive: name, State: DriveRefused,
			Reason: fmt.Sprintf("%s is a partition of %s; a pool is made on a whole drive", name, disk)}, nil
	}

	parts, err := partitions(name)
	if err != nil {
		return Inspection{}, err
	}

	if len(parts) == 0 {
		if _, err := ProveBlank(ctx, run, device); err != nil {
			return Inspection{Drive: name, State: DriveRefused, Reason: err.Error()}, nil
		}

		return Inspection{Drive: name, State: DriveBlank}, nil
	}

	reason := poolOn(ctx, run, name)
	if reason == "" {
		return Inspection{Drive: name, State: DrivePool}, nil
	}

	// PARTITIONED AND NOT THE POOL: blank only if nothing is on any partition either.
	_, err = ProveBlank(ctx, run, device)
	if err == nil {
		return Inspection{Drive: name, State: DriveBlank}, nil
	}

	return Inspection{Drive: name, State: DriveRefused,
		Reason: fmt.Sprintf("it is not billet's pool (%s), and not blank (%v)", reason, err)}, nil
}

// poolOn is why the drive name is not billet's pool, or empty when it is.
func poolOn(ctx context.Context, run Runner, name string) string {
	links := map[string]string{}

	for _, label := range []string{MetadataLabel, DataLabel} {
		link := filepath.Join(byPartLabel, label)

		part, err := kernelName(link)
		if err != nil {
			return fmt.Sprintf("the pool's label %s names no partition (%v)", label, err)
		}

		if disk, err := wholeDisk(part); err != nil || disk != name {
			return fmt.Sprintf("the pool's label %s names %s, not a partition of %s", label, part, name)
		}

		links[label] = link
	}

	// BUILT DIRECTLY: the links are this package's own, under udev's directory, which New's
	// check of a configuration's paths would hold them to.
	pool := &Pool{Name: PoolName, Metadata: links[MetadataLabel], Data: links[DataLabel], run: run}

	if _, err := ProveDedicated(ctx, run, pool); err != nil {
		return err.Error()
	}

	return ""
}
