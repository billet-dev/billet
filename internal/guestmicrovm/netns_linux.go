package guestmicrovm

import (
	"fmt"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// NamespacedNetworkAttr is NamespacedAttr with a network namespace of the process's own besides,
// owned by its new user namespace, and CAP_NET_ADMIN over that namespace alone: how the agent
// starts the browser engine (ADR-057), whose Chrome then reaches nothing but the engine's own
// loopback. The engine raises its loopback with it (RaiseLoopback) before NarrowAndExec, which
// keeps no CAP_NET_ADMIN, drops it; held only over a namespace of its own, it reaches no
// interface of the MicroVM's. Chrome's sandbox made its own nested namespaces inside such a
// namespace, and the engine there could reach nothing outside it (measured in a MicroVM,
// 2026-12-09).
func NamespacedNetworkAttr(self, to Account) (*syscall.SysProcAttr, error) {
	attr, err := NamespacedAttr(self, to)
	if err != nil {
		return nil, err
	}

	attr.Cloneflags |= unix.CLONE_NEWNET
	attr.AmbientCaps = append(slices.Clone(attr.AmbientCaps), unix.CAP_NET_ADMIN)

	return attr, nil
}

// SwitchCapabilities are what NarrowAndExec lets a process narrowed with a Switch keep, all of
// them: to become its Switch's account, and to end that account's processes.
func SwitchCapabilities() []uintptr { return slices.Clone(keepableToSwitch) }

// RaiseLoopback brings the loopback interface of the calling process's network namespace up and
// reads it back up. A namespace's loopback starts down, and bringing it up needs CAP_NET_ADMIN
// over the namespace, which NamespacedNetworkAttr's engine holds until it narrows.
func RaiseLoopback() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("a socket to raise the loopback with: %w", err)
	}

	defer func() { _ = unix.Close(fd) }()

	flags := func() (uint16, error) {
		ifr, err := unix.NewIfreq("lo")
		if err != nil {
			return 0, err
		}

		if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
			return 0, err
		}

		return ifr.Uint16(), nil
	}

	now, err := flags()
	if err != nil {
		return fmt.Errorf("read the loopback's flags: %w", err)
	}

	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return fmt.Errorf("name the loopback: %w", err)
	}

	ifr.SetUint16(now | unix.IFF_UP)

	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr); err != nil {
		return fmt.Errorf("raise the loopback: %w", err)
	}

	after, err := flags()
	if err != nil {
		return fmt.Errorf("read the loopback's flags back: %w", err)
	}

	if after&unix.IFF_UP == 0 {
		return fmt.Errorf("the loopback reads down after it was raised")
	}

	return nil
}
