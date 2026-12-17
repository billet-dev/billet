package deployarchive

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/billet-dev/billet/internal/config"
	"github.com/billet-dev/billet/internal/lifeops"
)

// The kinds of a target's second App (#512, #519): its workspaces App and its comments App,
// each an App of its own beside the target's runner App, never shared through `app:`.
const (
	SecondAppWorkspaces = "workspaces"
	SecondAppComments   = "comments"
)

// secondAppKinds is every kind an archive may list: A CLOSED SET, as the entries are, so a key
// of a kind this build does not know refuses the archive rather than travelling unread.
var secondAppKinds = map[string]bool{SecondAppWorkspaces: true, SecondAppComments: true}

const (
	secondAppKeyPrefix = "github-second-apps/"
	secondAppKeySuffix = ".pem"
)

// EntrySecondAppKeyFor is the archive name of target's key for its second App of kind (schema
// 6, #991): under a prefix of its own, so no name it makes is a runner App's key whatever the
// target is called.
func EntrySecondAppKeyFor(kind, target string) string {
	return secondAppKeyPrefix + kind + "/" + target + secondAppKeySuffix
}

// isSecondAppKeyEntry reports whether an entry is any target's second App's key.
func isSecondAppKeyEntry(entry string) bool {
	return strings.HasPrefix(entry, secondAppKeyPrefix) && strings.HasSuffix(entry, secondAppKeySuffix)
}

// SecondAppIdentity is one second App's key as the manifest lists it: whose, which kind, and
// which App, so a restore cannot install it beside a config naming another. Schema 6.
type SecondAppIdentity struct {
	Target         string `json:"target"`
	Kind           string `json:"kind"`
	AppID          int64  `json:"app_id"`
	InstallationID int64  `json:"installation_id"`
}

// Entry is the archive name of the key it identifies.
func (s SecondAppIdentity) Entry() string { return EntrySecondAppKeyFor(s.Kind, s.Target) }

// Same reports whether two describe the same target's same App.
func (s SecondAppIdentity) Same(other SecondAppIdentity) bool { return s == other }

func (s SecondAppIdentity) String() string {
	return fmt.Sprintf("target %s's %s App (app %d, installation %d)", s.Target, s.Kind, s.AppID,
		s.InstallationID)
}

// SecondAppKey is one second App's identity and its private key, for a backup.
type SecondAppKey struct {
	SecondAppIdentity
	PEM []byte
}

// String renders the App and never its key.
func (k SecondAppKey) String() string {
	return fmt.Sprintf("deployarchive.SecondAppKey{%s key:[redacted]}", k.SecondAppIdentity)
}

// GoString covers %#v, which does not consult String.
func (k SecondAppKey) GoString() string { return k.String() }

// Format makes every verb safe: fmt consults Stringer only for some verbs and otherwise formats
// the fields, key bytes included.
func (k SecondAppKey) Format(s fmt.State, _ rune) {
	//nolint:errcheck // fmt.State has no error channel; a failed write to it is the caller's output problem.
	io.WriteString(s, k.String())
}

// MarshalJSON renders the App and never its key.
func (k SecondAppKey) MarshalJSON() ([]byte, error) {
	return json.Marshal(k.SecondAppIdentity)
}

// SecondAppPath is a second App this host's config declares, and where its key lands.
type SecondAppPath struct {
	SecondAppIdentity
	// KeyPath is the file the config names for its key; empty for one kept in the identity store.
	KeyPath string
	// Field is the config's spelling of KeyPath, for a refusal an operator can act on.
	Field string
	// InStore says the config keeps the key in its identity store (server.identity.backend:
	// aws-ssm), where a restore installs nothing: the store holds it, and `billet github-app
	// store-key` publishes a copy.
	InStore bool
}

// secondApp finds the second App of kind the config declares for target.
func (t Target) secondApp(target, kind string) (SecondAppPath, bool) {
	for _, s := range t.SecondApps {
		if s.Target == target && s.Kind == kind {
			return s, true
		}
	}

	return SecondAppPath{}, false
}

