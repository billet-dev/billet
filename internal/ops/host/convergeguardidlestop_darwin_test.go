package host

// stagedDev is a staged disk's number as this platform's Stat_t holds a device.
func stagedDev(disk int) int32 { return int32(disk) }
