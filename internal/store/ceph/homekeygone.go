package ceph

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/billet-dev/billet/internal/config"
)

// HomeKeyReader asks one cluster whether a home's key is gone from it (#1280): a cluster an operator names by its
// own ceph.conf, which need not be the one the control plane's homes are on now, as an identity of theirs, which
// may be the administrator's. It reads and changes nothing.
type HomeKeyReader struct{ homes *Homes }

// HomeKeyReaderOption configures a HomeKeyReader.
type HomeKeyReaderOption func(*Homes)

// NewHomeKeyReader reads the cluster conf names, as client.<id>, by keyring where one is named.
func NewHomeKeyReader(conf, id, keyring string, opts ...HomeKeyReaderOption) (*HomeKeyReader, error) {
	// NAMED, NEVER THE CLIENT'S OWN DEFAULTS: the ceph client with no conf takes whatever cluster this host is on.
	if conf == "" || id == "" || strings.HasPrefix(id, "client.") {
		return nil, errors.New("ceph: the cluster is named by its ceph.conf, and the identity by its id without `client.`")
	}

	h := &Homes{cfg: config.CephFSHomesConfig{ConfPath: conf, User: id, KeyringPath: keyring}, run: execRunner,
		wait: DefaultTimeout}
	for _, opt := range opts {
		opt(h)
	}

	if h.ceph == "" {
		bin, err := exec.LookPath("ceph")
		if err != nil {
			return nil, fmt.Errorf("%w: whether a home's key is gone is asked through it: %w", ErrNoClient, err)
		}

		h.ceph = bin
	}

	return &HomeKeyReader{homes: h}, nil
}

// ErrAnotherCluster is a key asked of a cluster it was not given on, whose answer says nothing of it.
var ErrAnotherCluster = errors.New("ceph: the key was given on another cluster than the one asked")

// Pin binds ctx's operation to the cluster the reader's configuration names now and answers its fsid (#2369).
func (r *HomeKeyReader) Pin(ctx context.Context) (context.Context, string, error) {
	ctx, _, err := r.homes.PinWhere(ctx)
	if err != nil {
		return ctx, "", err
	}

	return ctx, pinOf(ctx, r.homes).fsid, nil
}

// Gone is nil only on the cluster's own word that entity, compute's key given at place, does not exist there: the
// cluster ctx is pinned to is the one place names, entity is a key of place's volume and group for compute, and
// `auth get` answers ENOENT. A key still there, and anything that could not be told, is an error.
func (r *HomeKeyReader) Gone(ctx context.Context, place, entity, compute string) error {
	at, err := splitPlace(place)
	if err != nil {
		return err
	}

	if !computeRe.MatchString(compute) {
		return ErrNotACompute
	}

	// A NAME BILLET MAKES, OR NO ANSWER: the absence of any other says nothing of this compute's key.
	rest, billets := strings.CutPrefix(entity, EntityPrefix(at.fs, at.group))
	home, computes := strings.CutSuffix(rest, "-"+compute)

	if !billets || !computes || !homeNameRe.MatchString(home) {
		return fmt.Errorf("ceph: %q is not the key of compute %s to a home at %s", entity, compute, place)
	}

	p := pinOf(ctx, r.homes)

	switch {
	case p == nil:
		return errors.New("ceph: whether a key is gone is asked only of a cluster read first")
	case p.fsid != at.fsid:
		return fmt.Errorf("%w: it was given at %s, and this cluster is %s", ErrAnotherCluster, place, p.fsid)
	}

	return r.homes.keyGone(ctx, entity)
}

// keyGone is nil only on the cluster's word that entity does not exist.
func (h *Homes) keyGone(ctx context.Context, entity string) error {
	// THE OUTPUT OF A KEY THAT IS STILL THERE CARRIES IT, and is dropped unread.
	_, err := h.cmd(ctx, "auth", "get", "client."+entity)

	switch {
	case err == nil:
		return fmt.Errorf("%w: client.%s", ErrHomeKeyThere, entity)
	case exitedWith(err, exitENOENT):
		return nil
	default:
		return fmt.Errorf("ceph: could not tell whether client.%s is gone: %w", entity, err)
	}
}

// ErrHomeKeyThere is a home's key the cluster still holds.
var ErrHomeKeyThere = errors.New("ceph: the key still exists, so it still works")

// HomesPlaceFSID is the cluster place names, for a caller choosing which keys to ask one about.
func HomesPlaceFSID(place string) (string, error) {
	at, err := splitPlace(place)

	return at.fsid, err
}

// placeRe is a place as WhereOf writes one, its volume and group in the names config.CheckCephFSHomes takes.
var placeRe = regexp.MustCompile(`^cephfs ([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}) ` +
	`([A-Za-z0-9.]+)/([A-Za-z0-9.]+)$`)

// homesPlace is a place in its parts.
type homesPlace struct{ fsid, fs, group string }

func splitPlace(place string) (homesPlace, error) {
	m := placeRe.FindStringSubmatch(place)
	if m == nil {
		return homesPlace{}, fmt.Errorf("ceph: %q names no cluster, volume and group a home's key is given at", place)
	}

	return homesPlace{fsid: m[1], fs: m[2], group: m[3]}, nil
}