// checkSecondAppKeys refuses a list of second App keys a manifest cannot be listing honestly:
// under a schema that cannot express one, beside a claim that a broker holds every key, of a kind
// this build does not know, for a target no entry can be named for, naming no App, or twice.
func checkSecondAppKeys(m Manifest) error {
	// SCHEMA 6 IS WRITTEN ONLY BY AN ARCHIVE CARRYING ONE, so one listing none has lost its claim.
	if m.Schema == 6 && len(m.SecondAppKeys) == 0 {
		return fmt.Errorf("%w: %s declares schema 6, which an archive is written at only when it carries a "+
			"second App's key, and lists none", errNotAnArchive, EntryManifest)
	}

	if len(m.SecondAppKeys) == 0 {
		return nil
	}

	switch {
	case m.Schema < 6:
		return fmt.Errorf("%w: %s declares schema %d and also lists second Apps' keys, which schema %d has no "+
			"way to express", errNotAnArchive, EntryManifest, m.Schema, m.Schema)
	case m.KeysWithBroker:
		return fmt.Errorf("%w: %s says a broker holds the App keys and also lists second Apps' keys",
			errNotAnArchive, EntryManifest)
	}

	return checkSecondAppIdentities(m.SecondAppKeys)
}

// checkSecondAppIdentities refuses a second App named badly: an unknown kind, a target no entry
// name can carry, no App, or one target's kind twice.
func checkSecondAppIdentities(ids []SecondAppIdentity) error {
	seen := make(map[SecondAppIdentity]bool, len(ids))

	for _, s := range ids {
		key := SecondAppIdentity{Target: s.Target, Kind: s.Kind}

		switch {
		case !secondAppKinds[s.Kind]:
			return fmt.Errorf("%w: %s lists a second App of kind %q, which this billet does not know",
				errNotAnArchive, EntryManifest, s.Kind)
		case !entryTargetName(s.Target):
			return fmt.Errorf("%w: %s lists a second App for target %q, which no entry name can carry",
				errNotAnArchive, EntryManifest, s.Target)
		case s.AppID <= 0 || s.InstallationID <= 0:
			return fmt.Errorf("%w: %s lists %s with no App identity", errNotAnArchive, EntryManifest, s)
		case seen[key]:
			return fmt.Errorf("%w: %s lists target %s's %s App twice", errNotAnArchive, EntryManifest, s.Target,
				s.Kind)
		}

		seen[key] = true
	}

	return nil
}

// entryTargetName says whether a target's name can be one path element of an entry: not empty,
// not a directory's own or parent's name, and no separator or NUL.
func entryTargetName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// secondAppEntries is every second App key entry the manifest lists.
func secondAppEntries(m Manifest) []string {
	out := make([]string, 0, len(m.SecondAppKeys))
	for _, s := range m.SecondAppKeys {
		out = append(out, s.Entry())
	}

	return out
}

