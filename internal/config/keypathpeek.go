package config

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// PeekKeyPaths is every App key path a config's bytes declare, as written, each with the field that declares
// it, but for the runner key of the target named except: `github-app create` runs against a config that is
// not valid yet, and must refuse a destination another App's key is named at before it reserves it, even
// where that key's file is missing (#2015). A runner create for a target may reuse its own runner key's path,
// which it is replacing: the first block of that name alone, the one the create rewrites. Every field, the excepted one too, is refused by its name where it holds a key.
// Bytes that are not YAML are an error: what they declare cannot be told.
func PeekKeyPaths(data []byte, except string) ([]KeyPath, error) {
	var peek struct {
		GitHub  *GitHubConfig  `yaml:"github"`
		Targets []GitHubConfig `yaml:"targets"`
	}
	if err := yaml.Unmarshal(data, &peek); err != nil {
		return nil, fmt.Errorf("read the key paths the config declares: %w", err)
	}

	var (
		out    []KeyPath
		shaped []error
	)
	add := func(path, where string, excepted bool) {
		switch {
		case path == "":
		case KeyPathHoldsAKey(path):
			shaped = append(shaped, fmt.Errorf("%s is not a path: it holds a line break or a key; name the file "+
				"the key is in, and never write the key into billet.yaml", where))
		case !excepted:
			out = append(out, KeyPath{Where: where, Path: path})
		}
	}
	exempted := false
	block := func(name, where string, g *GitHubConfig) {
		own := !exempted && name == except
		exempted = exempted || own
		add(g.PrivateKeyPath, where+".private_key_path", own)
		if g.WorkspacesApp != nil {
			add(g.WorkspacesApp.PrivateKeyPath, where+".workspaces_app.private_key_path", false)
		}
		if g.CommentsApp != nil {
			add(g.CommentsApp.PrivateKeyPath, where+".comments_app.private_key_path", false)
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

// PeekKeyPathShapes refuses, by its field's name, every App key path a config's bytes declare that holds a
// key, before anything copies those bytes. It reads the document as YAML nodes, not types, so a config the
// real reader refuses for another reason is left to that reader's own words: bytes that are not YAML, and a
// block of another shape, are not this check's to refuse.
func PeekKeyPathShapes(data []byte) error {
	var docs []*yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		if err := dec.Decode(&doc); err != nil {
			break // the end of the stream, or bytes that are not YAML, which are the reader's to refuse
		}
		if len(doc.Content) > 0 {
			docs = append(docs, doc.Content[0])
		}
	}

	deref := func(n *yaml.Node) *yaml.Node {
		for i := 0; n != nil && n.Kind == yaml.AliasNode && i < 8; i++ {
			n = n.Alias
		}

		return n
	}
	// all is every value under key in mapping m, a key spelled by an alias too: the reader decodes both.
	all := func(m *yaml.Node, key string) []*yaml.Node {
		m = deref(m)
		if m == nil || m.Kind != yaml.MappingNode {
			return nil
		}
		var out []*yaml.Node
		for i := 0; i+1 < len(m.Content); i += 2 {
			if k := deref(m.Content[i]); k != nil && k.Value == key {
				out = append(out, deref(m.Content[i+1]))
			}
		}

		return out
	}

	var shaped []error
	block := func(where string, g *yaml.Node) {
		apps := []struct {
			where string
			nodes []*yaml.Node
		}{{where, []*yaml.Node{g}}, {where + ".workspaces_app", all(g, "workspaces_app")},
			{where + ".comments_app", all(g, "comments_app")}}
		for _, app := range apps {
			for _, b := range app.nodes {
				for _, v := range all(b, "private_key_path") {
					if v != nil && v.Kind == yaml.ScalarNode && KeyPathHoldsAKey(v.Value) {
						shaped = append(shaped, fmt.Errorf("%s.private_key_path is not a path: it holds a line "+
							"break or a key; name the file the key is in, and never write the key into billet.yaml",
							app.where))
					}
				}
			}
		}
	}

	for _, root := range docs {
		for _, g := range all(root, "github") {
			block("github", g)
		}
		for _, t := range all(root, "targets") {
			if t == nil || t.Kind != yaml.SequenceNode {
				continue
			}
			for i, g := range t.Content {
				block(fmt.Sprintf("targets[%d]", i), g)
			}
		}
	}

	return errors.Join(shaped...)
}

// KeyPathNamedBy is the field among keyPaths that names path, compared as config compares key paths: cleaned,
// and absolute too, so a relative and an absolute spelling of one file are one. Empty for none.
func KeyPathNamedBy(keyPaths []KeyPath, path string) string {
	byPath := map[string]string{}
	for _, k := range keyPaths {
		byPath[filepath.Clean(k.Path)] = k.Where
	}
	cleaned := filepath.Clean(path)
	if where, ok := byPath[cleaned]; ok {
		return where
	}

	return absoluteKeyPaths(byPath)[absolute(cleaned)]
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
