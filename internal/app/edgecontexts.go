package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/billet-dev/billet/internal/alloc"
	"github.com/billet-dev/billet/internal/api"
	"github.com/billet-dev/billet/internal/application"
	"github.com/billet-dev/billet/internal/browser"
	"github.com/billet-dev/billet/internal/browserctl"
	"github.com/billet-dev/billet/internal/guestbrowser"
)

// edgeContexts is where the API creates, reads and deletes an application's browser
// contexts (#1023): the ledger, through the allocator. A context's saved state is the
// controller's to carry; the edge records and reads what the ledger holds of it.
type edgeContexts struct {
	a contextLedger
	// strict says a context may be strict (#1565): the deployment measures sessions' egress.
	strict bool
}

// contextLedger is what a context's routes read and write of the ledger.
type contextLedger interface {
	CreateBrowserContext(ctx context.Context, req alloc.BrowserContextRequest) (browser.Context, error)
	BrowserContextOf(ctx context.Context, applicationID, id string) (alloc.BrowserContextView, error)
	BrowserContextByExternalID(ctx context.Context, applicationID, externalID string) (alloc.BrowserContextView,
		error)
	DeleteBrowserContextOf(ctx context.Context, applicationID, id, by string) (alloc.BrowserContextView, error)
	ContextRuns(ctx context.Context, applicationID, contextID string, after alloc.ContextRunPlace, limit int) (
		[]browser.ContextRun, *alloc.ContextRunPlace, error)
	ReloginReport(ctx context.Context, applicationID string, window time.Duration) (browser.ReloginReport, error)
	SetContextStrict(ctx context.Context, applicationID, id string, strict bool, by string) (alloc.BrowserContextView,
		error)
	ClearContextEgressPin(ctx context.Context, applicationID, id, by string) (alloc.BrowserContextView, error)
}

var (
	_ contextLedger = (*alloc.Allocator)(nil)
	_ api.Contexts  = (*edgeContexts)(nil)
)

func (e *edgeContexts) Create(ctx context.Context, req api.ContextCreate) (api.BrowserContextView, error) {
	// THE IDENTITY ITS SESSIONS CHOOSE, checked and given its defaults as a session's
	// start does, so what is recorded is what a session will ask.
	if req.Strict && !e.strict {
		return api.BrowserContextView{}, api.ErrStrictNotOffered
	}

	chosen, err := browserctl.ContextIdentity(req.Identity)
	if err != nil {
		return api.BrowserContextView{}, &api.BrowserRefusal{Reason: refusalWords(err)}
	}

	c, err := e.a.CreateBrowserContext(ctx, alloc.BrowserContextRequest{ApplicationID: req.ApplicationID,
		KeyID: req.KeyID, ExternalID: req.ExternalID, Chosen: chosen, EgressPool: req.EgressPool,
		Stealth: req.Stealth, AllowedHosts: req.AllowedHosts, Strict: req.Strict})
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(alloc.BrowserContextView{Context: c, Status: browser.StatusEmpty})
}

func (e *edgeContexts) Context(ctx context.Context, applicationID, id string) (api.BrowserContextView, error) {
	v, err := e.a.BrowserContextOf(ctx, applicationID, id)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v)
}

func (e *edgeContexts) ByExternalID(ctx context.Context, applicationID, externalID string,
) (api.BrowserContextView, error) {
	v, err := e.a.BrowserContextByExternalID(ctx, applicationID, externalID)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v)
}

func (e *edgeContexts) Delete(ctx context.Context, applicationID, id, by string) (api.BrowserContextView, error) {
	v, err := e.a.DeleteBrowserContextOf(ctx, applicationID, id, by)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	// THE DELETION IS THE FACT: an identity that does not decode is answered absent, never as
	// a deletion that could not be told, which a caller would ask again and be told is gone.
	view, err := contextView(v)
	if err != nil {
		return api.BrowserContextView{Context: v.Context, Ready: v.Ready, Status: v.Status}, nil //nolint:nilerr // the deletion committed; only its rendering failed
	}

	return view, nil
}

