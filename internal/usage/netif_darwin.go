//go:build darwin

package usage

import (
	"fmt"
	"net"
	"unsafe"

	"golang.org/x/sys/unix"
)

// hostNet reads a device's received and sent bytes and packets: from the running
// kernel on a Mac, and from a fixture's /sys/class/net under any
// other root.
func (r Reader) hostNet(t Target) ([4]int64, bool) {
	if r.Root != "/" {
		return r.sysfsNet(t)
	}
	v, err := interfaceCounters(t.NetDevice)

	return v, err == nil
}

// ifmibCounters is where an interface's if_data64 (<net/if_var.h>, packed to 4 bytes)
// starts in the kernel's ifmibdata (<net/if_mib.h>): after its name and nine 32-bit
// fields.
const ifmibCounters = unix.IFNAMSIZ + 9*4

// ifdataGeneral is IFDATA_GENERAL, which asks for an interface's ifmibdata.
const ifdataGeneral = 1

// interfaceCounters reads an interface's 64-bit counters from the kernel's interface
// MIB (IFMIB_IFDATA, IFDATA_GENERAL): received and sent bytes, then received and sent
// packets.
//
// NEVER FROM THE INTERFACE LIST (NET_RT_IFLIST2), whose counters are 64 bits wide and
// whose bytes macOS cuts to 32 bits and rounds down to 1024 for a program that is not
// Apple's: macOS 27.2 gave en0 28,537,924,743 to Apple's python3 and 2,768,120,832 to
// another at the same moment, where the MIB gave both the first (2026-12-23, #2522).
func interfaceCounters(name string) ([4]int64, error) {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return [4]int64{}, fmt.Errorf("usage: find interface %s: %w", name, err)
	}
	raw, err := unix.SysctlRaw("net.link.generic.ifdata", ifi.Index, ifdataGeneral)
	if err != nil {
		return [4]int64{}, fmt.Errorf("usage: read interface %s's counters: %w", name, err)
	}

	return countersOf(raw, name)
}

// countersOf reads the counters in one ifmibdata, and refuses one that is another
// interface's: an index is given again once its interface has gone.
func countersOf(raw []byte, name string) ([4]int64, error) {
	var d unix.IfData64
	size := int(unsafe.Sizeof(d))
	if len(raw) < ifmibCounters+size {
		return [4]int64{}, fmt.Errorf("usage: interface %s's counters are %d bytes, shorter than %d",
			name, len(raw), ifmibCounters+size)
	}
	if held := unix.ByteSliceToString(raw[:unix.IFNAMSIZ]); held != name {
		return [4]int64{}, fmt.Errorf("usage: the kernel answered for interface %q, not %s", held, name)
	}
	// COPIED, NOT CAST: the counters start where 64-bit ones are not aligned.
	copy(unsafe.Slice((*byte)(unsafe.Pointer(&d)), size), raw[ifmibCounters:])

	return [4]int64{int64(d.Ibytes), int64(d.Obytes), int64(d.Ipackets), int64(d.Opackets)}, nil
}