// planSecondAppKeys decides every second App's key the archive carries, under the no-clobber rule
// every App key is held to. A key the config has no such App for, names another App for, or keeps
// in its identity store has nowhere to land, and is refused rather than dropped: a restore that
// left it behind would leave that target's workspaces or comments refused, and say nothing. A
// second App the config declares and the archive does not carry plans nothing, as every archive
// before schema 6 did.
func (p *Plan) planSecondAppKeys() {
	// A BROKER HOLDS THIS HOST'S KEYS NOW (ADR-025's amendment, #2149), as planAppKey reads it:
	// the keys stay in the archive, and the config names each second App by its ids alone.
	if p.Target.KeysWithBroker {
		return
	}

	for _, archived := range p.Archive.Manifest.SecondAppKeys {
		configured, ok := p.Target.secondApp(archived.Target, archived.Kind)

		switch {
		case !ok:
			p.refuse(lifeops.Refusal{
				What: fmt.Sprintf("this backup carries %s's key, and %s declares no %s App for target %s",
					archived, p.Target.ConfigPath, archived.Kind, archived.Target),
				Remedy: fmt.Sprintf("add that %s App to the target in the config, with the identity this backup "+
					"names, or point --config at the configuration this backup belongs to", archived.Kind),
			})

			continue
		case !configured.Same(archived):
			p.refuse(lifeops.Refusal{
				What: fmt.Sprintf("this backup carries %s's key, and %s names that App as %s", archived,
					p.Target.ConfigPath, configured.SecondAppIdentity),
				Remedy: "correct the App's entry, or point --config at the configuration this backup belongs to; " +
					"billet will not install an App key beside an entry for another App",
			})

			continue
		case configured.InStore:
			p.refuse(lifeops.Refusal{
				What: fmt.Sprintf("this backup carries %s's key in a file, and %s keeps that key in its identity "+
					"store, where a restore installs nothing", archived, p.Target.ConfigPath),
				Remedy: fmt.Sprintf("restore with the configuration this backup belongs to, or publish the key to "+
					"the store with `billet github-app store-key --%s --target %s` once the restore is done",
					archived.Kind, archived.Target),
			})

			continue
		}

		p.planOneAppKey(archived.Entry(), configured.Field, configured.KeyPath,
			fmt.Sprintf("GitHub App private key for %s", archived))
	}
}

// checkKeyDestinationsDistinct refuses a plan whose config names one file as two Apps' keys on this
// host: two spellings config's lexical comparison cannot see apart (a directory reached through a
// link, two links to one file, names a case-insensitive volume folds together, one missing key's path
// beneath another's), compared as the kernel would reach them (config.SharedKeyFiles, the check
// `billet check` and the backup make, #2015). EVERY KEY PATH THE CONFIG NAMES, an App the archive
// does not carry included: a key installed at a path another App's key also names would be read as
// that App's too. Refused before anything is published, since a second install would fail only
// after the ledger had landed; a path this host could not tell about refuses as could-not-tell.
func (p *Plan) checkKeyDestinationsDistinct() {
	var paths []config.KeyPath

	add := func(where, path string) {
		if path != "" {
			paths = append(paths, config.KeyPath{Where: where, Path: path})
		}
	}

	if !p.Target.KeysWithBroker && !p.Target.NoGitHub {
		add("github.private_key_path", p.Target.AppKeyPath)

		for _, t := range p.Target.Targets {
			if t.SharesAppOf == "" {
				add(fmt.Sprintf("targets[%s].private_key_path", t.Name), t.AppKeyPath)
			}
		}
	}

	for _, s := range p.Target.SecondApps {
		if !s.InStore {
			add(s.Field, s.KeyPath)
		}
	}

	if len(paths) < 2 {
		return
	}

	shared, unread := config.SharedKeyFiles(paths)

	for _, s := range shared {
		p.refuse(lifeops.Refusal{
			What:   fmt.Sprintf("%s names one file as two Apps' keys: %s", p.Target.ConfigPath, s),
			Remedy: "give each App's key a file of its own in the config; every App holds its own key",
		})
	}

	if len(unread) > 0 {
		p.refuse(lifeops.Refusal{
			What: fmt.Sprintf("billet could not tell whether %s name one file on this host", strings.Join(unread,
				", ")),
			Remedy: "resolve those paths (names differing only in case, or a directory billet cannot read); " +
				"billet will not install a key it cannot place apart from the others",
		})
	}
}

// hasParentElement says whether a path climbs with "..", which the kernel resolves after any link
// before it and a cleaned spelling resolves before: the two can name different directories.
func hasParentElement(path string) bool {
	for _, element := range strings.Split(filepath.ToSlash(path), "/") {
		if element == ".." {
			return true
		}
	}

	return false
}

// SecondAppKeyPaths is every second App key path the plan installs or found already there.
func (p *Plan) SecondAppKeyPaths() []string {
	var out []string

	for _, a := range p.Actions {
		if isSecondAppKeyEntry(a.Entry) {
			out = append(out, a.Path)
		}
	}

	return out
}
