package config

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// TokenBrokerConfig is server.token_broker: this deployment takes its installation
// tokens from a broker over mutual TLS, and holds no App key at all.
type TokenBrokerConfig struct {
	// URL is the broker's address, https only, because a client certificate and an
	// installation token cross it.
	URL string `yaml:"url"`
	// CAFile names the PEM bundle the broker's certificate is verified against.
	// Absent, the system's roots.
	CAFile string `yaml:"ca_file,omitempty"`
	// ClientKeyPath is the key this host proves its deployment with, which `billet
	// broker client-key` creates. The broker knows it by fingerprint. It belongs to
	// this host: a standby or a restored host makes and registers its own.
	ClientKeyPath string `yaml:"client_key_path"`
}

// validateTokenBroker checks the block. Whether a target also names a key is
// validateTargetKeyPaths's to say.
func (s *ServerConfig) validateTokenBroker() []error {
	b := s.TokenBroker
	if b == nil {
		return nil
	}

	var errs []error

	u, err := url.Parse(b.URL)

	switch {
	case b.URL == "":
		errs = append(errs, errors.New("server.token_broker.url is required"))
	case err != nil || u.Host == "":
		errs = append(errs, fmt.Errorf("server.token_broker.url %q is not a URL", b.URL))
	case u.Scheme != "https":
		errs = append(errs, fmt.Errorf("server.token_broker.url %q must be https: a client certificate and "+
			"an installation token cross it", b.URL))
	case u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSuffix(u.Path, "/") != "":
		errs = append(errs, fmt.Errorf("server.token_broker.url %q must name only a scheme and a host", b.URL))
	}

	switch {
	case b.ClientKeyPath == "":
		errs = append(errs, errors.New("server.token_broker.client_key_path is required; "+
			"`billet broker client-key` creates the key there"))
	case !filepath.IsAbs(b.ClientKeyPath):
		errs = append(errs, fmt.Errorf("server.token_broker.client_key_path %q must be absolute", b.ClientKeyPath))
	case inDirectory(b.ClientKeyPath, s.IdentityDir):
		// THE IDENTITY DIRECTORY IS BILLET'S: it creates, renames and deletes files
		// there by name, and a restore replaces what it holds. A key that belongs to
		// this host and travels in no archive has no place in it.
		errs = append(errs, fmt.Errorf("server.token_broker.client_key_path %q is inside identity_dir %s; "+
			"put it outside, because that directory is restored and rotated whole", b.ClientKeyPath, s.IdentityDir))
	}

	if b.CAFile != "" && !filepath.IsAbs(b.CAFile) {
		errs = append(errs, fmt.Errorf("server.token_broker.ca_file %q must be absolute", b.CAFile))
	}

	return errs
}

