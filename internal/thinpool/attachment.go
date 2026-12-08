package thinpool

import (
	"errors"
	"fmt"
)

// ErrMoved is a pool refused a change because it is no longer on the kernel attachment it was
// proved and activated on (#1496): its drive attached again, either partition another
// device, or another device under its name, which its next start proves again.
var ErrMoved = errors.New("thinpool: the pool is no longer on the attachment it was proved on")

// attachment is the kernel attachment a pool was proved and activated on: its drive's
// diskseq, which names one attachment of it, and the device numbers of its two partitions
// and of its own device.
type attachment struct {
	diskSeq, metadata, data, pool string
}

// attachmentNow reads the attachment the pool is on now.
func (p *Pool) attachmentNow() (attachment, error) {
	meta, err := kernelName(p.Metadata)
	if err != nil {
		return attachment{}, err
	}

	drive, err := wholeDisk(meta)
	if err != nil {
		return attachment{}, err
	}

	var a attachment

	if a.diskSeq, err = DiskSeq(drive); err != nil {
		return attachment{}, err
	}

	for _, d := range []struct {
		into *string
		path string
	}{{&a.metadata, p.Metadata}, {&a.data, p.Data}, {&a.pool, p.Device()}} {
		if *d.into, err = deviceNumber(d.path); err != nil {
			return attachment{}, fmt.Errorf("thinpool: read the device number of %s: %w", d.path, err)
		}
	}

	return a, nil
}

// Bind records the attachment the pool is on now, once it is proved and active, so every
// change after it is made only while the pool is still there (Bound); the drive's attachment
// must be the one proved, so a drive attached again between the proof and the bind is never
// bound. The node's start binds the pool it activated; a pool never bound is never checked.
func (p *Pool) Bind(proved Proved) error {
	a, err := p.attachmentNow()
	if err != nil {
		return fmt.Errorf("thinpool: read the attachment %s was proved on: %w", p.Name, err)
	}

	if a.diskSeq != proved.DiskSeq {
		return fmt.Errorf("%w: %s's drive was proved at diskseq %s and is at %s now", ErrMoved, p.Name,
			proved.DiskSeq, a.diskSeq)
	}

	p.bound = &a

	return nil
}

// Bound answers nil while the pool is on the attachment Bind recorded, ErrMoved once any of
// it changed, and an error when it cannot be read: could-not-tell, which makes no change.
//
// A RUNNING NODE ADDRESSES ITS POOL BY NAME after its start, so a pool whose mapping went
// away and another that took its name, or a drive attached again, would otherwise take the
// node's volumes over devices nothing proved.
func (p *Pool) Bound() error {
	if p == nil || p.bound == nil {
		return nil
	}

	a, err := p.attachmentNow()
	if err != nil {
		return fmt.Errorf("thinpool: whether %s is still on the attachment it was proved on cannot be told: %w",
			p.Name, err)
	}

	if a != *p.bound {
		return fmt.Errorf("%w: %s was proved on diskseq %s, metadata %s, data %s and device %s, and is on %s, "+
			"%s, %s and %s now", ErrMoved, p.Name, p.bound.diskSeq, p.bound.metadata, p.bound.data, p.bound.pool,
			a.diskSeq, a.metadata, a.data, a.pool)
	}

	return nil
}
