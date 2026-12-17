package config

import (
	"fmt"
	"path/filepath"
)

// CommentsAppConfig is a target's `comments_app`: the third GitHub App, which writes a comment on a
// pull request saying how that pull request's own jobs ran on billet (#519).
//
// AN APP OF ITS OWN, NEVER A WIDER ONE. A comment needs `pull_requests: write`, which also reads every
// pull request's patches; the runner App holds exactly what registering runners needs and the
// workspaces App what a workspace needs, each refused in both directions when it holds anything else.
// So comments get an App of their own per target, created by the manifest flow and verified the same
// way. ITS INSTALLATION IS THE OPT-IN: it comments only on the repositories it is installed on, which
// an organisation's owner chooses on GitHub, and on none where server.pull_request_comments is off.
type CommentsAppConfig struct {
	AppID int64 `yaml:"app_id"`
	// ClientID is the App's client identifier, recorded because the manifest conversion hands it over;
	// nothing signs with it.
	ClientID       string `yaml:"client_id,omitempty"`
	InstallationID int64  `yaml:"installation_id"`
	// PrivateKeyPath is the App's private key, kept as a workspaces App's is: a file under the file
	// identity backend, the store's parameter under aws-ssm, where this is refused (#991).
	PrivateKeyPath string `yaml:"private_key_path"`
}

// PullRequestCommentsConfig is `server.pull_request_comments`: whether billet comments on pull
// requests at all. The repositories it comments on are its comments Apps' installations', which their
// organisations' owners choose on GitHub; this is the deployment's own switch over all of them.
type PullRequestCommentsConfig struct {
	Enabled bool `yaml:"enabled"`
}

// CommentsEnabled reports whether the deployment comments on pull requests.
func (c *Config) CommentsEnabled() bool {
	return c.Server != nil && c.Server.PullRequestComments != nil && c.Server.PullRequestComments.Enabled
}

// validatePullRequestComments refuses comments turned on with no App to write them with, which would
// comment on nothing and say nothing of why.
func (c *Config) validatePullRequestComments() []error {
	if !c.CommentsEnabled() {
		return nil
	}

	for _, t := range c.GitHubTargets() {
		if _, ok := c.CommentsAppOf(t.Name); ok {
			return nil
		}
	}

	return []error{fmt.Errorf("server.pull_request_comments.enabled is true and no target names a comments_app " +
		"to write them with; run `billet github-app create --comments`")}
}

// CommentsAppOf is the comments App of the target named name: a copy, so a reader cannot reach back into the
// parsed config, and false when the target names none or there is no such target. Not a field of GitHubTarget,
// which every reader copies whole.
func (c *Config) CommentsAppOf(name string) (*CommentsAppConfig, bool) {
	block := c.targetBlock(name)
	if block == nil || block.CommentsApp == nil {
		return nil, false
	}

	copied := *block.CommentsApp

	return &copied, true
}

// targetBlock is the block a target named name was written as: `github:` for DefaultTargetName, or its
// `targets:` entry; nil when there is none.
func (c *Config) targetBlock(name string) *GitHubConfig {
	if name == DefaultTargetName {
		return c.GitHub
	}

	for i := range c.Targets {
		if c.Targets[i].Name == name {
			return &c.Targets[i]
		}
	}

	return nil
}

// validateCommentsApp checks one target's `comments_app`, under the field prefix the target was written
// at. ownAppID is the target's runner App and workspaces its workspaces App, if any.
func validateCommentsApp(where string, c *CommentsAppConfig, ownAppID int64, workspaces *WorkspacesAppConfig) []error {
	if c == nil {
		return nil
	}

	where += ".comments_app"

	var errs []error

	if c.AppID <= 0 {
		errs = append(errs, fmt.Errorf("%s.app_id is required; run `billet github-app create --comments`", where))
	}

	// THE SAME APP IN TWO ROLES is the widening this block exists to refuse: one App verified against two
	// permission sets at once could satisfy neither.
	if c.AppID > 0 && c.AppID == ownAppID {
		errs = append(errs, fmt.Errorf("%s.app_id %d is the target's own App; comments need an App of their own, "+
			"so the runner App keeps exactly the permissions registering runners needs", where, c.AppID))
	}

	if c.AppID > 0 && workspaces != nil && c.AppID == workspaces.AppID {
		errs = append(errs, fmt.Errorf("%s.app_id %d is the target's workspaces App; comments need an App of "+
			"their own, so the workspaces App keeps exactly what a workspace needs", where, c.AppID))
	}

	if c.InstallationID <= 0 {
		errs = append(errs, fmt.Errorf("%s.installation_id is required; creating an App does not install it", where))
	}

	return errs
}

