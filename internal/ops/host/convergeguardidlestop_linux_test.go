package host

// stagedDev is a staged disk's number as this platform's Stat_t holds a device.
func stagedDev(disk int) uint64 { return uint64(disk) }