func inDirectory(path, dir string) bool {
	if dir == "" {
		return false
	}

	rel, err := filepath.Rel(dir, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// BrokerConfig is the file `billet broker serve` reads. It is the broker's own and
// never a part of billet.yaml: the process holding the App keys holds nothing else,
// and a control plane's config never names one of them.
type BrokerConfig struct {
	// Listen is the address control planes dial, with the certificate they verify.
	Listen   string `yaml:"listen"`
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	// Apps are the Apps whose keys this broker holds.
	Apps []BrokerApp `yaml:"apps"`
	// Deployments are who may ask, and for what.
	Deployments []BrokerDeployment `yaml:"deployments"`
}

// BrokerApp is one App whose key this broker holds.
type BrokerApp struct {
	AppID int64 `yaml:"app_id"`
	// PrivateKeyPath is the App's key, under the rules billet.yaml's has.
	PrivateKeyPath string `yaml:"private_key_path"`
	// APIURL is the REST base, absent meaning the real GitHub.
	APIURL string `yaml:"api_url,omitempty"`
}

// BrokerDeployment is one deployment this broker serves.
type BrokerDeployment struct {
	// ID is the deployment's identity, as `billet broker client-key` printed it.
	ID string `yaml:"id"`
	// Clients are the fingerprints of the keys that prove this deployment, one per
	// host: an active-passive pair registers two.
	Clients []string `yaml:"clients"`
	// Installations are the only tokens this deployment may ask for.
	Installations []BrokerInstallation `yaml:"installations"`
}

// BrokerInstallation is one installation a deployment may have tokens for.
type BrokerInstallation struct {
	AppID          int64 `yaml:"app_id"`
	InstallationID int64 `yaml:"installation_id"`
	// Target is the GitHub path the deployment's target has: `owner` for an
	// organization, `owner/name` for a repository, whose tokens reach it alone.
	Target string `yaml:"target"`
	// ActionsRead adds `actions: read`, which reads GitHub's job records: without it
	// every job keeps an unknown queue time, and `tiers[].cache.publish: default-branch`
	// cannot work at all.
	ActionsRead bool `yaml:"actions_read,omitempty"`
	// ActionsWrite adds `actions: write`, which includes read: what a deployment
	// whose tier sets `retry.disrupted` needs to re-run a job billet disrupted, or
	// `retry.stranded` to cancel and re-run a run whose job GitHub stopped offering.
	ActionsWrite bool `yaml:"actions_write,omitempty"`
	// Kind is which of a target's Apps this is (ADR-025's amendment, #2149): `runner`,
	// absent being one, or a second App, `workspaces` or `comments`, whose tokens are a
	// read token and one repository's for a purpose billet names.
	Kind string `yaml:"kind,omitempty"`
	// Repositories are the owner/name of each repository a second App's tokens may reach where
	// its target is an organisation, and required there: an installation selecting a whole
	// organisation must not mean every repository of it by default. A repository target is
	// that repository alone, and names none.
	Repositories []string `yaml:"repositories,omitempty"`
}

// The kinds of a broker's registration (ADR-025's amendment).
const (
	BrokerKindRunner     = "runner"
	BrokerKindWorkspaces = "workspaces"
	BrokerKindComments   = "comments"
)

// EffectiveKind is the registration's kind, absent being a runner App's.
func (b *BrokerInstallation) EffectiveKind() string {
	if b.Kind == "" {
		return BrokerKindRunner
	}

	return b.Kind
}

// SecondApp says the registration is a target's second App's, a workspaces or comments App.
func (b *BrokerInstallation) SecondApp() bool {
	k := b.EffectiveKind()

	return k == BrokerKindWorkspaces || k == BrokerKindComments
}

// secondAppErrors refuses what a registration's kind cannot hold: a kind billet does not know,
// actions on a second App, repositories on a runner's or a repository target's, and an
// organisation's second App with none, or naming one outside the organisation or twice.
func (b *BrokerInstallation) secondAppErrors(at string, isRepository bool) []error {
	var errs []error

	switch b.EffectiveKind() {
	case BrokerKindRunner:
		if len(b.Repositories) > 0 {
			errs = append(errs, fmt.Errorf("%s.repositories is for a workspaces or comments App; a runner "+
				"App's tokens reach its target", at))
		}

		return errs
	case BrokerKindWorkspaces, BrokerKindComments:
	default:
		return []error{fmt.Errorf("%s.kind %q is not runner, workspaces or comments", at, b.Kind)}
	}

	if b.ActionsRead || b.ActionsWrite {
		errs = append(errs, fmt.Errorf("%s: actions_read and actions_write are a runner App's; a %s App's "+
			"tokens carry billet's own permissions for its purpose", at, b.Kind))
	}

	if isRepository {
		if len(b.Repositories) > 0 {
			errs = append(errs, fmt.Errorf("%s.repositories: a repository target is that repository alone, "+
				"and names no list", at))
		}

		return errs
	}

	if len(b.Repositories) == 0 {
		errs = append(errs, fmt.Errorf("%s.repositories is required for a %s App on an organisation: name "+
			"each repository its tokens may reach, as owner/name, since the installation's selection is "+
			"not this deployment's to widen", at, b.Kind))
	}

	seen := map[string]bool{}

	for _, repo := range b.Repositories {
		owner, _, ok := SplitRepository(repo)

		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s.repositories: %q is not owner/name", at, repo))
		case !strings.EqualFold(owner, b.Target):
			errs = append(errs, fmt.Errorf("%s.repositories: %s is not under the target %s", at, repo, b.Target))
		case seen[strings.ToLower(repo)]:
			errs = append(errs, fmt.Errorf("%s.repositories: %s is listed twice", at, repo))
		}

		seen[strings.ToLower(repo)] = true
	}

	return errs
}

// LoadBroker reads and validates the broker's file, refusing a key it does not know
// for the reason Parse does: a typo in the file deciding who may mint what should be
// loud.
func LoadBroker(path string) (*BrokerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read broker config %s: %w", path, err)
	}

	cfg, err := ParseBroker(path, data)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

// ParseBroker is LoadBroker over bytes already read.
func ParseBroker(name string, data []byte) (*BrokerConfig, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	var cfg BrokerConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("broker config %s: %w", name, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("broker config %s: %w", name, err)
	}

	return &cfg, nil
}

var (
	brokerDeploymentID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	brokerFingerprint  = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
)

// Validate refuses a registry that would hand one deployment's reach to another.
//
// AN INSTALLATION WHOSE WHOLE OWNER A DEPLOYMENT REACHES BELONGS TO THAT DEPLOYMENT
// ALONE. An organization target's token reaches every repository the installation
// does, so registering it beside any other deployment gives that one the first's
// reach, which is what this broker exists to end. Two deployments may share an
// installation only by repository, whose tokens are scoped to the repository.
func (c *BrokerConfig) Validate() error {
	var errs []error

	if c.Listen == "" {
		errs = append(errs, errors.New("listen is required"))
	}
	if c.CertFile == "" || c.KeyFile == "" {
		errs = append(errs, errors.New("cert_file and key_file are required: control planes verify this "+
			"broker before sending it anything"))
	}

	apps := make(map[int64]bool, len(c.Apps))

	for i := range c.Apps {
		app := &c.Apps[i]

		switch {
		case app.AppID <= 0:
			errs = append(errs, fmt.Errorf("apps[%d].app_id must be positive", i))
		case apps[app.AppID]:
			errs = append(errs, fmt.Errorf("apps[%d]: app %d is listed twice", i, app.AppID))
		}

		apps[app.AppID] = true

		if !filepath.IsAbs(app.PrivateKeyPath) {
			errs = append(errs, fmt.Errorf("apps[%d].private_key_path %q must be absolute", i, app.PrivateKeyPath))
		}
	}

	var (
		deployments = make(map[string]bool, len(c.Deployments))
		clients     = map[string]string{}
		// holders is every deployment holding something of one owner, and whole those
		// of them holding that owner as an organization. BY OWNER AND NOT BY INSTALLATION:
		// a second App installed there reaches the same repositories, whatever its ids.
		holders = map[string]map[string]bool{}
		whole   = map[string]bool{}
		// registered is who holds each target, in GitHub's own comparison, which ignores
		// case: one repository under two spellings, or under two Apps, is still one
		// repository, and two deployments would each reach it.
		registered = map[string]string{}
	)

	for i := range c.Deployments {
		d := &c.Deployments[i]
		where := fmt.Sprintf("deployments[%d]", i)

		switch {
		case !brokerDeploymentID.MatchString(d.ID):
			errs = append(errs, fmt.Errorf("%s.id %q is not a deployment's identity", where, d.ID))
		case deployments[d.ID]:
			errs = append(errs, fmt.Errorf("%s: deployment %s is listed twice", where, d.ID))
		}

		deployments[d.ID] = true

		if len(d.Clients) == 0 {
			errs = append(errs, fmt.Errorf("%s.clients is empty, so nothing could ever prove this deployment", where))
		}

		for _, client := range d.Clients {
			if !brokerFingerprint.MatchString(client) {
				errs = append(errs, fmt.Errorf("%s.clients: %q is not a fingerprint `billet broker client-key` prints",
					where, client))

				continue
			}

			// ONE KEY, ONE DEPLOYMENT: the key is the whole of who is calling.
			if other, dup := clients[client]; dup && other != d.ID {
				errs = append(errs, fmt.Errorf("%s.clients: %s already proves deployment %s", where, client, other))
			}

			clients[client] = d.ID
		}

		seen := map[string]bool{}

		for j := range d.Installations {
			inst := &d.Installations[j]
			at := fmt.Sprintf("%s.installations[%d]", where, j)

			if !apps[inst.AppID] {
				errs = append(errs, fmt.Errorf("%s: app %d is not one this broker holds", at, inst.AppID))
			}
			if inst.InstallationID <= 0 {
				errs = append(errs, fmt.Errorf("%s.installation_id must be positive", at))
			}

			isRepository, err := brokerTargetIsRepository(inst.Target)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", at, err))

				continue
			}

			errs = append(errs, inst.secondAppErrors(at, isRepository)...)

			key := fmt.Sprintf("%d/%d/%s", inst.AppID, inst.InstallationID, strings.ToLower(inst.Target))
			if seen[key] {
				errs = append(errs, fmt.Errorf("%s: this installation and target are listed twice", at))
			}

			seen[key] = true

			// WHAT A REGISTRATION'S TOKENS REACH, each held by one deployment: its target, or, for an
			// organisation's second App, each repository it names.
			reached := []string{strings.ToLower(inst.Target)}
			if inst.SecondApp() && !isRepository {
				reached = reached[:0]
				for _, repo := range inst.Repositories {
					reached = append(reached, strings.ToLower(repo))
				}
			}

			for _, target := range reached {
				if other, held := registered[target]; held && other != d.ID {
					errs = append(errs, fmt.Errorf("%s: target %s is already registered to deployment %s, and a "+
						"token for it reaches what that deployment holds", at, target, other))
				}

				registered[target] = d.ID
			}

			target := strings.ToLower(inst.Target)

			owner, _, _ := strings.Cut(target, "/")
			if holders[owner] == nil {
				holders[owner] = map[string]bool{}
			}

			holders[owner][d.ID] = true

			// A SECOND APP'S ORGANISATION IS NOT HELD WHOLE: its tokens reach the repositories it names.
			if !isRepository && !inst.SecondApp() {
				whole[owner] = true
			}
		}
	}

	for owner, who := range holders {
		if whole[owner] && len(who) > 1 {
			errs = append(errs, fmt.Errorf("%s is registered to %d deployments and to one of them as a whole "+
				"organization, whose token would reach what the others hold; give each a repository target",
				owner, len(who)))
		}
	}

	return errors.Join(errs...)
}

// brokerTargetIsRepository reads `owner` or `owner/name`.
func brokerTargetIsRepository(target string) (bool, error) {
	if !strings.Contains(target, "/") {
		if target == "" {
			return false, errors.New("target is required: `owner` or `owner/name`")
		}

		return false, nil
	}

	if _, _, ok := SplitRepository(target); !ok {
		return false, fmt.Errorf("target %q is neither `owner` nor `owner/name`", target)
	}

	return true, nil
}
