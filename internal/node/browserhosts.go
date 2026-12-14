package node

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/billet-dev/billet/internal/guestbrowser"
	"github.com/billet-dev/billet/internal/nodeapi"
	"github.com/billet-dev/billet/internal/provider"
)

// browserHosts asks a running session's engine for the hostnames its requests named
// (#1587), and answers the engine's record, the guest's word, held to its bounds by the
// engine's client. An engine that records none for this launch, or is too old to, is
// answered unrecorded, which no asking again changes; anything else that could not be asked
// is an error, which the plane reads as a record not read.
func (r *Runner) browserHosts(ctx context.Context, cmd nodeapi.WorkspaceCommand, out *nodeapi.WorkspaceResult) error {
	name, err := instanceOf(cmd.Compute)
	if err != nil {
		return err
	}

	if cmd.Browser == nil {
		return errors.New("a browser session's hosts name no session")
	}

	host, err := capability[provider.BrowserHost](r.provider, "run a browser session")
	if err != nil {
		return err
	}

	session := cmd.Browser.Session

	launch, err := r.launchOf(ctx, host, cmd.Compute, name, session, cmd.Browser.Launch)
	if err != nil {
		return err
	}

	recorded, err := engineCall(ctx, host, name, session, func(conn net.Conn) (guestbrowser.RecordedHosts, error) {
		return guestbrowser.HostsOn(ctx, conn, launch)
	})

	switch {
	case errors.Is(err, guestbrowser.ErrEngineTooOld):
		out.Hosts = &nodeapi.BrowserHosts{Hosts: []nodeapi.BrowserHost{}, Unrecorded: nodeapi.HostsUnrecordedEngineTooOld}

		return nil
	case errors.Is(err, guestbrowser.ErrNotRecording):
		out.Hosts = &nodeapi.BrowserHosts{Hosts: []nodeapi.BrowserHost{}, Unrecorded: nodeapi.HostsUnrecordedNotRecording}

		return nil
	case err != nil:
		return fmt.Errorf("read the hosts of session %s: %w", session, err)
	}

	answer := nodeapi.BrowserHosts{Hosts: make([]nodeapi.BrowserHost, 0, len(recorded.Hosts)),
		NotHostnames: recorded.NotHostnames, Dropped: recorded.Dropped}
	for _, h := range recorded.Hosts {
		answer.Hosts = append(answer.Hosts, nodeapi.BrowserHost{Host: h.Host, Requests: h.Requests, Answered: h.Answered})
	}

	out.Hosts = &answer

	return nil
}
