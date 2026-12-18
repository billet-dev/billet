package app

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A NODE THAT CANNOT MAKE THE DEPLOYMENT'S IDENTITY WAITS FOR ITS CONTROL PLANE'S (#2286): where its
// unit cannot write the control plane's state directory, it takes the identity the control plane
// makes once it appears; past its bound it says to start the control plane first, never minting one
// of its own; and an error that is no refusal of a write is answered at once, never waited out.
func TestANodeThatCannotMakeTheIdentityWaitsForItsControlPlanes(t *testing.T) {
	t.Parallel()

	const id = "0123456789abcdef0123456789abcdef"

	for name, refused := range map[string]error{
		"read-only": fmt.Errorf("state: write deployment id: %w", &fs.PathError{Op: "open", Path: "x", Err: syscall.EROFS}),
		"denied":    fmt.Errorf("state: write deployment id: %w", &fs.PathError{Op: "open", Path: "x", Err: fs.ErrPermission}),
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
