package config

import (
	"fmt"
	"strings"
)

// A KEY PATH IS A PATH, NEVER THE KEY (#2015). An operator who pastes the key itself as a YAML block
// scalar gives `private_key_path` a value holding a line break and a PEM header, which every rendering of
// the path would print: `billet check`'s line about the key, `billet local backup`'s note, and the
// archived config. Such a value is refused at load by the field's name alone, and before any other rule
// can quote it, since a refusal that quotes the path quotes the key.

// KeyPathHoldsAKey is whether path holds a line break, a NUL, a PEM header or `PRIVATE KEY`: a key pasted
// where its path belongs, which nothing may quote.
func KeyPathHoldsAKey(path string) bool {
	return strings.ContainsAny(path, "\r\n\x00") || strings.Contains(path, "-----BEGIN") ||
		strings.Contains(path, "PRIVATE KEY")
}

// keyPathShapeErrors refuses every App's key path that holds a line break, a NUL or a PEM header,
// naming the field and nothing of its value.
func (c *Config) keyPathShapeErrors() []error {
	var errs []error

	refuse := func(where, path string) {
		if KeyPathHoldsAKey(path) {
			errs = append(errs, fmt.Errorf("%s.private_key_path is not a path: it holds a line break or a key; "+
				"name the file the key is in, and never write the key into billet.yaml", where))
		}
	}

	type block struct {
		where string
		g     *GitHubConfig
	}
	var blocks []block
	if c.GitHub != nil {
		blocks = append(blocks, block{"github", c.GitHub})
	}
	for i := range c.Targets {
		// THE INDEX, NEVER THE NAME, which is not validated yet and could be the key itself.
		blocks = append(blocks, block{fmt.Sprintf("targets[%d]", i), &c.Targets[i]})
	}

	for _, b := range blocks {
		refuse(b.where, b.g.PrivateKeyPath)
		if b.g.WorkspacesApp != nil {
			refuse(b.where+".workspaces_app", b.g.WorkspacesApp.PrivateKeyPath)
		}
		if b.g.CommentsApp != nil {
			refuse(b.where+".comments_app", b.g.CommentsApp.PrivateKeyPath)
		}
	}

	return errs
}
