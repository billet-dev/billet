package config

import (
	"errors"
	"fmt"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// PeekKeyPaths is every App key path a config's bytes declare, cleaned, each to the field that declares
// it, but for the runner key of the target named except: `github-app create` runs against a config that
// is not valid yet, and must refuse a destination another App's key is named at before it reserves it,
// even where that key's file is missing (#2015). A runner create for a target may reuse its own runner
// key's path, which it is replacing. Bytes that are not YAML are an error: what they declare cannot be
// told.
func PeekKeyPaths(data []byte, except string) (map[string]string, error) {
	var peek struct {
		GitHub  *GitHubConfig  `yaml:"github"`
		Targets []GitHubConfig `yaml:"targets"`
	}
	if err := yaml.Unmarshal(data, &peek); err != nil {
		return nil, fmt.Errorf("read the key paths the config declares: %w", err)
	}

	out := map[string]string{}
	var shaped []error
	add := func(path, where string) {
		switch {
		case path == "":
		case KeyPathHoldsAKey(path):
			shaped = append(shaped, fmt.Errorf("%s is not a path: it holds a line break or a key; name the file "+
				"the key is in, and never write the key into billet.yaml", where))
		default:
			out[filepath.Clean(path)] = where
		}
	}
	block := func(name, where string, g *GitHubConfig) {
		if name != except {
			add(g.PrivateKeyPath, where+".private_key_path")
		}
		if g.WorkspacesApp != nil {
			add(g.WorkspacesApp.PrivateKeyPath, where+".workspaces_app.private_key_path")
		}
		if g.CommentsApp != nil {
			add(g.CommentsApp.PrivateKeyPath, where+".comments_app.private_key_path")
		}
	}
	if peek.GitHub != nil {
		block(DefaultTargetName, "github", peek.GitHub)
	}
	for i := range peek.Targets {
		block(peek.Targets[i].Name, fmt.Sprintf("targets[%d]", i), &peek.Targets[i])
	}
	if len(shaped) > 0 {
		return nil, errors.Join(shaped...)
	}

	return out, nil
}

// KeyPathNamedBy is the field in keyPaths that names path, compared as config compares key paths:
// cleaned, and absolute too, so a relative and an absolute spelling of one file are one. Empty for none.
func KeyPathNamedBy(keyPaths map[string]string, path string) string {
	cleaned := filepath.Clean(path)
	if where, ok := keyPaths[cleaned]; ok {
		return where
	}

	return absoluteKeyPaths(keyPaths)[absolute(cleaned)]
}

// KeyPath is one App key path a config declares, and the field that declares it.
type KeyPath struct {
	Where string
	Path  string
}

// KeyPaths is every App key path the config declares: each target's own runner key (a target sharing another's
// App names none of its own), and each target's workspaces and comments App's key.
func (c *Config) KeyPaths() []KeyPath {
	var out []KeyPath
	for _, t := range c.GitHubTargets() {
		if t.HoldsOwnApp() && t.PrivateKeyPath != "" {
			out = append(out, KeyPath{t.Where() + ".private_key_path", t.PrivateKeyPath})
		}
		if t.WorkspacesApp != nil && t.WorkspacesApp.PrivateKeyPath != "" {
			out = append(out, KeyPath{t.Where() + ".workspaces_app.private_key_path", t.WorkspacesApp.PrivateKeyPath})
		}
		if ca, ok := c.CommentsAppOf(t.Name); ok && ca.PrivateKeyPath != "" {
			out = append(out, KeyPath{t.Where() + ".comments_app.private_key_path", ca.PrivateKeyPath})
		}
	}

	return out
}
