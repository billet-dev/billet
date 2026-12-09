package thinpool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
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

	// A PARTITION HAS NONE, AND ProveBlank REFUSES IT AS ONE.
	// A REFUSAL IS AN ANSWER, its reason the proofs': never an error, which is could-not-tell
	// about the drive itself. A drive with no partitions is never the pool.
	parts, err := partitions(name)
	if err != nil {
		return Inspection{}, err
	}

	reason := "it has no partitions"
	if len(parts) > 0 {
		if reason, err = poolOn(ctx, run, name); err != nil {
			return Inspection{}, err
		}
	}

	if reason == "" {
		return Inspection{Drive: name, State: DrivePool}, nil
	}

	_, notBlank := ProveBlank(ctx, run, device)
	if notBlank == nil {
		return Inspection{Drive: name, State: DriveBlank}, nil
	}

	return Inspection{Drive: name, State: DriveRefused,
		Reason: fmt.Sprintf("it is not billet's pool (%s), and not blank (%v)", reason, notBlank)}, nil
}

// poolOn is why the drive name is not billet's pool, or empty when it is. A label with no
// link is an answer; a link or a drive that cannot be read is could-not-tell, an error.
func poolOn(ctx context.Context, run Runner, name string) (string, error) {
	links := map[string]string{}

	for _, label := range []string{MetadataLabel, DataLabel} {
		link := filepath.Join(byPartLabel, label)

		if _, err := os.Lstat(link); errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("the pool's label %s names no partition", label), nil
		}

		part, err := kernelName(link)
		if err != nil {
			return "", err
		}

		disk, err := wholeDisk(part)
		if err != nil {
			return "", err
		}

		if disk != name {
			return fmt.Sprintf("the pool's label %s names %s, not a partition of %s", label, part, name), nil
		}

		links[label] = link
	}

	// BUILT DIRECTLY: the links are this package's own, under udev's directory, which New's
	// check of a configuration's paths would hold them to.
	pool := &Pool{Name: PoolName, Metadata: links[MetadataLabel], Data: links[DataLabel], run: run,
		reads: newLoopReads()}

	// NOT DEDICATED IS AN ANSWER, its reason the proof's.
	_, notDedicated := ProveDedicated(ctx, run, pool)
	if notDedicated == nil {
		return "", nil
	}

	return notDedicated.Error(), nil
}
