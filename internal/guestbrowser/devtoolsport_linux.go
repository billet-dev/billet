//go:build linux

package guestbrowser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/billet-dev/billet/internal/deadline"
)

// ephemeralPorts is where the kernel's ephemeral range begins in a MicroVM (ip_local_port_range
// 32768 60999, measured 2026-12-08): a fixed port below it is never one a connection is given.
const ephemeralPorts = 32768

// privilegedPorts is where the ports an account binds without a capability begin by default
// (ip_unprivileged_port_start; not yet read on the MicroVM's image): Chrome, as the browser
// account, holds none.
const privilegedPorts = 1024

// fixedPort says port is one a MicroVM's DevTools may listen on: one the browser account may bind,
// below the ephemeral range.
func fixedPort(port int) bool { return port >= privilegedPorts && port < ephemeralPorts }

// maxDevToolsAnswer bounds an answer read from Chrome's DevTools listener.
const maxDevToolsAnswer = 1 << 20

// targetID is a target's id as Chrome makes it.
var targetID = regexp.MustCompile(`^[0-9A-F]{32}$`)

// errPortUnproved is a DevTools listener at the engine's port not proved its pipe's Chrome's: it
// did not list the target the engine made over its pipe, or answered what is not Chrome's.
var errPortUnproved = errors.New("guestbrowser: the DevTools listener is not proved the pipe's Chrome's")

// errNotListening is a DevTools port nothing answers at yet: a connection refused, and nothing
// else.
var errNotListening = errors.New("guestbrowser: nothing answers at the DevTools port yet")

// provePort proves the DevTools listener at the engine's fixed port is its pipe's own Chrome
// (ADR-057): a target it makes over the pipe, which only that Chrome holds, is found by its id at
// the port, and the browser target's path is read there and held to the engine's grammar; the
// host and port Chrome's answer names are never dialled. The target is closed whatever is found.
// A port nothing answers at yet is asked again within the bound; anything else is
// could-not-tell, refused. ONE THAT ACCEPTS AND HAS NOT ANSWERED IS WAITED FOR as long: a first
// start whose pages are still being fetched is slow and healthy (#2620).
func (e *Engine) provePort(ctx context.Context, b *browser) error {
	ctx, cancel := context.WithTimeout(ctx, e.firstStart(portFileBound))
	defer cancel()

	var created struct {
		TargetID string `json:"targetId"`
	}

	if err := b.cdp.Call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}, &created); err != nil {
		return err
	}

	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.WithoutCancel(ctx), closeBound)
		_ = b.cdp.Call(closeCtx, "", "Target.closeTarget", map[string]any{"targetId": created.TargetID}, nil) //nolint:errcheck // a target that would not close is the launch's, which its stop ends
		closeCancel()
	}()

	if !targetID.MatchString(created.TargetID) {
		return fmt.Errorf("%w: the pipe made a target %q", errPortUnproved, created.TargetID)
	}

	wait := time.NewTimer(verifyPoll)
	defer wait.Stop()

	refused := false

	for {
		path, err := devtoolsPath(ctx, e.cfg.DevToolsPort, created.TargetID)
		if err == nil {
			b.port, b.path = e.cfg.DevToolsPort, path

			return nil
		}

		if !errors.Is(err, errNotListening) {
			// THE BOUND ENDED THE REQUEST, no answer did: a port that had only refused is still one
			// nothing answered at.
			if ended := deadline.Passed(ctx, time.Now()); refused && ended != nil && deadline.Timeout(err) {
				return fmt.Errorf("%w: %w", errNotListening, ended)
			}

			return err
		}

		refused = true

		wait.Reset(verifyPoll)

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", err, ctx.Err())
		case <-wait.C:
		}

		// PAST ITS BOUND, never asked again: a poll and the bound can fire together.
		if ended := deadline.Passed(ctx, time.Now()); ended != nil {
			return fmt.Errorf("%w: %w", err, ended)
		}
	}
}

// devtoolsClient asks Chrome's DevTools listener on the loopback, following no redirect. ITS
// REQUEST'S CONTEXT IS ITS ONE BOUND: chromeTransport's own, the CDP proxy's, is shorter than what a
// validation's start is given (Config.FirstStart), and refused a Chrome that was only slow.
var devtoolsClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true, Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// devtoolsPath asks the listener at port for its targets and finds target among them, then for
// its browser target's path, which it answers if it is of the engine's grammar.
func devtoolsPath(ctx context.Context, port int, target string) (string, error) {
	var targets []struct {
		ID string `json:"id"`
	}

	if err := askDevTools(ctx, port, "/json/list", &targets); err != nil {
		return "", err
	}

	if !slices.ContainsFunc(targets, func(t struct {
		ID string `json:"id"`
	},
	) bool {
		return t.ID == target
	}) {
		return "", fmt.Errorf("%w: it lists no target the pipe made", errPortUnproved)
	}

	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}

	if err := askDevTools(ctx, port, "/json/version", &version); err != nil {
		return "", err
	}

	// ONLY THE PATH: the host and port it names are never dialled.
	u, err := url.Parse(version.WebSocketDebuggerURL)
	if err != nil || !validBrowserPath(u.Path) {
		return "", fmt.Errorf("%w: its browser target's path is not of the engine's grammar", errPortUnproved)
	}

	return u.Path, nil
}

// askDevTools reads what the listener at port answers at path into v: a connection refused is
// errNotListening, asked again; any other failure to ask, and an answer that is not one JSON value
// of its bound with status 200, is errPortUnproved, refused at once.
func askDevTools(ctx context.Context, port int, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+path, http.NoBody)
	if err != nil {
		return err
	}

	resp, err := devtoolsClient.Do(req)

	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("%w: %w", errNotListening, err)
	case err != nil:
		// ANYTHING BUT A REFUSAL is no port to ask again, whatever it was.
		return fmt.Errorf("%w: %w", errPortUnproved, err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDevToolsAnswer+1))
	if err != nil {
		return err
	}

	if resp.StatusCode != http.StatusOK || len(body) > maxDevToolsAnswer || json.Unmarshal(body, v) != nil {
		return fmt.Errorf("%w: %s answered %d", errPortUnproved, path, resp.StatusCode)
	}

	return nil
}
