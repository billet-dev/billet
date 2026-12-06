// Package hostarchive is a node host's archive (#1574): what a host reinstalled after
// losing its only system drive needs, beside the billet binary and its converge, to come
// back as itself. That is the Ceph monitor's store, the cephadm daemons' directories and
// units, /etc/ceph, /etc/billet and the node's identity and records in its state
// directory.
//
// IT IS NOT A DEPLOYMENT ARCHIVE (internal/deployarchive), which is a control plane's
// ledger, identity, authority and App key and is restored by `billet local restore`. The
// two never share a name in a bucket: a host archive lives under
// <prefix>/<deployment>/hosts/<node>/, which the deployment archives' listing never
// reads.
//
// An archive is a directory: a manifest, and one gzip'd tar stream per group of files,
// cut into parts of at most PartSize so each is one object an archive store can hold.
// The manifest records every member of every group (its type, mode, owner, size, digest
// or link target) and every part's digest, and nothing in a directory or a stream it
// does not declare is ever believed.
package hostarchive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"
)

// Kind names a node host's archive in its manifest, so neither archive is read as the
// other.
const Kind = "billet-node-host"

// Schema is the manifest's version, which a reader refuses when it is not one it reads.
const Schema = 1

// EntryManifest is the manifest's name in an archive's directory and its object's in a
// store. It is uploaded last, so its presence is what makes a prefix an archive.
const EntryManifest = "manifest.json"

// PartSize is the most one part of a group's stream holds: half of the largest object
// internal/archivestore reads back into memory.
const PartSize = 256 << 20

// partSize is where a writer cuts: PartSize, and smaller in a test that cuts a stream.
var partSize int64 = PartSize

// maxManifest bounds what a reader takes of a manifest.
const maxManifest = 64 << 20

// Class is where a restore puts a member.
type Class string

const (
	// ClassLive is restored to where it was read from.
	ClassLive Class = "live"
	// ClassSide is restored beside the node's state, never live: a record of what a node
	// held when it was archived (its custody, its root pool's registry, its endings),
	// which a restored node must never act on as its own (#1574).
	ClassSide Class = "side"
)

// Owners is how a group's members are given their owners on a restore.
type Owners string

const (
	// OwnersNumeric restores by the recorded ids: Ceph's daemons run as uid 167 in their
	// containers whatever the host calls it.
	OwnersNumeric Owners = "numeric"
	// OwnersNamed restores by the recorded names, and as root where a name does not
	// resolve on the host yet, which is never wider than the archive's owner.
	OwnersNamed Owners = "named"
)

// Type is a member's file type. Nothing else is archived.
type Type string

const (
	TypeDir     Type = "dir"
	TypeFile    Type = "file"
	TypeSymlink Type = "symlink"
)

// Member is one directory, file or link of a group.
type Member struct {
	// Path is slash-separated and relative to the group's root; "." is the root itself.
	Path string `json:"path"`
	Type Type   `json:"type"`
	// Mode is the permission bits with setuid, setgid and sticky, as chmod(2) takes them.
	Mode  uint32 `json:"mode"`
	UID   int    `json:"uid"`
	GID   int    `json:"gid"`
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
	// Size and SHA256 are a file's.
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
	// Target is a link's, as readlink(2) gave it.
	Target string `json:"target,omitempty"`
	Class  Class  `json:"class"`
}

// Part is one cut of a group's stream.
type Part struct {
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Group is a tree read from one root and restored to it.
type Group struct {
	Name string `json:"name"`
	// Root is the absolute directory the group was read from and is restored to.
	Root    string   `json:"root"`
	Owners  Owners   `json:"owners"`
	Parts   []Part   `json:"parts"`
	Members []Member `json:"members"`
}

// Ceph is what the archive says of the host's cluster.
type Ceph struct {
	FSID string `json:"fsid"`
	// Mon is the local monitor's id, empty when the archive holds no monitor store.
	Mon string `json:"mon,omitempty"`
	// Monitors is how many monitors the cluster's map named when the store was taken.
	Monitors int `json:"monitors,omitempty"`
	// Release is the monitor's own version, as `ceph versions` reported it.
	Release string `json:"release,omitempty"`
	// MonOutageMS is how long the monitor was stopped for its store to be copied.
	MonOutageMS int64 `json:"mon_outage_ms,omitempty"`
}

// Manifest describes one archive.
type Manifest struct {
	Kind       string `json:"kind"`
	Schema     int    `json:"schema"`
	CreatedAt  string `json:"created_at"`
	Hostname   string `json:"hostname,omitempty"`
	Node       string `json:"node"`
	Deployment string `json:"deployment"`
	Ceph       *Ceph  `json:"ceph,omitempty"`
	// LeftOut says what was not archived and why, for the operator who restores it.
	LeftOut []string `json:"left_out,omitempty"`
	Groups  []Group  `json:"groups"`
}

// Created is when the archive was taken.
func (m Manifest) Created() (time.Time, error) {
	t, err := time.Parse(time.RFC3339, m.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("hostarchive: the manifest records no time it was taken: %w", err)
	}

	return t, nil
}

func (m Manifest) encode() ([]byte, error) {
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("hostarchive: encode the manifest: %w", err)
	}

	return append(body, '\n'), nil
}

