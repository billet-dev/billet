package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/state"
)

// A NODE THAT CANNOT MAKE THE DEPLOYMENT'S IDENTITY WAITS FOR ITS CONTROL PLANE'S (#2286): where its
// unit cannot write the control plane's state directory, it takes the identity the control plane
// makes once it appears; past its bound it says to start the control plane first, never minting one
// of its own; and an error that is no refusal of a write is answered at once, never waited out.
func TestANodeThatCannotMakeTheIdentityWaitsForItsControlPlanes(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef"

	for name, refused := range map[string]error{
		"read-only": fmt.Errorf("state: write deployment id: %w %w", state.ErrIdentityNotCreated,
			&fs.PathError{Op: "open", Path: "x", Err: syscall.EROFS}),
		"denied": fmt.Errorf("state: write deployment id: %w %w", state.ErrIdentityNotCreated,
			&fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}),
	} {
		var peeks atomic.Int32

		mint := func() (string, error) { return "", refused }
		peek := func() (string, bool, error) { return id, peeks.Add(1) >= 3, nil }

		got, err := nodeDeploymentIDBeside("/srv/state", mint, peek, 10*time.Second, time.Millisecond)
		if err != nil || got != id || peeks.Load() < 3 {
			t.Errorf("%s: answered %q, %v after %d peeks; want the control plane's identity once it appears", name, got,
				err, peeks.Load())
		}

		// NEVER MADE: past the bound, the error says why and what to do, within a guard of its own so
		// a wait that never ends fails here rather than hanging the package.
		never := func() (string, bool, error) { return "", false, nil }
		type answer struct {
			id  string
			err error
		}

		bounded := make(chan answer, 1)

		go func() {
			got, err := nodeDeploymentIDBeside("/srv/state", mint, never, 20*time.Millisecond, time.Millisecond)
			bounded <- answer{got, err}
		}()

		select {
		case a := <-bounded:
			if a.err == nil || a.id != "" || !strings.Contains(a.err.Error(), "start billet-server first") ||
				!errors.Is(a.err, refused) {
				t.Errorf("%s: with no identity ever made answered %q, %v; want the bound's error naming the control plane",
					name, a.id, a.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: a node waited past its bound for an identity never made", name)
		}
	}

	// A REFUSAL AFTER THE FILE WAS MADE IS NO WAIT: the node's own write failing is its answer, never
	// a reason to take what the file holds.
	afterMade := fmt.Errorf("state: sync state dir: %w", &fs.PathError{Op: "sync", Path: "x", Err: fs.ErrPermission})
	if _, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return "", afterMade },
		func() (string, bool, error) {
			t.Error("a failure after the file was made peeked")
			return id, true, nil
		},
		time.Second, time.Millisecond); !errors.Is(err, afterMade) {
		t.Errorf("a permission failure after the file was made answered %v, want it at once", err)
	}

	// A FILE STILL BEING WRITTEN is looked at again, not answered.
	reads := 0
	if got, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return "", refusedWrite() },
		func() (string, bool, error) {
			reads++
			if reads < 3 {
				return "", false, errors.New("state: deployment-id is empty")
			}

			return id, true, nil
		}, 10*time.Second, time.Millisecond); err != nil || got != id {
		t.Errorf("an identity read mid-write answered %q, %v; want it once whole", got, err)
	}

	// AN IDENTITY THAT NEVER READS WHOLE is looked at until the bound and no longer, on a synctest
	// bubble's clock, and ends with the refusal and the read's error kept.
	synctest.Test(t, func(t *testing.T) {
		corrupt := errors.New("state: deployment-id: not a deployment id")
		began := time.Now()

		_, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return "", refusedWrite() },
			func() (string, bool, error) { return "", false, corrupt }, time.Minute, time.Second)

		if took := time.Since(began); took != time.Minute {
			t.Errorf("an identity never read whole was waited on for %v, want its minute and no more", took)
		}

		if !errors.Is(err, state.ErrIdentityNotCreated) || !errors.Is(err, corrupt) {
			t.Errorf("an identity never read whole answered %v, want the refusal and the read's error", err)
		}
	})

	// ANOTHER ERROR IS NO WAIT: a disk that fails is answered at once.
	broken := errors.New("state: read deployment id: input/output error")
	peeked := false
	_, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return "", broken },
		func() (string, bool, error) { peeked = true; return id, true, nil }, time.Second, time.Millisecond)

	if !errors.Is(err, broken) || peeked {
		t.Errorf("an error that refuses no write answered %v, peeked %v; want it at once", err, peeked)
	}

	// MINTED where it may write it, as either role first started does.
	if got, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return id, nil },
		func() (string, bool, error) {
			t.Error("a node that made the identity peeked")
			return "", false, nil
		},
		time.Second, time.Millisecond); err != nil || got != id {
		t.Errorf("a node that may write the identity answered %q, %v", got, err)
	}
}