func (e *edgeContexts) Relogins(ctx context.Context, applicationID string, window time.Duration,
) (browser.ReloginReport, error) {
	report, err := e.a.ReloginReport(ctx, applicationID, window)

	switch {
	case errors.Is(err, alloc.ErrReloginTooManyRuns):
		return browser.ReloginReport{}, fmt.Errorf("%w: %w", api.ErrReloginTooManyRuns, err)
	case err != nil:
		return browser.ReloginReport{}, contextRefusal(err)
	}

	return report, nil
}

func (e *edgeContexts) Runs(ctx context.Context, applicationID, id string, after alloc.ContextRunPlace, limit int,
) ([]browser.ContextRun, *alloc.ContextRunPlace, error) {
	runs, next, err := e.a.ContextRuns(ctx, applicationID, id, after, limit)
	if err != nil {
		return nil, nil, contextRefusal(err)
	}

	return runs, next, nil
}

func (e *edgeContexts) SetStrict(ctx context.Context, applicationID, id string, strict bool, by string,
) (api.BrowserContextView, error) {
	if strict && !e.strict {
		return api.BrowserContextView{}, api.ErrStrictNotOffered
	}

	v, err := e.a.SetContextStrict(ctx, applicationID, id, strict, by)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v)
}

func (e *edgeContexts) ClearPin(ctx context.Context, applicationID, id, by string) (api.BrowserContextView, error) {
	v, err := e.a.ClearContextEgressPin(ctx, applicationID, id, by)
	if err != nil {
		return api.BrowserContextView{}, contextRefusal(err)
	}

	return contextView(v)
}

// contextRefusal is a context's refusal in the API's words.
func contextRefusal(err error) error {
	if exists, ok := errors.AsType[*alloc.ContextExists](err); ok {
		return &api.ContextExists{ID: exists.ID}
	}

	switch {
	// AN APPLICATION GONE SINCE ITS KEY WAS READ is one that does not stand.
	case errors.Is(err, alloc.ErrApplicationNotFound), errors.Is(err, alloc.ErrApplicationRemoved):
		return api.ErrNoApplication
	case errors.Is(err, alloc.ErrBrowserContextNotFound):
		return api.ErrNoContext
	case errors.Is(err, alloc.ErrContextLocked):
		return api.ErrContextLocked
	case errors.Is(err, alloc.ErrBrowserContextRefused):
		return &api.BrowserRefusal{Reason: contextRefusalWords(err)}
	case errors.Is(err, alloc.ErrAllowedHosts):
		return &api.BrowserRefusal{Reason: allowedHostsWords(err)}
	case errors.Is(err, application.ErrStoredAllowedHosts):
		return fmt.Errorf("%w: %w", api.ErrAllowedHostsUnreadable, err)
	}

	// A QUOTA'S REFUSAL is answered as it is, naming its quota.
	return err
}

// contextRefusalWords is a context's refusal in billet's own words, without the sentinel
// before them.
func contextRefusalWords(err error) string {
	msg, prefix := err.Error(), alloc.ErrBrowserContextRefused.Error()+": "
	if i := len(prefix); len(msg) > i && msg[:i] == prefix {
		return msg[i:]
	}

	return "the browser context request is not one this control plane offers"
}

// contextView is v with its identity split, as a session's is: the fields its sessions
// choose, and the guest's own its READY version's session reported. AN IDENTITY THE LEDGER
// HOLDS THAT DOES NOT DECODE is could-not-tell, never a context answered without it.
func contextView(v alloc.BrowserContextView) (api.BrowserContextView, error) {
	out := api.BrowserContextView{Context: v.Context, Ready: v.Ready, Status: v.Status, Egress: v.Egress}

	raw := v.Context.Pinned
	if raw == "" {
		raw = v.Context.Chosen
	}

	var fields map[string]any
	if err := json.Unmarshal([]byte(raw), &fields); err != nil || fields == nil {
		return api.BrowserContextView{}, fmt.Errorf("app: browser context %s's identity does not decode", v.Context.ID)
	}

	out.Identity = map[string]any{}

	for name, value := range fields {
		if slices.Contains(guestbrowser.GuestFields, name) {
			// A GUEST FIELD IS THE GUEST'S WORD, only once a READY version pinned it.
			if v.Context.Pinned != "" && !emptyValue(value) {
				if out.GuestReport == nil {
					out.GuestReport = map[string]any{}
				}

				out.GuestReport[name] = value
			}

			continue
		}

		out.Identity[name] = value
	}

	return out, nil
}
