package config

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"slices"
	"strings"
)

// EdgePushConfig turns on web push (#519): a person's device is told when their workspace's agent finishes
// or waits for them, through the push service their browser chose, which must be one Services allows.
type EdgePushConfig struct {
	// Enabled turns it on. Off, the push routes answer that push is not offered and nothing is sent.
	Enabled bool `yaml:"enabled"`
	// Services are the push services a subscription's endpoint may name, each an exact host or "*." and
	// a domain for any host below it; DefaultPushServices when empty.
	Services []string `yaml:"services,omitempty"`
	// Subject is who a push service contacts about this deployment's messages (RFC 8292): a mailto: or an
	// https: URL, the edge's public origin when empty.
	Subject string `yaml:"subject,omitempty"`
}

// DefaultPushServices are the major browsers' push services: Chromium browsers' (FCM, and the host
// open-source Chromium builds subscribe at), Firefox's, Apple's (Safari and installed web apps on iOS and
// macOS) and Windows', whose hosts vary by region below one domain. JMT17 IS MEASURED: open-source Chromium
// 159 (Playwright's build) subscribed at https://jmt17.google.com/fcm/send/..., which delivered billet's push
// to its worker, on 2026-12-15 (ADR-063).
var DefaultPushServices = []string{
	"fcm.googleapis.com",
	"jmt17.google.com",
	"updates.push.services.mozilla.com",
	"web.push.apple.com",
	"*.notify.windows.com",
}

// MaxPushServices bounds the services a deployment allows.
const MaxPushServices = 32

// PushOn says web push is on.
func (e *EdgeConfig) PushOn() bool { return e != nil && e.Push != nil && e.Push.Enabled }

// PushServices are the services a subscription may name.
func (e *EdgeConfig) PushServices() []string {
	if e == nil || e.Push == nil || len(e.Push.Services) == 0 {
		return DefaultPushServices
	}

	return e.Push.Services
}

// PushSubject is who a push service contacts about this deployment's messages.
func (e *EdgeConfig) PushSubject() string {
	if e == nil || e.Push == nil || e.Push.Subject == "" {
		return e.Origin()
	}

	return e.Push.Subject
}

// validContact says subject is a mailto: with an address (something@a.domain) or an https: URL with a host,
// with no space or control character.
func validContact(subject string) bool {
	if strings.ContainsAny(subject, " \t\r\n") {
		return false
	}
	if addr, ok := strings.CutPrefix(subject, "mailto:"); ok {
		// ONE MAILBOX, as net/mail reads an address and no other way, on a domain of DNS labels.
		if strings.ContainsAny(addr, "?#%") {
			return false
		}
		parsed, err := mail.ParseAddress(addr)
		if err != nil || parsed.Name != "" || parsed.Address != addr {
			return false
		}
		_, domain, _ := strings.Cut(addr, "@")
		labels := strings.Split(domain, ".")

		return len(labels) >= 2 &&
			!slices.ContainsFunc(labels, func(l string) bool { return !dnsLabel(strings.ToLower(l)) })
	}
	// SPELLED AS IT IS SENT: url.Parse lowers a scheme the signer then reads as written.
	if !strings.HasPrefix(subject, "https://") {
		return false
	}
	u, err := url.Parse(subject)

	return err == nil && u.Hostname() != "" && u.User == nil
}

// CheckPushService refuses a push service that is not a lower-case DNS name of at least two labels, or "*."
// and one of at least two labels: never a bare top-level domain, an address or a wildcard in the middle.
func CheckPushService(name string) error {
	host, wildcard := strings.CutPrefix(name, "*.")
	labels := strings.Split(host, ".")
	if len(labels) < 2 || (wildcard && len(labels) < 2) || len(host) > 253 {
		return fmt.Errorf("%q is not a push service's host", name)
	}
	allDigits := true
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("%q is not a push service's host", name)
		}
		for i := range len(l) {
			c := l[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return fmt.Errorf("%q is not a push service's host: lower-case letters, digits and hyphens", name)
			}
			if c < '0' || c > '9' {
				allDigits = false
			}
		}
	}
	if allDigits || numericEnd(host) {
		return fmt.Errorf("%q is an address, not a push service's host", name)
	}

	return nil
}

// pushErrors checks server.edge.push: services the grammar admits, each once and not too many, and a
// subject a push service can use.
func (e *EdgeConfig) pushErrors() []error {
	p := e.Push
	if p == nil {
		return nil
	}

	var errs []error

	if len(p.Services) > MaxPushServices {
		errs = append(errs, fmt.Errorf("server.edge.push.services names %d; at most %d", len(p.Services),
			MaxPushServices))
	}
	seen := map[string]bool{}
	for i, s := range p.Services {
		if err := CheckPushService(s); err != nil {
			errs = append(errs, fmt.Errorf("server.edge.push.services[%d]: %w", i, err))
		}
		if seen[s] {
			errs = append(errs, fmt.Errorf("server.edge.push.services names %q twice", s))
		}
		seen[s] = true
	}

	// A SUBJECT IS ASKED OF A DEPLOYMENT THAT SENDS, and must be one a push service can contact: a mail
	// address, or an https URL naming a host.
	if !p.Enabled {
		return errs
	}
	subject := e.PushSubject()
	switch {
	case validContact(subject):
	case p.Subject == "":
		errs = append(errs, errors.New("server.edge.push needs a subject a push service can contact: the edge's "+
			"public_url is not https, so name server.edge.push.subject (mailto: or https:)"))
	default:
		errs = append(errs, errors.New("server.edge.push.subject must be a mailto: address or an https: URL "+
			"naming a host"))
	}

	return errs
}
