//go:build linux

package guestmicrovm

import (
	"bufio"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/billet-dev/billet/internal/kmsg"
)

// sysgenidPath is Amazon's system generation ID device, which a Lambda MicroVM's guest
// holds under the default capabilities and under ALL alike (measured 2026-12-08: mode
// cr--r--r--, misc 10:125).
const sysgenidPath = "/dev/sysgenid"

// logBound bounds one read of the kernel's log.
const logBound = 2 * time.Second

// KernelSource is the proof's Source on this guest: the counter mapped from its device,
// the kernel's log, and the CPU's model.
func KernelSource() Source {
	return Source{Generation: sysgenid, Log: func() (kmsg.Log, error) { return kmsg.Read(logBound) }, CPU: cpuModel}
}

// sysgenid reads the system generation counter: the first 32 bits, little-endian, of the
// device's page, mapped read-only. A read of the device answers nothing until the counter
// changes (EAGAIN, measured), so the page is the counter's only reading.
//
// RAW DESCRIPTORS, never os.File: a device the runtime's poller takes as pollable makes a
// non-blocking read wait in the poller rather than answer (measured 2026-12-07, a /ready
// that never answered).
func sysgenid() (uint32, error) {
	fd, err := unix.Open(sysgenidPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)

	page, err := unix.Mmap(fd, 0, os.Getpagesize(), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return 0, err
	}
	defer unix.Munmap(page) //nolint:errcheck // an unmap's failure leaves a page mapped, never a wrong count

	if len(page) < 4 {
		return 0, errors.New("the generation counter's page is shorter than its counter")
	}

	return binary.LittleEndian.Uint32(page[:4]), nil
}

// midrPath is an arm64 processor's identification register, which its /proc/cpuinfo
// names no model by.
const midrPath = "/sys/devices/system/cpu/cpu0/regs/identification/midr_el1"

// cpuModel is the first processor's model name in /proc/cpuinfo, or on arm64, which names
// none there, its identification register.
func cpuModel() (string, error) {
	model, err := cpuInfoModel()
	if err == nil || !errors.Is(err, errNoModel) {
		return model, err
	}

	midr, rerr := os.ReadFile(midrPath)
	if rerr != nil {
		return "", errors.Join(err, rerr)
	}

	if m := strings.TrimSpace(string(midr)); m != "" {
		return "midr_el1 " + m, nil
	}

	return "", err
}

var errNoModel = errors.New("/proc/cpuinfo names no model")

func cpuInfoModel() (string, error) {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return "", err
	}
	defer f.Close()

	s := bufio.NewScanner(f)
	for s.Scan() {
		name, value, ok := strings.Cut(s.Text(), ":")
		if ok && strings.TrimSpace(name) == "model name" {
			return strings.TrimSpace(value), nil
		}
	}

	if err := s.Err(); err != nil {
		return "", err
	}

	return "", errNoModel
}