// refusedWrite is a creation of the identity refused, as state answers one.
func refusedWrite() error {
	return fmt.Errorf("state: write deployment id: %w %w", state.ErrIdentityNotCreated,
		&fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission})
}

// A NODE BESIDE A CONTROL PLANE THAT HAS NOT STARTED TAKES ITS IDENTITY ONCE MADE, through
// NodeDeploymentID itself (#2286): the control plane's state directory not writable to the node, the
// node is seen asleep in its wait (a synctest bubble, whose clock moves only once every goroutine in
// it is blocked) before the directory opens and the identity is made, and that identity is the one
// answered. Not as root, which writes it regardless.
func TestNodeDeploymentIDWaitsForTheControlPlanesIdentity(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes a directory its mode refuses, so no refusal is staged")
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		answered := make(chan [2]string, 1)

		go func() {
			id, err := NodeDeploymentID(&config.Config{Server: &config.ServerConfig{IdentityDir: dir}}, nil)
			answered <- [2]string{id, fmt.Sprint(err)}
		}()

		// ASLEEP IN ITS WAIT: refused, and polling, with nothing answered.
		synctest.Wait()

		select {
		case got := <-answered:
			t.Fatalf("NodeDeploymentID answered %q, %s before the directory opened; want it waiting", got[0], got[1])
		default:
		}

		// THE CONTROL PLANE'S FIRST START, which makes its directory its own and the identity.
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		made, err := state.DeploymentID(dir)
		if err != nil {
			t.Fatal(err)
		}

		if got := <-answered; got[0] != made {
			t.Errorf("NodeDeploymentID answered %q, %s; want the control plane's %q", got[0], got[1], made)
		}
	})
}

// A PROVED MISMATCH IS NEVER WAITED OUT (#2367): a node whose peek proves the control plane's
// identity directory holds another deployment than the configured one refuses at once, after one
// look, rather than for the whole bound in which a later read could lose the answer.
func TestANodeRefusesAProvedMismatchAtOnce(t *testing.T) {
	t.Parallel()

	refused := fmt.Errorf("state: write deployment id: %w %w", state.ErrIdentityNotCreated,
		&fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission})
	mismatch := fmt.Errorf("state: %w: another deployment", state.ErrDeploymentIDMismatch)

	var peeks atomic.Int32

	// THE SECOND LOOK FINDS AN IDENTITY, so a node that waited past the mismatch would take it and
	// fail here at once, rather than stall for the bound.
	peek := func() (string, bool, error) {
		if peeks.Add(1) == 1 {
			return "", false, mismatch
		}

		return "0123456789abcdef0123456789abcdef", true, nil
	}

	start := time.Now()

	_, err := nodeDeploymentIDBeside("/srv/state", func() (string, error) { return "", refused }, peek,
		time.Hour, time.Millisecond)
	if !errors.Is(err, state.ErrDeploymentIDMismatch) || peeks.Load() != 1 {
		t.Fatalf("a node whose peek proved a mismatch answered %v after %d peeks; want ErrDeploymentIDMismatch after one",
			err, peeks.Load())
	}

	if waited := time.Since(start); waited > time.Minute {
		t.Fatalf("a proved mismatch was waited on for %s", waited)
	}
}
