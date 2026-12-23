//go:build !linux

package agentguest

import (
	"errors"

	"github.com/billet-dev/billet/internal/agentauth"
)

// ErrMounted is a target that already holds a CephFS mount.
var ErrMounted = errors.New("agentguest: a home is already mounted there")

var errNotLinux = errors.New("agentguest: a credential home is mounted only in a Linux guest")

// Mount refuses: a home is mounted by a Linux guest's kernel client.
func Mount(agentauth.Home, string, int, int) error { return errNotLinux }

// Unmount refuses for the same reason.
func Unmount(string) error { return errNotLinux }

// MountNFS refuses for the same reason.
func MountNFS(agentauth.NFSHome, string) error { return errNotLinux }

// makeAgentDirs refuses for the same reason.
func makeAgentDirs(string, string, *agentauth.NFSHome, *agentauth.Home, HomeOwner, bool) error {
	return errNotLinux
}

// The filesystem types a home is mounted as, as the mount table names them.
const (
	cephType = "ceph"
	nfsType  = "nfs4"
)

// ErrNoHome is a target at which no home of either kind is mounted.
var ErrNoHome = errors.New("agentguest: no home is mounted there")

// MountedHome refuses for the same reason.
func MountedHome(agentauth.GuestHome, string) error { return errNotLinux }

// HomeAt refuses for the same reason.
func HomeAt(string) error { return errNotLinux }

// UnmountMount refuses for the same reason.
func UnmountMount(string, uint64) error { return errNotLinux }

// HomeMountID refuses for the same reason.
func HomeMountID(string) (uint64, error) { return 0, errNotLinux }

// FlushHome refuses for the same reason.
func FlushHome(string) error { return errNotLinux }

// CephHomeMounted refuses for the same reason.
func CephHomeMounted(string) (bool, error) { return false, errNotLinux }

// NoHomeLeft refuses for the same reason.
func NoHomeLeft(string) error { return errNotLinux }