// validateSecondAppKeyPaths checks every target's workspaces App and then its comments App against
// keyPaths, every runner key's cleaned path, which each extends, so no two credentials share a file
// whichever block was written first.
func (c *Config) validateSecondAppKeyPaths(keyPaths map[string]string) []error {
	return append(c.validateWorkspacesAppKeyPaths(keyPaths), c.validateCommentsAppKeyPaths(keyPaths)...)
}

// validateCommentsAppKeyPaths applies the identity-backend rule to every target's comments App, as
// validateWorkspacesAppKeyPaths does to its workspaces App: a file path under the file backend, the
// block refused where its key has nowhere to live yet, and no App in two roles across targets.
func (c *Config) validateCommentsAppKeyPaths(keyPaths map[string]string) []error {
	var errs []error

	// NO TARGET'S RUNNER OR WORKSPACES APP IS ANY TARGET'S COMMENTS APP, by the target holding each: one
	// this target holds itself is refused by validateCommentsApp, and one shared through `app` is its
	// holder's, so it is refused here.
	type held struct{ where, role string }
	others := map[int64]held{}
	for _, t := range c.GitHubTargets() {
		if t.HoldsOwnApp() {
			others[t.AppID] = held{t.Where(), "runner App"}
		}
		if t.WorkspacesApp != nil && t.WorkspacesApp.AppID > 0 {
			others[t.WorkspacesApp.AppID] = held{t.Where(), "workspaces App"}
		}
	}

	for _, t := range c.GitHubTargets() {
		ca, ok := c.CommentsAppOf(t.Name)
		if !ok {
			continue
		}

		where := t.Where() + ".comments_app"

		if other, ok := others[ca.AppID]; ok && ca.AppID > 0 && other.where != t.Where() {
			errs = append(errs, fmt.Errorf("%s.app_id %d is %s's %s; comments need an App of their own", where,
				ca.AppID, other.where, other.role))
		}

		switch {
		// A BROKER HOLDS ITS KEY (ADR-025's amendment, #2149): the App is named by its ids alone, and a
		// path beside them would name a key this host must not hold.
		case c.Server != nil && c.Server.TokenBroker != nil:
			if ca.PrivateKeyPath != "" {
				errs = append(errs, fmt.Errorf("%s.private_key_path is written and server.token_broker is set: "+
					"the broker holds this App's key and mints its tokens, and a brokered deployment holds no key "+
					"(%s)", where, BrokerSecondAppsFollowUp))
			}

			continue
		case c.Server != nil && c.Server.IdentityBackendKind() == IdentitySSM:
			// ONE PLACE FOR THE KEY, as the runner key's and a workspaces App's rule say.
			if ca.PrivateKeyPath != "" {
				errs = append(errs, fmt.Errorf("%s.private_key_path is written and server.identity.backend is "+
					"%s, which are two spellings of where the key lives. With this backend the key is a "+
					"SecureString under %s, so remove the path; `billet github-app create --comments` "+
					"writes it there", where, IdentitySSM, c.Server.identityPrefix()))
			}

			continue
		}

		if ca.PrivateKeyPath == "" {
			errs = append(errs, fmt.Errorf("%s.private_key_path is required", where))

			continue
		}

		// COMPARED ABSOLUTELY TOO: a key written relative and one written absolute can be one file.
		cleaned := filepath.Clean(ca.PrivateKeyPath)
		if other, dup := keyPaths[cleaned]; dup {
			errs = append(errs, fmt.Errorf("%s.private_key_path names %s, which %s already names: every App "+
				"holds its own key", where, ca.PrivateKeyPath, other))
		} else if other, dup := absoluteKeyPaths(keyPaths)[absolute(cleaned)]; dup {
			errs = append(errs, fmt.Errorf("%s.private_key_path names %s, which %s already names as another "+
				"path to the same file: every App holds its own key", where, ca.PrivateKeyPath, other))
		}

		keyPaths[cleaned] = where
	}

	return errs
}
