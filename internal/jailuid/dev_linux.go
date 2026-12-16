//go:build linux

package jailuid

import "syscall"

// devOf is a stat's device, as one width on every platform.
func devOf(st *syscall.Stat_t) uint64 { return uint64(st.Dev) } //nolint:unconvert // Dev's width differs by architecture