// decodeManifest reads a manifest strictly and checks everything it says about itself.
func decodeManifest(body []byte) (Manifest, error) {
	if len(body) > maxManifest {
		return Manifest{}, errors.New("hostarchive: the manifest is larger than any this writes")
	}

	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()

	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("hostarchive: read the manifest: %w", err)
	}

	if dec.More() {
		return Manifest{}, errors.New("hostarchive: the manifest is followed by something else")
	}

	if m.Kind != Kind {
		return Manifest{}, fmt.Errorf("hostarchive: this is not a node host's archive (its kind is %q)", m.Kind)
	}

	if m.Schema != Schema {
		return Manifest{}, fmt.Errorf("hostarchive: the archive is schema %d and this billet reads schema %d",
			m.Schema, Schema)
	}

	if _, err := m.Created(); err != nil {
		return Manifest{}, err
	}

	return m, m.check()
}

// check holds the manifest to the shapes Write produces.
func (m Manifest) check() error {
	if m.Node == "" || m.Deployment == "" {
		return errors.New("hostarchive: the manifest names no node or no deployment")
	}

	files := map[string]bool{EntryManifest: true}
	names := map[string]bool{}

	for gi := range m.Groups {
		g := &m.Groups[gi]

		if !groupName(g.Name) || names[g.Name] {
			return fmt.Errorf("hostarchive: group %q is not a name this writes, or is named twice", g.Name)
		}

		names[g.Name] = true

		if !path.IsAbs(g.Root) || path.Clean(g.Root) != g.Root || g.Root == "/" {
			return fmt.Errorf("hostarchive: group %s's root %q is not an absolute, clean directory", g.Name, g.Root)
		}

		if g.Owners != OwnersNumeric && g.Owners != OwnersNamed {
			return fmt.Errorf("hostarchive: group %s restores its owners %q, which is neither way", g.Name, g.Owners)
		}

		if len(g.Parts) == 0 {
			return fmt.Errorf("hostarchive: group %s has no stream", g.Name)
		}

		for i, p := range g.Parts {
			if p.File != PartFile(g.Name, i) || files[p.File] || p.Size < 0 || p.Size > PartSize || !hexDigest(p.SHA256) {
				return fmt.Errorf("hostarchive: group %s's part %d is not one this writes", g.Name, i)
			}

			files[p.File] = true
		}

		seen := map[string]Type{}

		for mi := range g.Members {
			mem := &g.Members[mi]

			if err := mem.check(); err != nil {
				return fmt.Errorf("hostarchive: group %s: %w", g.Name, err)
			}

			if _, ok := seen[mem.Path]; ok {
				return fmt.Errorf("hostarchive: group %s names %s twice", g.Name, mem.Path)
			}

			seen[mem.Path] = mem.Type
		}

		// EVERY MEMBER'S DIRECTORY IS A MEMBER, AND A DIRECTORY, so a restore makes each one
		// with the mode and owner it had and never one on its own, and never writes through
		// a link the archive itself declared.
		for p := range seen {
			if p != "." && seen[path.Dir(p)] != TypeDir {
				return fmt.Errorf("hostarchive: group %s names %s and not its directory", g.Name, p)
			}
		}
	}

	return nil
}

func (mem *Member) check() error {
	if !relPath(mem.Path) {
		return fmt.Errorf("%q is not a path inside its group", mem.Path)
	}

	if mem.Mode&^0o7777 != 0 || mem.UID < 0 || mem.GID < 0 {
		return fmt.Errorf("%s records a mode or an owner chmod and chown cannot take", mem.Path)
	}

	if mem.Class != ClassLive && mem.Class != ClassSide {
		return fmt.Errorf("%s is restored %q, which is neither live nor side", mem.Path, mem.Class)
	}

	switch mem.Type {
	case TypeDir:
		if mem.Size != 0 || mem.SHA256 != "" || mem.Target != "" {
			return fmt.Errorf("%s is a directory with a file's or a link's facts", mem.Path)
		}
	case TypeFile:
		if mem.Size < 0 || !hexDigest(mem.SHA256) || mem.Target != "" {
			return fmt.Errorf("%s is a file with no size or digest", mem.Path)
		}
	case TypeSymlink:
		if mem.Target == "" || strings.ContainsRune(mem.Target, 0) || mem.Size != 0 || mem.SHA256 != "" {
			return fmt.Errorf("%s is a link with no target", mem.Path)
		}
	default:
		return fmt.Errorf("%s is a %q, which no archive member is", mem.Path, mem.Type)
	}

	if mem.Path == "." && mem.Type != TypeDir {
		return errors.New("a group's root is not a directory")
	}

	return nil
}

// PartFile is the name of a group's i-th part in an archive's directory.
func PartFile(group string, i int) string {
	return fmt.Sprintf("%s.tar.gz.%03d", group, i)
}

// groupName is a name safe in a file name and an object key.
func groupName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}

	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}

	return true
}

// relPath is a clean, slash-separated path that stays inside its root.
func relPath(p string) bool {
	if p == "." {
		return true
	}

	return p != "" && !strings.HasPrefix(p, "/") && path.Clean(p) == p && p != ".." &&
		!strings.HasPrefix(p, "../") && !strings.ContainsRune(p, 0) && !strings.Contains(p, "\\")
}

func hexDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}

	_, err := hex.DecodeString(s)

	return err == nil && strings.ToLower(s) == s
}

func digest(body []byte) string {
	sum := sha256.Sum256(body)

	return hex.EncodeToString(sum[:])
}

// fileMode turns a recorded mode into the one os.Chmod takes.
func fileMode(mode uint32) fs.FileMode {
	m := fs.FileMode(mode & 0o777)

	if mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}

	if mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}

	if mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}

	return m
}

// recordedMode is fileMode's inverse.
func recordedMode(m fs.FileMode) uint32 {
	mode := uint32(m.Perm())

	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}

	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}

	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}

	return mode
}
