//go:build !linux

package homeempty

import "golang.org/x/sys/unix"

// devOf is st's device, as one type on every platform.
func devOf(st *unix.Stat_t) uint64 { return uint64(st.Dev) }
