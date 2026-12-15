package config

import (
	"slices"
	"strings"
	"testing"
)

// WEB PUSH IS OFF UNLESS ASKED, ITS SERVICES DEFAULT TO THE MAJOR BROWSERS', AND ITS SUBJECT TO THE EDGE'S
// ORIGIN (#519).
func TestEdgePushIsOffUnlessAskedAndItsDefaultsAreTheBrowsers(t *testing.T) {
	t.Parallel()

	cfg, err := Load(writeConfig(t, edgeYAML(goodEdge)))
	if err != nil || cfg.Server.Edge.PushOn() {
		t.Fatalf("an edge that names no push: on %t, %v", cfg.Server.Edge.PushOn(), err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(goodEdge+"push:\n  enabled: false\n")))
	if err != nil || cfg.Server.Edge.PushOn() {
		t.Errorf("push named off: on %t, %v", cfg.Server.Edge.PushOn(), err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(goodEdge+"push:\n  enabled: true\n")))
	if err != nil || !cfg.Server.Edge.PushOn() || !slices.Equal(cfg.Server.Edge.PushServices(), DefaultPushServices) ||
		cfg.Server.Edge.PushSubject() != "https://billet.example.com" {
		t.Fatalf("push on with defaults: on %t, services %v, subject %q, %v", cfg.Server.Edge.PushOn(),
			cfg.Server.Edge.PushServices(), cfg.Server.Edge.PushSubject(), err)
	}

	cfg, err = Load(writeConfig(t, edgeYAML(goodEdge+
		"push:\n  enabled: true\n  services: [push.example.com, \"*.push.example.org\"]\n  subject: mailto:ops@example.com\n")))
	if err != nil || !slices.Equal(cfg.Server.Edge.PushServices(), []string{"push.example.com", "*.push.example.org"}) ||
		cfg.Server.Edge.PushSubject() != "mailto:ops@example.com" {
		t.Errorf("push with its own services and subject: %v, %q, %v", cfg.Server.Edge.PushServices(),
			cfg.Server.Edge.PushSubject(), err)
	}

	for _, s := range DefaultPushServices {
		if err := CheckPushService(s); err != nil {
			t.Errorf("a default: %v", err)
		}
	}

	// THE HOST OPEN-SOURCE CHROMIUM SUBSCRIBES AT IS A DEFAULT, measured delivering on 2026-12-15 (ADR-063).
	if !slices.Contains(DefaultPushServices, "jmt17.google.com") {
		t.Error("the defaults do not name jmt17.google.com, where open-source Chromium subscribes")
	}
}

// A PUSH SERVICE IS A HOST, OR ONE WILDCARD LABEL AND A DOMAIN, and a subject one a push service can reach.
func TestEdgePushServicesAndSubjectAreRefusedWhenNotUsable(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, block, want string }{
		{"a bare name", "push:\n  enabled: true\n  services: [localhost]\n", `"localhost" is not a push service's host`},
		{"a wildcard over a TLD", "push:\n  enabled: true\n  services: [\"*.com\"]\n", `"*.com" is not a push service's host`},
		{"a wildcard inside", "push:\n  enabled: true\n  services: [\"a.*.example.com\"]\n", "lower-case letters"},
		{"upper case", "push:\n  enabled: true\n  services: [Push.Example.com]\n", "lower-case letters"},
		{"an address", "push:\n  enabled: true\n  services: [10.0.0.1]\n", "is an address"},
		{"twice", "push:\n  enabled: true\n  services: [push.example.com, push.example.com]\n", "names \"push.example.com\" twice"},
		{"a subject that is neither", "push:\n  enabled: true\n  subject: ops@example.com\n", "must be a mailto: address"},
		{"an empty mailto", "push:\n  enabled: true\n  subject: \"mailto:\"\n", "must be a mailto: address"},
		{"an https with no host", "push:\n  enabled: true\n  subject: \"https://\"\n", "must be a mailto: address"},
		{"a mailto with no domain", "push:\n  enabled: true\n  subject: \"mailto:ops\"\n", "must be a mailto: address"},
		{"a mailto with an empty label", "push:\n  enabled: true\n  subject: \"mailto:ops@.\"\n", "must be a mailto: address"},
		{"a mailto with two dots", "push:\n  enabled: true\n  subject: \"mailto:ops..alerts@example.com\"\n", "must be a mailto: address"},
		{"a mailto on a name that is no host", "push:\n  enabled: true\n  subject: \"mailto:ops@exa_mple.com\"\n", "must be a mailto: address"},
		{"a mailto with a query", "push:\n  enabled: true\n  subject: \"mailto:ops?alerts@example.com\"\n", "must be a mailto: address"},
		{"a mailto with a fragment", "push:\n  enabled: true\n  subject: \"mailto:ops#alerts@example.com\"\n", "must be a mailto: address"},
		{"a mailto quoted", "push:\n  enabled: true\n  subject: 'mailto:\"ops\"@example.com'\n", "must be a mailto: address"},
		{"a mailto with a name", "push:\n  enabled: true\n  subject: \"mailto:Ops <ops@example.com>\"\n", "must be a mailto: address"},
		{"a mailto with a port", "push:\n  enabled: true\n  subject: \"mailto:ops@example.com:443\"\n", "must be a mailto: address"},
		{"a mailto ending in a dot", "push:\n  enabled: true\n  subject: \"mailto:ops@example.\"\n", "must be a mailto: address"},
		{"an upper-case scheme", "push:\n  enabled: true\n  subject: \"HTTPS://ops.example.com\"\n", "must be a mailto: address"},
	} {
		_, err := Load(writeConfig(t, edgeYAML(goodEdge+tc.block)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want one saying %q", tc.name, err, tc.want)
		}
	}

	// AN EDGE SERVED OVER HTTP HAS NO ORIGIN A PUSH SERVICE TAKES AS A SUBJECT: one must be named.
	plain := strings.Replace(goodEdge, "public_url: https://Billet.Example.com", "public_url: http://127.0.0.1:8443", 1)
	if _, err := Load(writeConfig(t, edgeYAML(plain+"push:\n  enabled: true\n"))); err == nil ||
		!strings.Contains(err.Error(), "name server.edge.push.subject") {
		t.Errorf("an http edge's push with no subject: %v", err)
	}
	if _, err := Load(writeConfig(t, edgeYAML(plain+"push:\n  enabled: true\n  subject: mailto:ops@example.com\n"))); err != nil {
		t.Errorf("an http edge's push with a subject: %v", err)
	}
	// A DEPLOYMENT THAT SENDS NOTHING IS ASKED NO SUBJECT.
	if _, err := Load(writeConfig(t, edgeYAML(plain+"push:\n  enabled: false\n"))); err != nil {
		t.Errorf("an http edge's push turned off: %v", err)
	}
}
