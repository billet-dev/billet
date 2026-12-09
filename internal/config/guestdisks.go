package config

import "slices"

// GuestDisks is what a node says of the guest-disks rules its host's udev reads (#1719,
// #1761): whether they are the ones its billet ships, which keep every class of disk the
// node hands a guest from the host's own probe (blkid's /dev/disk links, LVM, md). A
// Firecracker node judges them at each registration; the plane places an untrusted tier's
// runner on such a host only where they hold.
type GuestDisks string

const (
	// GuestDisksHolds is every rule installed and this billet's, line for line.
	GuestDisksHolds GuestDisks = "holds"
	// GuestDisksDiffers is a rule installed and not this billet's: a line missing, added or
	// out of order, which a rollout that replaced only the binary leaves until a converge.
	GuestDisksDiffers GuestDisks = "differs"
	// GuestDisksAbsent is a rule installed nowhere udev reads.
	GuestDisksAbsent GuestDisks = "absent"
	// GuestDisksUnread is a rule that could not be read: could-not-tell, never a rule
	// that holds.
	GuestDisksUnread GuestDisks = "unread"
	// GuestDisksNotApplicable is a node whose provider hands guests no host block device
	// (docker, tart, ec2, codebuild), which nothing judges.
	GuestDisksNotApplicable GuestDisks = "not_applicable"
)

var allGuestDisks = []GuestDisks{
	GuestDisksHolds, GuestDisksDiffers, GuestDisksAbsent, GuestDisksUnread, GuestDisksNotApplicable,
}

// Valid reports whether g is one of the states a node may say.
func (g GuestDisks) Valid() bool { return slices.Contains(allGuestDisks, g) }
